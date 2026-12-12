package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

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
