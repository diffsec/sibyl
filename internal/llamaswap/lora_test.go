package llamaswap

import (
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
)

// A model with adapters loads each with --lora, in the order of its
// settings, at scale 0. The adapter files are not models of their own.
func TestGenerateLoRA(t *testing.T) {
	list := []models.Model{
		{ID: "qwen", Path: "qwen/qwen.gguf"},
		{ID: "agent", Path: "agent/agent.gguf", Adapter: true},
		{ID: "terse", Path: "terse/terse.gguf", Adapter: true, Pool: "pool-1"},
		{ID: "comma", Path: "a,b/a,b.gguf", Adapter: true},
		{ID: "pack", Path: "p/Inkling-2-Mini-SQ-4.strata", Engine: models.EngineStrata, Family: models.StrataInkling},
	}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), list, map[string]models.Settings{
		"qwen": {LoRA: []models.LoRA{{Adapter: "terse", Scale: 0.5}, {Adapter: "agent"}}},
		"pack": {LoRA: []models.LoRA{{Adapter: "agent"}}},
	})
	for _, id := range []string{"agent", "terse", "comma"} {
		if _, ok := cfg.Models[id]; ok {
			t.Errorf("the adapter %s is a llama-swap model", id)
		}
	}
	cmd := cfg.Models["qwen"].Cmd
	if !strings.Contains(cmd, "--lora /pools/pool-1/terse/terse.gguf --lora /models/agent/agent.gguf --lora-init-without-apply") {
		t.Errorf("cmd = %q, want both adapters in order at scale 0", cmd)
	}
	if len(issues) != 1 || issues[0].ID != "pack" || issues[0].Skipped || !strings.Contains(issues[0].Reason, "cannot load adapters") {
		t.Errorf("issues = %+v, want one for the Strata model", issues)
	}
	if strings.Contains(cfg.Models["pack"].Cmd, "--lora") {
		t.Errorf("the Strata model got adapters: %q", cfg.Models["pack"].Cmd)
	}

	// An adapter that cannot load drops them all, so the IDs that the
	// router sends never point at the wrong adapter.
	for name, lora := range map[string][]models.LoRA{
		"missing":       {{Adapter: "agent"}, {Adapter: "gone"}},
		"not adapter":   {{Adapter: "qwen"}},
		"comma in path": {{Adapter: "comma"}},
	} {
		cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), list, map[string]models.Settings{"qwen": {LoRA: lora}})
		if strings.Contains(cfg.Models["qwen"].Cmd, "--lora") || len(issues) != 1 || issues[0].Skipped {
			t.Errorf("%s: cmd %q issues %+v", name, cfg.Models["qwen"].Cmd, issues)
		}
	}
}
