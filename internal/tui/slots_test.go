package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/stacks"
)

func TestSlotInputLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model models.Model
		limit int
	}{
		{"llama.cpp", models.Model{}, 64},
		{"Inkling", models.Model{Engine: models.EngineStrata, Family: models.StrataInkling}, 64},
		{"Qwen4", models.Model{Engine: models.EngineStrata, Family: models.StrataQwen4}, 8},
		{"NemoChonk", models.Model{Engine: models.EngineStrata, Family: models.StrataNemoChonk}, 2},
		{"Edge0", models.Model{Engine: models.EngineEdge0}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := client.Model{Model: tc.model}
			for _, value := range []string{"", " 0 "} {
				if err := slotsCheck(m, value); err != nil {
					t.Errorf("inherit %q: %v", value, err)
				}
			}
			for _, value := range []string{"-1", "1.5", "not a number", "99999999999999999999999"} {
				if err := slotsCheck(m, value); err == nil {
					t.Errorf("accepted %q", value)
				}
			}
			if tc.limit > 0 {
				value := strconv.Itoa(tc.limit)
				if err := slotsCheck(m, value); err != nil {
					t.Errorf("limit %s: %v", value, err)
				}
			}
			if tc.limit == 2 {
				if err := slotsCheck(m, "3"); err == nil {
					t.Error("accepted an unsupported third NCX slot")
				}
			}
			if err := slotsCheck(m, "65"); err == nil {
				t.Error("accepted more than the engine limit")
			}
			if tc.limit == 8 || tc.limit == 0 {
				if err := slotsCheck(m, "9"); err == nil {
					t.Error("accepted unsupported slots")
				}
			}
		})
	}
}

func TestStrataSlotForm(t *testing.T) {
	m := client.Model{Model: models.Model{ID: "inkling", Engine: models.EngineStrata, Family: models.StrataInkling},
		Settings: models.Settings{Parallel: 2, CtxSize: 32768}}
	v := newModelsView(nil)
	run(v, v.editForm(m), 0)
	v.update(tea.WindowSizeMsg{Width: 160, Height: 100})
	view := ansi.Strip(v.render(160))
	for _, want := range []string{"Parallel requests", "64", "Parallel requests: 2 · 32,768 tokens per request"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q:\n%s", want, view)
		}
	}
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyTab}, {Code: tea.KeyBackspace}, {Code: '4', Text: "4"}} {
		run(v, v.update(key), 0)
	}
	view = ansi.Strip(v.render(160))
	if !strings.Contains(strings.SplitN(view, "\n", 2)[0], "Model •") || !strings.Contains(view, "Parallel requests: 4 · 32,768 tokens per request") {
		t.Errorf("slot edit did not update context and change marker:\n%s", view)
	}
	m.Settings.Parallel = 4
	if details := ansi.Strip(v.details(m)); !strings.Contains(details, "Parallel requests  4") {
		t.Errorf("model list details lost slots: %s", details)
	}
	m.Settings.Parallel = 0
	if details := ansi.Strip(v.details(m)); !strings.Contains(details, "1 (Strata default)") {
		t.Errorf("default slots missing: %s", details)
	}
}

func TestSlotContextPerRequest(t *testing.T) {
	for engine, want := range map[string]string{"": "each request is sure of 8,192 tokens", models.EngineStrata: "32,768 tokens per request"} {
		m := client.Model{Model: models.Model{Engine: engine, Family: models.StrataInkling}, Meta: &models.Meta{ContextLength: 32768}}
		got := contextNote(m, &settingsForm{CtxSize: "32768", Parallel: "4"}, hardware.Config{}, nil)
		if !strings.Contains(got, want) {
			t.Errorf("%q context is not per request: %s", engine, got)
		}
	}
}

