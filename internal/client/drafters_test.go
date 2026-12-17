package client

import (
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestOrderWithParts(t *testing.T) {
	m := func(id string, drafter bool, draft string) Model {
		c := Model{Model: models.Model{ID: id, Drafter: drafter}}
		c.Settings.Speculative.DraftModel = draft
		return c
	}
	adapter := func(id string) Model { return Model{Model: models.Model{ID: id, Adapter: true}} }
	big := m("big", false, "b-drafter")
	big.Settings.LoRA = []models.LoRA{{Adapter: "agent"}}
	list := []Model{adapter("agent"), m("a-drafter", true, ""), big, m("b-drafter", true, ""), adapter("old"), m("small", false, "")}
	var ids []string
	for _, x := range OrderWithParts(list) {
		ids = append(ids, x.ID)
	}
	if got := strings.Join(ids, " "); got != "big agent b-drafter small a-drafter old" {
		t.Errorf("order = %s, want each part after its model and the unused ones last", got)
	}
	if u := PartUser(list[0], list); u != "big" {
		t.Errorf("user of the adapter = %q, want big", u)
	}
	if u := PartUser(list[4], list); u != "" {
		t.Errorf("user of the unused adapter = %q, want none", u)
	}
}

func TestAdapterChoices(t *testing.T) {
	withArch := func(m Model, arch string) Model { m.Meta = &models.Meta{Architecture: arch}; return m }
	base := withArch(Model{Model: models.Model{ID: "qwen"}}, "qwen3")
	base.Settings.LoRA = []models.LoRA{{Adapter: "listed"}}
	list := []Model{
		base,
		withArch(Model{Model: models.Model{ID: "agent", Adapter: true}}, "qwen3"),
		withArch(Model{Model: models.Model{ID: "other", Adapter: true}}, "llama"),
		withArch(Model{Model: models.Model{ID: "listed", Adapter: true}}, "llama"),
		withArch(Model{Model: models.Model{ID: "plain"}}, "qwen3"),
	}
	var ids []string
	for _, a := range AdapterChoices(list, base) {
		ids = append(ids, a.ID)
	}
	if got := strings.Join(ids, " "); got != "agent listed" {
		t.Errorf("choices = %s, want the adapter of the same architecture and the one already listed", got)
	}
	strata := base
	strata.Engine, strata.Settings.LoRA = models.EngineStrata, nil
	if got := AdapterChoices(list, strata); len(got) != 0 {
		t.Errorf("a Strata model got adapter choices %v", got)
	}
}
