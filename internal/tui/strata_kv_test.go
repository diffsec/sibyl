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