func TestIndividualSlotSave(t *testing.T) {
	for _, engine := range []string{"", models.EngineStrata} {
		t.Run(engine, func(t *testing.T) {
			var saved models.Settings
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
					t.Error(err)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			v := newModelsView(&client.Client{Base: srv.URL, HTTP: srv.Client()})
			m := client.Model{Model: models.Model{ID: "chat", Engine: engine, Family: models.StrataInkling}}
			v.editForm(m)
			v.fields.Parallel, v.fields.CtxSize = "4", "32768"
			v.fields.Preset, v.fields.Temperature, v.fields.TopK = "coding", "0", "1"
			v.fields.TopP, v.fields.MinP, v.fields.RepeatPenalty, v.fields.PresencePenalty = "0.9", "0", "1", "0"
			msg, ok := runCmd(v.submit()).(modelSaved)
			if !ok || msg.err != nil || saved.Parallel != 4 || saved.CtxSize != 32768 {
				t.Fatalf("save = %+v, settings = %+v", msg, saved)
			}
			if saved.Preset != "coding" || saved.Sampling.Temperature == nil || *saved.Sampling.Temperature != 0 ||
				saved.Sampling.TopK == nil || *saved.Sampling.TopK != 1 || saved.Sampling.TopP == nil || *saved.Sampling.TopP != 0.9 ||
				saved.Sampling.MinP == nil || *saved.Sampling.MinP != 0 || saved.Sampling.RepeatPenalty == nil || *saved.Sampling.RepeatPenalty != 1 ||
				saved.Sampling.PresencePenalty == nil || *saved.Sampling.PresencePenalty != 0 {
				t.Fatalf("save lost independent sampling: %+v", saved)
			}
		})
	}
}

