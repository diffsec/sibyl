package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
)

func TestStrataKVFormEdits(t *testing.T) {
	for _, family := range []string{models.StrataQwen4, models.StrataInkling, models.StrataNemoChonk} {
		t.Run(family, func(t *testing.T) {
			kv := "fp16"
			if family == models.StrataNemoChonk {
				kv = "int8"
			}
			m := client.Model{Model: models.Model{ID: "chat", Engine: models.EngineStrata, Family: family}, Settings: models.Settings{StrataKV: kv, Parallel: 2, CtxSize: 32768}}
			v := newModelsView(nil)
			v.list = []client.Model{m}
			run(v, v.editForm(m), 0)
			v.update(tea.WindowSizeMsg{Width: 160, Height: 100})
			view := ansi.Strip(v.render(160))
			for _, text := range []string{"Strata KV cache", kv, "precision", "GPU memory"} {
				if !strings.Contains(view, text) {
					t.Fatalf("missing %q: %s", text, view)
				}
			}
			if family == models.StrataNemoChonk && (!strings.Contains(view, "Empty uses bf16") || strings.Contains(view, "recommended int8")) {
				t.Fatalf("NCX default cache is misleading: %s", view)
			}
			// The selector must be reachable, and returning to its default must clear the override.
			for range 4 {
				run(v, v.update(tea.KeyPressMsg{Code: tea.KeyTab}), 0)
			}
			run(v, v.update(tea.KeyPressMsg{Code: tea.KeyLeft}), 0)
			if family == models.StrataQwen4 {
				run(v, v.update(tea.KeyPressMsg{Code: tea.KeyLeft}), 0)
			}
			if v.fields.StrataKV != "" {
				t.Fatalf("default did not clear override: %q", v.fields.StrataKV)
			}
			if family == models.StrataNemoChonk && !strings.Contains(ansi.Strip(v.render(160)), "Default (bf16)") {
				t.Fatal("reset cache selector does not show the BF16 default")
			}
			if !strings.Contains(ansi.Strip(v.render(160)), "Model •") {
				t.Fatal("cache change has no dirty marker")
			}
			s, err := v.fields.Settings()
			if err != nil || s.StrataKV != "" || s.Parallel != 2 || s.CtxSize != 32768 {
				t.Fatalf("cache reset lost independent settings: %+v %v", s, err)
			}
			v.form = nil
			run(v, v.update(modelSaved{id: m.ID, err: errors.New("cache rejected")}), 0)
			if v.form == nil || v.fields.StrataKV != "" || v.fields.Parallel != "2" {
				t.Fatal("API validation failure discarded the form edits")
			}
		})
	}
}

func TestStrataPrefillFormEdits(t *testing.T) {
	for _, tc := range []struct {
		engine, family string
	}{
		{models.EngineStrata, models.StrataNemoChonk},
		{models.EngineStrata, models.StrataQwen4},
		{models.EngineStrata, models.StrataInkling},
		{models.EngineEdge0, models.StrataNemoChonk},
		{"", models.StrataNemoChonk},
	} {
		t.Run(tc.engine+"/"+tc.family, func(t *testing.T) {
			ncx := tc.engine == models.EngineStrata && tc.family == models.StrataNemoChonk
			m := client.Model{Model: models.Model{ID: "chat", Engine: tc.engine, Family: tc.family}}
			if ncx {
				m.Settings = models.Settings{StrataPrefill: 4096, StrataKV: "int8", Parallel: 2, CtxSize: 32768}
			}
			v := newModelsView(nil)
			v.list = []client.Model{m}
			run(v, v.editForm(m), 0)
			v.update(tea.WindowSizeMsg{Width: 160, Height: 100})
			view := ansi.Strip(v.render(160))
			if !ncx {
				if strings.Contains(view, "Prefill chunk") || strings.Contains(ansi.Strip(v.details(m)), "Prefill chunk") {
					t.Fatal("unsupported model exposes prefill chunks")
				}
				return
			}
			for _, text := range []string{"Prefill chunk", "Automatic", "2048", "4096", "throughput", "cached experts", "measure the model again"} {
				if !strings.Contains(view, text) {
					t.Fatalf("missing %q: %s", text, view)
				}
			}
			// Traverse the actual form to the selector after Strata KV.
			for range 5 {
				run(v, v.update(tea.KeyPressMsg{Code: tea.KeyTab}), 0)
			}
			for _, step := range []struct {
				key  rune
				size int
			}{{tea.KeyLeft, 2048}, {tea.KeyLeft, 0}, {tea.KeyRight, 2048}, {tea.KeyRight, 4096}, {tea.KeyLeft, 2048}, {tea.KeyLeft, 0}} {
				run(v, v.update(tea.KeyPressMsg{Code: step.key}), 0)
				s, err := v.fields.Settings()
				if err != nil || s.StrataPrefill != step.size || s.StrataKV != "int8" || s.Parallel != 2 || s.CtxSize != 32768 {
					t.Fatalf("selection %d lost settings: %+v, %v", step.size, s, err)
				}
			}
			if !strings.Contains(ansi.Strip(v.render(160)), "Model •") {
				t.Fatal("prefill change has no dirty marker")
			}
			if !strings.Contains(summary(m.Settings), "Prefill chunk 4096") || strings.Contains(summary(models.Settings{}), "Prefill chunk") {
				t.Fatal("summary does not distinguish explicit and automatic chunks")
			}
			if !strings.Contains(ansi.Strip(v.details(m)), "Prefill chunk  4096") {
				t.Fatal("details omit the configured chunk")
			}
			m.Settings.StrataPrefill = 0
			if !strings.Contains(ansi.Strip(v.details(m)), "Prefill chunk  Automatic") {
				t.Fatal("details omit the automatic chunk")
			}
			v.form = nil
			run(v, v.update(modelSaved{id: m.ID, err: errors.New("prefill rejected")}), 0)
			if v.form == nil || v.fields.StrataPrefill != "" || v.fields.StrataKV != "int8" {
				t.Fatal("API validation failure discarded prefill edits")
			}
		})
	}
}
