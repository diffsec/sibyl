package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/gpu"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
)

func TestVisionContextPreview(t *testing.T) {
	m := client.Model{Model: models.Model{ID: "vl", Size: 8 << 30, VisionPath: "mmproj.gguf", VisionSize: 4 << 30},
		Meta: &models.Meta{ContextLength: 262144, KElems: 16384, VElems: 16384, MaxLayerKV: 2048}}
	hw := hardware.Config{Backend: hardware.BackendHIP, GPUs: []int{0}, Layout: hardware.LayoutSpan}
	gpus := []gpu.GPU{{Index: 0, VRAMTotal: 12 << 30}}
	f := settingsForm{CtxSize: "8192"}
	on := contextNote(m, &f, hw, gpus)
	f.Vision = "false"
	off := contextNote(m, &f, hw, gpus)
	if !strings.Contains(on, "vision companion 4.0 GiB") || !strings.Contains(on, "more than the GPUs hold") ||
		strings.Contains(off, "vision companion") || strings.Contains(off, "more than the GPUs hold") {
		t.Errorf("vision must change fit immediately:\non: %s\noff: %s", on, off)
	}
	f.Vision, f.Embedding = "true", true
	if got := contextNote(m, &f, hw, gpus); strings.Contains(got, "vision companion") {
		t.Errorf("embedding preview charged for vision: %s", got)
	}
	m.Engine, m.Family, m.VisionSize = models.EngineStrata, models.StrataInkling, 1<<29
	f.Embedding, f.Vision = false, ""
	on = contextNote(m, &f, hw, gpus)
	f.Vision = "false"
	off = contextNote(m, &f, hw, gpus)
	if !strings.Contains(on, "extra GPU memory") || strings.Contains(off, "extra GPU memory") {
		t.Errorf("Strata preview must reflect current preference:\non: %s\noff: %s", on, off)
	}
}

func TestVisionSettingsFormSave(t *testing.T) {
	off, on := false, true
	for _, engine := range []string{"", models.EngineStrata} {
		for _, preference := range []*bool{nil, &off, &on} {
			m := client.Model{Model: models.Model{ID: "vl", Engine: engine, Family: models.StrataInkling,
				Size: 8 << 30, VisionPath: "vision.gguf", VisionSize: 1 << 30}, Settings: models.Settings{Vision: preference}}
			var saved models.Settings
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
					t.Error(err)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			v := newModelsView(&client.Client{Base: srv.URL, HTTP: srv.Client()})
			run(v, v.editForm(m), 0)
			v.update(tea.WindowSizeMsg{Width: 160, Height: 100})
			if view := v.form.View(); !strings.Contains(view, "Image input") || !strings.Contains(view, "extra GPU memory") {
				t.Errorf("matched model has no image control: %s", view)
			}
			v.fields.Layout = "gpu:0"
			msg := v.submit()()
			srv.Close()
			result, ok := msg.(modelSaved)
			if !ok || result.err != nil {
				t.Fatalf("save result: %+v", msg)
			}
			if !reflect.DeepEqual(saved.Vision, preference) || saved.Layout != "gpu:0" {
				t.Errorf("saving another setting lost preference: %+v", saved)
			}
		}
	}
	for _, role := range []string{"text", "embedding", "drafter", "edge0"} {
		t.Run(role, func(t *testing.T) {
			m := client.Model{Model: models.Model{ID: "m", VisionPath: "vision.gguf"}, Settings: models.Settings{Vision: &off}}
			switch role {
			case "text":
				m.VisionPath = ""
			case "embedding":
				m.Settings.Embedding = true
			case "drafter":
				m.Drafter = true
			case "edge0":
				m.Engine = models.EngineEdge0
			}
			v := newModelsView(nil)
			run(v, v.editForm(m), 0)
			v.update(tea.WindowSizeMsg{Width: 160, Height: 100})
			if strings.Contains(v.form.View(), "Automatic (on)") {
				t.Errorf("unsupported model offers an image switch: %s", v.form.View())
			}
			s, err := v.fields.Settings()
			if err != nil || s.Vision == nil || *s.Vision {
				t.Errorf("unavailable control dropped explicit off: %+v, %v", s, err)
			}
		})
	}
}

