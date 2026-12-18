package console

import (
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/modelform"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/stacks"
)

func slotInput(t *testing.T, page, name string) string {
	t.Helper()
	m := regexp.MustCompile(`<input\b[^>]*\bname="` + regexp.QuoteMeta(name) + `"[^>]*\bvalue="([^"]*)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("form has no input %q", name)
	}
	return html.UnescapeString(m[1])
}

func TestModelParallelControls(t *testing.T) {
	for _, tc := range []struct {
		name, engine, family string
		limit                int
	}{
		{"llama", "", "", 64},
		{"inkling", models.EngineStrata, models.StrataInkling, 64},
		{"qwen4", models.EngineStrata, models.StrataQwen4, 8},
		{"edge0", models.EngineEdge0, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, parallel := range []int{0, 4} {
				if tc.limit == 0 && parallel != 0 {
					continue
				}
				h := newHarness(t)
				m := client.Model{Model: models.Model{ID: "slots", Engine: tc.engine, Family: tc.family},
					Settings: models.Settings{Parallel: parallel, CtxSize: 32768},
					Fit:      &models.Fit{Ctx: 32768, Slots: 4, SlotCtx: 8192, Fits: true}}
				h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/models":
						_ = json.NewEncoder(w).Encode([]client.Model{m})
					case r.Method == http.MethodPut && r.URL.Path == "/models/slots":
						if err := json.NewDecoder(r.Body).Decode(&m.Settings); err != nil {
							t.Error(err)
						}
						_, _ = w.Write([]byte(`{}`))
					default:
						h.api.ServeHTTP(w, r)
					}
				})}
				h.login()
				page := h.do("GET", "/console/models/edit?id=slots", nil, false).Body.String()
				if tc.limit == 0 {
					if strings.Contains(page, `name="parallel"`) {
						t.Fatal("Edge0 exposes an unsupported slot control")
					}
					if !strings.Contains(page, html.EscapeString(m.SlotHint())) {
						t.Fatal("Edge0 does not explain its slot limitation")
					}
					continue
				}
				want := ""
				if parallel != 0 {
					want = strconv.Itoa(parallel)
				}
				if got := slotInput(t, page, "parallel"); got != want {
					t.Fatalf("parallel input = %q, want %q", got, want)
				}
				context := "8192 tokens per request"
				if m.Engine == models.EngineStrata {
					context = "32768 tokens per request"
				}
				for _, text := range []string{`max="` + strconv.Itoa(tc.limit) + `"`, html.EscapeString(m.SlotHint()), context} {
					if !strings.Contains(page, text) {
						t.Errorf("model form lacks %q", text)
					}
				}
				form := url.Values{"id": {"slots"}, "parallel": {slotInput(t, page, "parallel")}, "ctxsize": {slotInput(t, page, "ctxsize")}}
				w := h.do("POST", "/console/models/edit", form, true)
				if w.Code != http.StatusSeeOther || strings.Contains(w.Header().Get("Location"), "error=") {
					t.Fatalf("save = %d %s", w.Code, w.Header().Get("Location"))
				}
				if m.Settings.Parallel != parallel || m.Settings.CtxSize != 32768 {
					t.Fatalf("save lost settings: %+v", m.Settings)
				}
			}
		})
	}
}

func TestStackParallelRoundTrip(t *testing.T) {
	h := newHarness(t)
	initial := stacks.Stack{Chat: "chat", Parallel: 4, MinCtx: 8192, Transcription: "asr", TranscriptionParallel: 2,
		Speech: []stacks.Voice{{Name: "default", Model: "speech", Speaker: "shadow", Parallel: 3}}}
	var preview, saved stacks.Stack
	failSave := false
	list := []client.Model{
		{Model: models.Model{ID: "chat", Engine: models.EngineStrata, Family: models.StrataQwen4}, Settings: models.Settings{Parallel: 2}},
		{Model: models.Model{ID: "speech", Kind: models.KindSpeech}},
		{Model: models.Model{ID: "asr", Kind: models.KindTranscription}},
	}
	h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodGet && r.URL.Path == "/stacks":
			_ = json.NewEncoder(w).Encode([]client.StackFit{{Name: "slots", Stack: initial}})
		case r.Method == http.MethodPost && r.URL.Path == "/stacks/slots/fit":
			if err := json.NewDecoder(r.Body).Decode(&preview); err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "slots", "stack": preview, "fits": true, "chat_ctx": 8192,
				"members": []map[string]any{
					{"entry": "slots.chat", "model": "chat", "role": "chat", "slots": 4, "parallel": 4},
					{"entry": "slots.speech.second", "model": "speech", "role": "speech", "voice": "second", "slots": 1, "parallel": 0},
					{"entry": "slots.transcription", "model": "asr", "role": "transcription", "slots": 2, "parallel": 2},
				}})
		case r.Method == http.MethodPut && r.URL.Path == "/stacks/slots":
			if failSave {
				http.Error(w, `{"error":"slot limit exceeded"}`, http.StatusUnprocessableEntity)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
				t.Error(err)
			}
			_, _ = w.Write([]byte(`{}`))
		default:
			h.api.ServeHTTP(w, r)
		}
	})}
	h.login()
	page := h.do("GET", "/console/stacks/edit?name=slots", nil, false).Body.String()
	for field, want := range map[string]string{"parallel": "4", "transcription_parallel": "2", "voice_parallel_0": "3", "min_ctx": "8192"} {
		if got := slotInput(t, page, field); got != want {
			t.Errorf("existing %s = %q, want %q", field, got, want)
		}
	}
	for _, want := range []string{"per request", "inherits", "Individual setting: 2 parallel requests", html.EscapeString(list[0].SlotHint())} {
		if !strings.Contains(page, want) {
			t.Errorf("stack form lacks %q", want)
		}
	}
	// An empty first row must not shift the second row's override on preview.
	form := url.Values{"name": {"slots"}, "chat": {"chat"}, "parallel": {"4"}, "min_ctx": {"8192"},
		"transcription": {"asr"}, "transcription_parallel": {"2"}, "rows": {"3"},
		"voice_name_1": {"second"}, "voice_model_1": {"speech"}, "voice_speaker_1": {"shadow"}, "voice_parallel_1": {"0"}, "voice_cloning": {"on"}}
	w := h.do("POST", "/console/stacks/fit", form, true)
	page = w.Body.String()
	if preview.Parallel != 4 || preview.TranscriptionParallel != 2 || len(preview.Speech) != 1 || preview.Speech[0].Parallel != 0 || preview.Speech[0].Name != "second" {
		t.Fatalf("preview lost member overrides: %+v", preview)
	}
	for _, text := range []string{"8192 tokens", "per request", "4 slots", "1 slot (inherited)", "2 slots", `formaction="/console/stacks/save"`} {
		if !strings.Contains(page, text) {
			t.Errorf("preview lacks %q", text)
		}
	}
	for _, field := range []string{"parallel", "transcription_parallel", "min_ctx", "voice_name_0", "voice_parallel_0", "voice_name_1", "voice_parallel_1", "rows"} {
		got := slotInput(t, page, field)
		if got != form.Get(field) {
			t.Errorf("preview changed %s to %q from %q", field, got, form.Get(field))
		}
		form.Set(field, got)
	}
	w = h.do("POST", "/console/stacks/save", form, true)
	if w.Code != http.StatusSeeOther || saved.Parallel != 4 || saved.TranscriptionParallel != 2 || !saved.VoiceCloning || len(saved.Speech) != 1 || saved.Speech[0] != preview.Speech[0] {
		t.Fatalf("save lost overrides: status %d, stack %+v", w.Code, saved)
	}
	failSave = true
	w = h.do("POST", "/console/stacks/save", form, true)
	if w.Code != http.StatusUnprocessableEntity || slotInput(t, w.Body.String(), "voice_parallel_1") != "0" || slotInput(t, w.Body.String(), "parallel") != "4" {
		t.Fatalf("rejected save lost overrides: %d %s", w.Code, w.Body)
	}
}

func TestStackParallelErrorsKeepDraft(t *testing.T) {
	for _, field := range []string{"min_ctx", "parallel", "transcription_parallel", "voice_parallel_2"} {
		t.Run(field, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			form := url.Values{"new": {"1"}, "name": {"new1"}, "chat": {"qwen"}, "min_ctx": {"8192"}, "parallel": {"4"},
				"transcription_parallel": {"2"}, "rows": {"3"}, "voice_name_2": {"second"}, "voice_parallel_2": {"3"}}
			form.Set(field, "-1")
			for _, action := range []string{"fit", "save"} {
				w := h.do("POST", "/console/stacks/"+action, form, true)
				page := w.Body.String()
				if !strings.Contains(page, "non-negative whole number") {
					t.Fatalf("invalid %s accepted: %d %s", field, w.Code, page)
				}
				for _, name := range []string{"min_ctx", "parallel", "transcription_parallel", "voice_parallel_2", "voice_name_2"} {
					if got := slotInput(t, page, name); got != form.Get(name) {
						t.Errorf("%s error lost %s: %q, want %q", field, name, got, form.Get(name))
					}
				}
			}
			for _, call := range h.api.calls {
				if strings.HasPrefix(call, "POST /stacks/") || strings.HasPrefix(call, "PUT /stacks/") {
					t.Fatalf("invalid draft reached the API: %s", call)
				}
			}
		})
	}
}

func TestModelSamplingControls(t *testing.T) {
	for _, engine := range []string{"", models.EngineStrata, models.EngineEdge0} {
		t.Run(engine, func(t *testing.T) {
			h := newHarness(t)
			settings, err := (modelform.Form{Preset: models.Presets[0], Temperature: "0", TopK: "8", TopP: "0.8",
				MinP: "0", RepeatPenalty: "1.2", PresencePenalty: "0", Parallel: "4", CtxSize: "32768"}).Settings()
			if err != nil {
				t.Fatal(err)
			}
			m := client.Model{Model: models.Model{ID: "sampling", Engine: engine, Family: models.StrataQwen4}, Settings: settings}
			h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/models":
					_ = json.NewEncoder(w).Encode([]client.Model{m})
				case r.Method == http.MethodPut && r.URL.Path == "/models/sampling":
					m.Settings = models.Settings{}
					if err := json.NewDecoder(r.Body).Decode(&m.Settings); err != nil {
						t.Error(err)
					}
					_, _ = w.Write([]byte(`{}`))
				default:
					h.api.ServeHTTP(w, r)
				}
			})}
			h.login()
			page := h.do("GET", "/console/models/edit?id=sampling", nil, false).Body.String()
			if engine == models.EngineEdge0 {
				for _, name := range []string{"temperature", "topk", "topp", "minp", "repeatpenalty", "presencepenalty", "preset"} {
					if strings.Contains(page, `name="`+name+`"`) {
						t.Errorf("Edge0 exposes unsupported %s", name)
					}
				}
				return
			}
			if engine == models.EngineStrata && (!strings.Contains(page, "top K 1–64") || !strings.Contains(page, "top P greater than 0")) {
				t.Fatal("Strata sampling limits are missing")
			}
			form := url.Values{"id": {"sampling"}, "preset": {settings.Preset}}
			for _, name := range []string{"temperature", "topk", "topp", "minp", "repeatpenalty", "presencepenalty", "parallel", "ctxsize"} {
				form.Set(name, slotInput(t, page, name))
			}
			w := h.do("POST", "/console/models/edit", form, true)
			if w.Code != http.StatusSeeOther || strings.Contains(w.Header().Get("Location"), "error=") {
				t.Fatalf("save sampling = %d %s", w.Code, w.Header().Get("Location"))
			}
			if !reflect.DeepEqual(m.Settings.Sampling, settings.Sampling) || m.Settings.Preset != settings.Preset || m.Settings.Parallel != 4 {
				t.Fatalf("save lost independent sampling or slots: %+v", m.Settings)
			}
			page = h.do("GET", "/console/models/edit?id=sampling", nil, false).Body.String()
			for _, name := range []string{"temperature", "topk", "topp", "minp", "repeatpenalty", "presencepenalty"} {
				if got := slotInput(t, page, name); got != form.Get(name) {
					t.Errorf("reopened %s = %q, want %q", name, got, form.Get(name))
				}
			}
		})
	}
}

func TestStackSamplingRoundTrip(t *testing.T) {
	for _, inherit := range []bool{false, true} {
		t.Run(strconv.FormatBool(inherit), func(t *testing.T) {
			h := newHarness(t)
			values := map[string]string{"temperature": "0", "topk": "8", "topp": "0.8", "minp": "0", "repeatpenalty": "1.2", "presencepenalty": "0"}
			preset := models.Presets[0]
			if inherit {
				preset = ""
				for name := range values {
					values[name] = ""
				}
			}
			expected, err := (modelform.Form{Preset: preset, Temperature: values["temperature"], TopK: values["topk"],
				TopP: values["topp"], MinP: values["minp"], RepeatPenalty: values["repeatpenalty"], PresencePenalty: values["presencepenalty"]}).Settings()
			if err != nil {
				t.Fatal(err)
			}
			st := stacks.Stack{Chat: "chat", Parallel: 4, Preset: expected.Preset, Sampling: expected.Sampling}
			var preview, saved stacks.Stack
			calls := 0
			failSave := false
			modelSettings, _ := (modelform.Form{Temperature: "0.9", TopK: "32", TopP: "0.9", MinP: "0.1", RepeatPenalty: "1.1", PresencePenalty: "0.5"}).Settings()
			h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/models":
					_ = json.NewEncoder(w).Encode([]client.Model{{Model: models.Model{ID: "chat", Engine: models.EngineStrata, Family: models.StrataQwen4}, Settings: modelSettings}})
				case r.Method == http.MethodGet && r.URL.Path == "/stacks":
					_ = json.NewEncoder(w).Encode([]client.StackFit{{Name: "sampling", Stack: st}})
				case r.Method == http.MethodPost && r.URL.Path == "/stacks/sampling/fit":
					calls++
					if err := json.NewDecoder(r.Body).Decode(&preview); err != nil {
						t.Error(err)
					}
					_ = json.NewEncoder(w).Encode(client.StackFit{Name: "sampling", Stack: preview, Fits: true})
				case r.Method == http.MethodPut && r.URL.Path == "/stacks/sampling":
					calls++
					if failSave {
						http.Error(w, `{"error":"sampling refused"}`, http.StatusUnprocessableEntity)
						return
					}
					if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
						t.Error(err)
					}
					st = saved
					_, _ = w.Write([]byte(`{}`))
				default:
					h.api.ServeHTTP(w, r)
				}
			})}
			h.login()
			page := h.do("GET", "/console/stacks/edit?name=sampling", nil, false).Body.String()
			form := url.Values{"name": {"sampling"}, "chat": {"chat"}, "parallel": {"4"}, "rows": {"3"}, "preset": {preset}}
			for name, want := range values {
				got := slotInput(t, page, name)
				if got != want {
					t.Fatalf("stack %s = %q, want %q (do not copy model defaults)", name, got, want)
				}
				form.Set(name, got)
			}
			if preset != "" && !strings.Contains(page, `<option selected>`+preset+`</option>`) {
				t.Fatal("existing stack preset is not selected")
			}
			w := h.do("POST", "/console/stacks/fit", form, true)
			page = w.Body.String()
			if !reflect.DeepEqual(preview.Sampling, expected.Sampling) || preview.Preset != preset || preview.Parallel != 4 {
				t.Fatalf("preview lost sampling overrides: %+v", preview)
			}
			for name, want := range values {
				if got := slotInput(t, page, name); got != want {
					t.Fatalf("preview changed %s = %q, want %q", name, got, want)
				}
				form.Set(name, slotInput(t, page, name))
			}
			w = h.do("POST", "/console/stacks/save", form, true)
			if w.Code != http.StatusSeeOther || !reflect.DeepEqual(saved.Sampling, expected.Sampling) || saved.Preset != preset || saved.Parallel != 4 {
				t.Fatalf("save lost sampling overrides: status %d, stack %+v", w.Code, saved)
			}
			page = h.do("GET", "/console/stacks/edit?name=sampling", nil, false).Body.String()
			for name, want := range values {
				if got := slotInput(t, page, name); got != want {
					t.Errorf("reopened %s = %q, want %q", name, got, want)
				}
			}
			failSave = true
			w = h.do("POST", "/console/stacks/save", form, true)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("rejected save = %d", w.Code)
			}
			for name, want := range values {
				if got := slotInput(t, w.Body.String(), name); got != want {
					t.Errorf("rejected save changed %s = %q, want %q", name, got, want)
				}
			}
			before := calls
			form.Set("temperature", "warm")
			w = h.do("POST", "/console/stacks/fit", form, true)
			if calls != before || slotInput(t, w.Body.String(), "temperature") != "warm" {
				t.Fatal("invalid sampling was sent to the API or the draft was lost")
			}
			for name, want := range values {
				if name != "temperature" && slotInput(t, w.Body.String(), name) != want {
					t.Errorf("invalid temperature lost %s", name)
				}
			}
		})
	}
}