func TestStackSlotOverrides(t *testing.T) {
	api := &fakeStacksAPI{puts: map[string]string{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	v := newStacksView(&client.Client{Base: srv.URL, HTTP: srv.Client()})
	v.models = []client.Model{
		{Model: models.Model{ID: "inkling", Engine: models.EngineStrata, Family: models.StrataInkling}},
		{Model: models.Model{ID: "vox", Kind: models.KindSpeech}},
		{Model: models.Model{ID: "asr", Kind: models.KindTranscription}},
	}
	st := stacks.Stack{Chat: "inkling", Parallel: 4, MinCtx: 8192, Transcription: "asr", TranscriptionParallel: 3,
		Speech: []stacks.Voice{{Name: "default", Model: "vox", Speaker: "bob", Parallel: 2}, {Name: "second", Model: "vox"}}}
	cmd := v.editForm(&client.StackFit{Name: "voice", Stack: st})
	run(v, cmd, 0)
	if v.fParallel != "4" || v.fTranscParallel != "3" || v.fVoices != "default=vox@bob:2, second=vox" {
		t.Fatalf("edit lost overrides: %q %q %q", v.fParallel, v.fTranscParallel, v.fVoices)
	}
	// Every control, including the last one, must remain reachable by keyboard.
	for _, want := range []string{"Chat model", "Parallel requests · chat", "Smallest chat context per request", "Speech voices", "Transcription model", "Parallel requests · transcription", "Take a client's own reference clip?", "Preset", "Temperature", "Top K", "Top P", "Min P", "Repeat penalty", "Presence penalty"} {
		view := ansi.Strip(v.form.View())
		first, last := focusedBlock(v.form.View())
		lines := strings.Split(view, "\n")
		if first < 0 || !strings.Contains(strings.Join(lines[first:last+1], "\n"), want) {
			t.Fatalf("cannot focus %q:\n%s", want, view)
		}
		if strings.Contains(want, "Parallel requests") && !strings.Contains(view, "inherits the individual model setting") {
			t.Fatalf("missing inheritance help: %s", view)
		}
		if want != "Presence penalty" {
			drainForm(v.form, v.update(huh.NextField()))
		}
	}
	v.form = nil
	v.update(runCmd(v.fit()))
	if v.preview == nil || v.preview.fit.Stack.Parallel != 4 || v.preview.fit.Stack.TranscriptionParallel != 3 || v.preview.fit.Stack.Speech[0].Parallel != 2 {
		t.Fatalf("fit lost overrides: %+v", v.preview)
	}
	runCmd(v.update(tea.KeyPressMsg{Code: tea.KeyEnter}))
	var saved stacks.Stack
	if err := json.Unmarshal([]byte(api.puts["/stacks/voice"]), &saved); err != nil || saved.Parallel != 4 || saved.TranscriptionParallel != 3 || saved.Speech[0].Parallel != 2 || saved.Speech[1].Parallel != 0 {
		t.Fatalf("saved overrides = %+v, %v", saved, err)
	}
	v.editForm(nil)
	if v.fParallel != "" || v.fTranscParallel != "" || v.fVoices != "" {
		t.Fatal("new stack inherited the previously edited stack's overrides")
	}
}

func TestStackVoiceSlotLimits(t *testing.T) {
	v := newStacksView(nil)
	v.models = []client.Model{{Model: models.Model{ID: "vox", Engine: models.EngineStrata, Family: models.StrataQwen4, Kind: models.KindSpeech}}}
	if _, err := v.parseVoices("default=vox@bob:9"); err == nil || !strings.Contains(err.Error(), "default") {
		t.Errorf("voice-specific engine limit not reported: %v", err)
	}
	for _, input := range []string{"default=vox:8", "default=vox@bob:2", "default=vox"} {
		if _, err := v.parseVoices(input); err != nil {
			t.Errorf("%q: %v", input, err)
		}
	}
}

func TestStackSlotSummaries(t *testing.T) {
	var f client.StackFit
	if err := json.Unmarshal([]byte(`{"name":"voice","stack":{"chat":"chat","parallel":4,"min_ctx":8192},"chat_ctx":8192,"fits":true,"members":[{"entry":"voice.chat","model":"chat","role":"chat","parallel":4,"slots":4},{"entry":"voice.speech.default","model":"vox","role":"speech","voice":"default","slots":2}]}`), &f); err != nil {
		t.Fatal(err)
	}
	out := ansi.Strip(newStacksView(nil).fitText(f, false))
	for _, want := range []string{"8192 tokens", "per request", "4 slots", "2 slots (inherited)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

func TestStackSamplingOverrides(t *testing.T) {
	api := &fakeStacksAPI{puts: map[string]string{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	v := newStacksView(&client.Client{Base: srv.URL, HTTP: srv.Client()})
	v.models = []client.Model{{Model: models.Model{ID: "chat"}}}
	v.editForm(&client.StackFit{Name: "voice", Stack: stacks.Stack{Chat: "chat"}})
	v.fSampling = settingsForm{Preset: "coding", Temperature: "0", TopK: "0", TopP: "0", MinP: "0", RepeatPenalty: "0", PresencePenalty: "0"}
	v.form = nil
	v.update(runCmd(v.fit()))
	if v.preview == nil {
		t.Fatal("sampling form did not reach fit")
	}
	runCmd(v.update(tea.KeyPressMsg{Code: tea.KeyEnter}))
	var saved stacks.Stack
	if err := json.Unmarshal([]byte(api.puts["/stacks/voice"]), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Preset != "coding" || saved.Sampling.TopK == nil || *saved.Sampling.TopK != 0 {
		t.Fatalf("preset or explicit top k zero lost: %+v", saved)
	}
	for _, value := range []*float64{saved.Sampling.Temperature, saved.Sampling.TopP, saved.Sampling.MinP, saved.Sampling.RepeatPenalty, saved.Sampling.PresencePenalty} {
		if value == nil || *value != 0 {
			t.Fatalf("explicit zero became inherited: %+v", saved.Sampling)
		}
	}
	out := ansi.Strip(v.fitText(client.StackFit{Name: "voice", Stack: saved}, false))
	for _, want := range []string{"preset coding", "temp 0", "top k 0", "top p 0", "min p 0", "repeat penalty 0", "presence penalty 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q: %s", want, out)
		}
	}
	v.editForm(&client.StackFit{Name: "voice", Stack: saved})
	if v.fSampling.Preset != "coding" || v.fSampling.Temperature != "0" || v.fSampling.TopK != "0" || v.fSampling.TopP != "0" ||
		v.fSampling.MinP != "0" || v.fSampling.RepeatPenalty != "0" || v.fSampling.PresencePenalty != "0" {
		t.Fatalf("reopen lost sampling overrides: %+v", v.fSampling)
	}
	// Clearing only temperature must not reset the other independent overrides.
	v.fSampling.Temperature = ""
	v.form = nil
	v.update(runCmd(v.fit()))
	if v.preview == nil || v.preview.fit.Stack.Sampling.Temperature != nil ||
		v.preview.fit.Stack.Sampling.TopK == nil || *v.preview.fit.Stack.Sampling.TopK != 0 || v.preview.fit.Stack.Preset != "coding" {
		t.Fatalf("independent inheritance lost: %+v", v.preview)
	}
	v.editForm(nil)
	if s, err := v.fSampling.Settings(); err != nil || s.Preset != "" || s.Sampling.Temperature != nil || s.Sampling.TopK != nil {
		t.Fatalf("new stack retained sampling: %+v, %v", s, err)
	}
}

func TestStrataSamplingForm(t *testing.T) {
	m := client.Model{Model: models.Model{ID: "chat", Engine: models.EngineStrata, Family: models.StrataInkling}}
	v := newModelsView(nil)
	run(v, v.editForm(m), 0)
	run(v, v.update(tea.WindowSizeMsg{Width: 160, Height: 100}), 0)
	run(v, v.update(tea.KeyPressMsg{Code: tea.KeyPgDown}), 0)
	view := ansi.Strip(v.render(160))
	for _, want := range []string{"Sampling defaults", "Temperature", "Top K", "1 to 64", "Top P", "greater than 0", "Min P", "Repeat penalty", "Presence penalty", "Strata default"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing Strata sampling control %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "llama.cpp default") || strings.Contains(view, "-2 to 2") || strings.Contains(view, "0 to 1000") {
		t.Errorf("Strata form offers llama.cpp limits/defaults:\n%s", view)
	}
	v.fields.Temperature = "0"
	if bar := strings.SplitN(ansi.Strip(v.render(160)), "\n", 2)[0]; !strings.Contains(bar, "Sampling defaults •") || strings.Contains(bar, "Model •") {
		t.Errorf("sampling edit marked wrong section: %s", bar)
	}
}

func TestStackSamplingEngineLimits(t *testing.T) {
	for _, tc := range []struct {
		engine string
		form   settingsForm
	}{
		{models.EngineStrata, settingsForm{TopK: "0"}},
		{models.EngineStrata, settingsForm{TopP: "0"}},
		{models.EngineStrata, settingsForm{PresencePenalty: "-1"}},
		{models.EngineEdge0, settingsForm{Preset: "coding"}},
		{models.EngineEdge0, settingsForm{Temperature: "0.5"}},
	} {
		v := newStacksView(nil)
		v.models = []client.Model{{Model: models.Model{ID: "chat", Engine: tc.engine, Family: models.StrataInkling}}}
		v.fChat, v.fName, v.fSampling = "chat", "voice", tc.form
		// Invalid engine-specific overrides must not issue a fit request.
		msg := runCmd(v.fit())
		if preview, ok := msg.(stackPreviewed); !ok || preview.err == nil {
			t.Fatalf("accepted %s sampling %+v", tc.engine, tc.form)
		}
		v.update(msg)
		if v.form == nil || !reflect.DeepEqual(v.fSampling, tc.form) || v.preview != nil {
			t.Fatal("invalid sampling must keep the draft editable")
		}
	}
}