func TestVisionDownloadSize(t *testing.T) {
	v := newDownloadView(nil)
	if err := json.Unmarshal([]byte(`{"repo":"org/vl","revision":"abc123def4567890","variants":[{"name":"Q8_0","size_bytes":9663676416,"vision_bytes":1073741824,"shards":1,"fit":"gpu"}]}`), &v.repo); err != nil {
		t.Fatal(err)
	}
	v.stage = stageVariants
	view := v.render(160)
	if !strings.Contains(view, "9.0 GiB") || strings.Contains(view, "10.0 GiB") || !strings.Contains(view, "includes 1.0 GiB vision companion") {
		t.Errorf("download size must include the companion once: %s", view)
	}
	v.confirmForm(v.repo.Variants[0])
	view = v.form.View()
	if !strings.Contains(view, "9.0 GiB") || !strings.Contains(view, "matching vision companion (1.0 GiB)") {
		t.Errorf("download confirmation hides companion size: %s", view)
	}
}

func TestInstallVisionFlow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		engine     string
		repo       string
		fail       bool
		background bool
	}{
		{name: "manual GGUF", repo: " owner/original-GGUF "},
		{name: "recorded source"},
		{name: "official Strata", engine: models.EngineStrata},
		{name: "queue error", repo: "owner/original-GGUF", fail: true},
		{name: "background verification error", repo: "owner/original-GGUF", background: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			off := false
			m := client.Model{Model: models.Model{ID: "chat", Path: "chat.gguf", Engine: tc.engine, Family: models.StrataInkling},
				Settings: models.Settings{Layout: "gpu:1", Vision: &off}}
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/downloads":
					posts++
					var body struct {
						ModelID string `json:"model_id"`
						Repo    string `json:"repo"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.ModelID != m.ID || body.Repo != strings.TrimSpace(tc.repo) {
						t.Errorf("companion request: %+v", body)
					}
					if tc.fail {
						w.WriteHeader(http.StatusUnprocessableEntity)
						_, _ = w.Write([]byte(`{"error":"original repository required"}`))
						return
					}
					_, _ = w.Write([]byte(`{"id":"vision-job","variant":"chat vision companion","status":"verifying"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/downloads":
					if tc.background {
						_, _ = w.Write([]byte(`[{"id":"vision-job","variant":"chat vision companion","status":"failed","error":"local model weights differ"}]`))
					} else {
						_, _ = w.Write([]byte(`[{"id":"vision-job","variant":"chat vision companion","status":"verifying"}]`))
					}
				case r.Method == http.MethodGet:
					_, _ = w.Write([]byte(`{}`))
				default:
					t.Errorf("companion flow changed settings or used an unexpected endpoint: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			a := New(&client.Client{Base: srv.URL, HTTP: srv.Client()}, Options{})
			a.active = 2
			v := a.views[2].(*modelsView)
			v.list = []client.Model{m}
			a.views[3].(*downloadView).ticking = true
			send := func(msg tea.Msg) {
				_, cmd := a.Update(msg)
				runVisionApp(a, cmd, 0)
			}
			if !strings.Contains(v.help(), "v install vision") || !strings.Contains(v.details(m), "v installs") {
				t.Fatal("missing companion action is not discoverable")
			}
			send(tea.KeyPressMsg{Code: 'v', Text: "v"})
			if v.form == nil || v.saveable() {
				t.Fatal("v must open a companion confirmation, not model settings")
			}
			send(tea.WindowSizeMsg{Width: 160, Height: 60})
			form := v.render(160)
			for _, want := range []string{"repository (optional)", "Base weights are not downloaded again", "exact weights locally", "Downloads"} {
				if !strings.Contains(form, want) {
					t.Errorf("confirmation lacks %q:\n%s", want, form)
				}
			}
			if posts != 0 {
				t.Fatal("opening the confirmation queued a download")
			}
			// A companion install must not validate or submit base settings.
			v.fields.CtxSize = "not a number"
			if tc.repo != "" {
				send(tea.PasteMsg{Content: tc.repo})
			}
			send(tea.KeyPressMsg{Code: tea.KeyEnter}) // repository -> confirmation
			send(tea.KeyPressMsg{Code: tea.KeyLeft})  // Cancel -> Install
			send(tea.KeyPressMsg{Code: tea.KeyEnter})
			if posts != 1 || v.form != nil {
				t.Fatalf("confirmed flow: posts=%d, form still open=%v", posts, v.form != nil)
			}
			if !reflect.DeepEqual(v.list[0].Settings, m.Settings) {
				t.Fatal("companion install changed base settings")
			}
			if tc.fail {
				if a.active != 2 || a.noteOK || !strings.Contains(a.note, "original repository required") {
					t.Fatalf("queue failure must stay on Models with an error: active=%d, note=%q", a.active, a.note)
				}
				return
			}
			if a.active != 3 || !a.noteOK || !strings.Contains(a.note, "progress and errors") {
				t.Fatalf("queue success must open Downloads: active=%d, note=%q", a.active, a.note)
			}
			got := a.views[3].render(160)
			if tc.background {
				if !strings.Contains(got, "local model weights differ") {
					t.Fatalf("Downloads hides background verification errors:\n%s", got)
				}
			} else if !strings.Contains(got, "chat vision companion") || !strings.Contains(got, "verifying") {
				t.Fatalf("Downloads does not show queued verification:\n%s", got)
			}
		})
	}
}

func TestInstallVisionCancel(t *testing.T) {
	for _, escape := range []bool{false, true} {
		t.Run(map[bool]string{false: "Cancel", true: "Escape"}[escape], func(t *testing.T) {
			v := newModelsView(nil)
			v.list = []client.Model{{Model: models.Model{ID: "chat", Path: "chat.gguf"}}}
			run(v, v.update(tea.KeyPressMsg{Code: 'v', Text: "v"}), 0)
			if escape {
				run(v, v.update(tea.KeyPressMsg{Code: tea.KeyEscape}), 0)
			} else {
				run(v, v.update(tea.KeyPressMsg{Code: tea.KeyEnter}), 0)
				run(v, v.update(tea.KeyPressMsg{Code: tea.KeyEnter}), 0)
			}
			if v.form != nil {
				t.Fatal("cancel did not close companion confirmation")
			}
			// The nil client also ensures neither cancellation sends a request.
		})
	}
}

func TestInstallVisionUnsupported(t *testing.T) {
	for _, role := range []string{"embedding", "drafter", "Edge0", "vision present", "unknown Strata"} {
		t.Run(role, func(t *testing.T) {
			m := client.Model{Model: models.Model{ID: "chat", Path: "chat.gguf"}}
			switch role {
			case "embedding":
				m.Settings.Embedding = true
			case "drafter":
				m.Drafter = true
			case "Edge0":
				m.Engine = models.EngineEdge0
			case "vision present":
				m.VisionPath = "mmproj.gguf"
			case "unknown Strata":
				m.Engine, m.Family = models.EngineStrata, "unknown"
			}
			v := newModelsView(nil)
			v.list = []client.Model{m}
			if strings.Contains(v.help(), "v install vision") || strings.Contains(v.details(m), "v installs") {
				t.Fatal("unsupported model advertises companion installation")
			}
			if cmd := v.update(tea.KeyPressMsg{Code: 'v', Text: "v"}); cmd != nil || v.form != nil {
				t.Fatal("unsupported model opened or started companion installation")
			}
		})
	}
}

// Drive the actual app messages, including form completion and queue results.
// Like run, skip the cursor blink commands that wait for the next UI tick.
func runVisionApp(a *App, cmd tea.Cmd, depth int) {
	if cmd == nil || depth > 16 {
		return
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(50 * time.Millisecond):
		return
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			runVisionApp(a, c, depth+1)
		}
		return
	}
	if msg != nil {
		_, next := a.Update(msg)
		runVisionApp(a, next, depth+1)
	}
}
