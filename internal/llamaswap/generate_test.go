package llamaswap

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
)

var installed = []models.Model{
	{ID: "big-70b", Path: "big-70b-Q4_K_M-00001-of-00002.gguf"},
	{ID: "chat-14b", Path: "chat-14b-Q8_0.gguf"},
	{ID: "coder-32b", Path: "coder/coder-32b-Q4_K_M.gguf"},
	{ID: "embed", Path: "embed-f16.gguf"},
	{ID: "bad path", Path: "has space.gguf"},
}

func twoGPUs(layout hardware.Layout) hardware.Config {
	return hardware.Config{Backend: hardware.BackendHIP, GPUs: []int{1, 0}, Layout: layout}
}

func TestGenerateSpanDefault(t *testing.T) {
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), installed, map[string]models.Settings{
		"chat-14b":  {Layout: "gpu:0", CtxSize: 32768},
		"coder-32b": {Layout: "gpu:1"},
		"embed":     {Embedding: true},
	})

	if len(issues) != 1 || issues[0].ID != "bad path" || !issues[0].Skipped {
		t.Fatalf("issues = %+v, want only the model with a space in its path, skipped", issues)
	}
	big := cfg.Models["big-70b"].Cmd
	if !strings.Contains(big, "--split-mode layer --device ROCm0,ROCm1") {
		t.Errorf("spanning model cmd = %q", big)
	}
	if !strings.Contains(big, "--model /models/big-70b-Q4_K_M-00001-of-00002.gguf") {
		t.Errorf("spanning model path wrong: %q", big)
	}
	chat := cfg.Models["chat-14b"].Cmd
	if !strings.Contains(chat, "--split-mode none --device ROCm0") || !strings.Contains(chat, "--ctx-size 32768") {
		t.Errorf("pinned model cmd = %q", chat)
	}
	emb := cfg.Models["embed"].Cmd
	if !strings.Contains(emb, "--embedding") || strings.Contains(emb, "--jinja") || !strings.Contains(emb, "--device ROCm1") {
		t.Errorf("embedding model cmd = %q", emb)
	}

	m := cfg.Routing.Router.Settings.Matrix
	expand := func(expr string) string {
		for v, id := range m.Vars {
			expr = strings.ReplaceAll(expr, v+" ", id+" ")
			expr = strings.ReplaceAll(expr, v+")", id+")")
			if strings.HasSuffix(expr, v) {
				expr = strings.TrimSuffix(expr, v) + id
			}
		}
		return expr
	}
	if got := expand(m.Sets["pinned"]); got != "(chat-14b) & (coder-32b) & embed" {
		t.Errorf("pinned set = %q", got)
	}
	if got := expand(m.Sets["span-0"]); got != "big-70b & embed" {
		t.Errorf("span set = %q", got)
	}
	for v, id := range m.Vars {
		if id == "embed" && m.EvictCosts[v] != embeddingEvictCost {
			t.Errorf("embedding evict cost = %d", m.EvictCosts[v])
		}
	}
}

func TestGeneratePinDefaultAndVulkan(t *testing.T) {
	hw := twoGPUs(hardware.LayoutPin)
	hw.Backend = hardware.BackendVulkan
	cfg, _ := Generate(hw, installed[:3], nil)
	for id, e := range cfg.Models {
		if !strings.Contains(e.Cmd, "--split-mode none --device Vulkan0") {
			t.Errorf("%s: want pinned to Vulkan0 by default, cmd = %q", id, e.Cmd)
		}
	}
	if s := cfg.Routing.Router.Settings.Matrix.Sets; len(s) != 1 || s["pinned"] == "" {
		t.Errorf("sets = %+v", s)
	}
}

func TestGenerateSingleGPUNeverSplits(t *testing.T) {
	hw := hardware.Config{Backend: hardware.BackendHIP, GPUs: []int{0}, Layout: hardware.LayoutSpan}
	cfg, _ := Generate(hw, installed[:1], nil)
	if cmd := cfg.Models["big-70b"].Cmd; !strings.Contains(cmd, "--split-mode none --device ROCm0") {
		t.Errorf("cmd = %q", cmd)
	}
}

func TestGenerateNoModels(t *testing.T) {
	cfg, _ := Generate(hardware.Default(hardware.VariantAMD, nil), nil, nil)
	if cfg.Routing != nil || len(cfg.Models) != 0 {
		t.Errorf("want an empty config, got %+v", cfg)
	}
}

func TestDropIn(t *testing.T) {
	got := DropIn(hardware.VariantAMD, twoGPUs(hardware.LayoutSpan), "ghcr.io/diffsec", "1.2.3")
	for _, want := range []string{
		"Image=ghcr.io/diffsec/sibyl-llama-swap:1.2.3-hip\n",
		"Environment=HIP_VISIBLE_DEVICES=0,1\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("drop-in missing %q:\n%s", want, got)
		}
	}
	hw := hardware.Config{Backend: hardware.BackendVulkan, GPUs: []int{1}}
	if got := DropIn(hardware.VariantAMD, hw, "r", "t"); !strings.Contains(got, "Environment=GGML_VK_VISIBLE_DEVICES=1\n") {
		t.Errorf("vulkan drop-in:\n%s", got)
	}
}

// The image ships a default backend.conf. It must match the drop-in for the
// default hardware byte for byte, or the first apply restarts llama-swap.
// TestImageDefaultDropIn checks that the image's default drop-in for each
// variant matches DropIn(Default), so a first boot with no hardware.yaml
// does not restart llama-swap.
func TestImageDefaultDropIn(t *testing.T) {
	for _, v := range []hardware.Variant{hardware.VariantAMD, hardware.VariantNVIDIA, hardware.VariantIntel} {
		raw, err := os.ReadFile("../../os/rootfs/usr/share/sibyl/backend/" + string(v) + ".conf")
		if err != nil {
			t.Fatal(err)
		}
		got := strings.ReplaceAll(string(raw), "@IMAGE_TAG@", "tag")
		want := DropIn(v, hardware.Default(v, nil), "ghcr.io/diffsec", "tag")
		if got != want {
			t.Errorf("%s: image default drop-in differs from DropIn(Default()):\n--- image\n%s--- generated\n%s", v, got, want)
		}
	}
}

func TestDropInNVIDIA(t *testing.T) {
	hw := hardware.Config{Backend: hardware.BackendCUDA, GPUs: []int{1, 0}, Layout: hardware.LayoutSpan}
	got := DropIn(hardware.VariantNVIDIA, hw, "r", "t")
	for _, want := range []string{"Image=r/sibyl-llama-swap:t-cuda\n", "AddDevice=nvidia.com/gpu=all\n", "Environment=CUDA_VISIBLE_DEVICES=0,1\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("drop-in lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/dev/kfd") {
		t.Error("an NVIDIA drop-in adds /dev/kfd")
	}
	if DevicePrefix(hardware.BackendCUDA) != "CUDA" {
		t.Error("CUDA device prefix")
	}
}

func TestGenerateTuning(t *testing.T) {
	temp, draftMax := 0.6, 3
	ms := []models.Model{{ID: "big", Path: "big.gguf"}, {ID: "drafter", Path: "d/drafter.gguf"}}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), ms, map[string]models.Settings{
		"big": {
			CtxSize:     262144,
			Sampling:    models.Sampling{Temperature: &temp},
			Speculative: models.Speculative{Types: []string{"draft-dflash"}, DraftModel: "drafter", DraftMax: &draftMax},
			KVCache:     models.KVCache{TypeK: "q8_0", TypeV: "q8_0"},
		},
	})
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	cmd := cfg.Models["big"].Cmd
	for _, want := range []string{
		"--cache-type-k q8_0 --cache-type-v q8_0",
		"--temp 0.6",
		"--spec-type draft-dflash --spec-draft-model /models/d/drafter.gguf --spec-draft-n-max 3",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("cmd missing %q:\n%s", want, cmd)
		}
	}
}

func TestGenerateMissingDraftModel(t *testing.T) {
	ms := []models.Model{{ID: "big", Path: "big.gguf"}}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), ms, map[string]models.Settings{
		"big": {Speculative: models.Speculative{Types: []string{"draft-simple"}, DraftModel: "gone"}},
	})
	if len(issues) != 1 || issues[0].Skipped {
		t.Fatalf("issues = %+v, want one non-skipping issue", issues)
	}
	if strings.Contains(cfg.Models["big"].Cmd, "--spec-type") {
		t.Errorf("speculative flags emitted with a missing draft model: %s", cfg.Models["big"].Cmd)
	}
}

func TestGenerateSkipsDrafters(t *testing.T) {
	ms := []models.Model{{ID: "big", Path: "big.gguf"}, {ID: "dflash", Path: "d/dflash.gguf", Drafter: true}}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), ms, map[string]models.Settings{
		"big": {Speculative: models.Speculative{Types: []string{"draft-dflash"}, DraftModel: "dflash"}},
	})
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	if _, ok := cfg.Models["dflash"]; ok {
		t.Errorf("the drafter has its own llama-swap entry")
	}
	if !strings.Contains(cfg.Models["big"].Cmd, "--spec-draft-model /models/d/dflash.gguf") {
		t.Errorf("big cmd %s", cfg.Models["big"].Cmd)
	}
	for _, set := range cfg.Routing.Router.Settings.Matrix.Vars {
		if set == "dflash" {
			t.Errorf("the drafter is in the matrix: %+v", cfg.Routing)
		}
	}
}

func TestGenerateParallelAndSplit(t *testing.T) {
	ms := []models.Model{{ID: "big", Path: "big.gguf"}, {ID: "small", Path: "small.gguf"}}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), ms, map[string]models.Settings{
		"big":   {Parallel: 2, TensorSplit: []float64{3, 2}},
		"small": {Layout: "gpu:0", TensorSplit: []float64{1, 1}},
	})
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	if cmd := cfg.Models["big"].Cmd; !strings.Contains(cmd, "--tensor-split 3,2") || !strings.Contains(cmd, "--parallel 2") {
		t.Errorf("big cmd %s", cmd)
	}
	// One GPU has nothing to split.
	if cmd := cfg.Models["small"].Cmd; strings.Contains(cmd, "--tensor-split") || strings.Contains(cmd, "--parallel") {
		t.Errorf("small cmd %s", cmd)
	}
	for _, s := range []models.Settings{{Parallel: -1}, {Parallel: 65}, {TensorSplit: []float64{1, 1, 1}}, {TensorSplit: []float64{-1}},
		{Args: []string{"--parallel", "4"}}, {Args: []string{"-ts", "1,1"}}} {
		if err := s.Validate(2); err == nil {
			t.Errorf("%+v was accepted", s)
		}
	}
}

func TestGenerateBatchAndSplitMode(t *testing.T) {
	ms := []models.Model{{ID: "big", Path: "big.gguf"}, {ID: "small", Path: "small.gguf"}}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), ms, map[string]models.Settings{
		"big":   {Batch: 4096, UBatch: 1024, SplitMode: "row"},
		"small": {Layout: "gpu:0", SplitMode: "row"},
	})
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	if cmd := cfg.Models["big"].Cmd; !strings.Contains(cmd, "--split-mode row") || !strings.Contains(cmd, "--batch-size 4096") ||
		!strings.Contains(cmd, "--ubatch-size 1024") {
		t.Errorf("big cmd %s", cmd)
	}
	// One GPU does not split, whatever the split mode says.
	if cmd := cfg.Models["small"].Cmd; !strings.Contains(cmd, "--split-mode none") || strings.Contains(cmd, "batch-size") {
		t.Errorf("small cmd %s", cmd)
	}
}

func TestGenerateMoE(t *testing.T) {
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), installed[:2], map[string]models.Settings{
		"big-70b":  {MoE: models.MoE{CPULayers: models.AllLayers, CacheMiB: 8192}},
		"chat-14b": {MoE: models.MoE{CacheMiB: 512}},
	})
	if !strings.Contains(cfg.Models["big-70b"].Cmd, " --cpu-moe --moe-cache-mib 8192") {
		t.Errorf("cmd = %q", cfg.Models["big-70b"].Cmd)
	}
	if len(issues) != 1 || issues[0].ID != "chat-14b" || !issues[0].Skipped {
		t.Errorf("issues = %+v, want chat-14b skipped for a cache without host experts", issues)
	}
}

func TestGenerateReasoningEffort(t *testing.T) {
	ms := []models.Model{{ID: "big", Path: "big.gguf"}, {ID: "small", Path: "small.gguf"}, {ID: "embed", Path: "e.gguf"}}
	cfg, issues := Generate(twoGPUs(hardware.LayoutPin), ms, map[string]models.Settings{
		"big":   {Reasoning: &models.Reasoning{Var: "reasoning_effort", Value: "high"}},
		"small": {Reasoning: &models.Reasoning{Var: "enable_thinking", Value: "off"}},
		"embed": {Embedding: true, Reasoning: &models.Reasoning{Var: "reasoning_effort", Value: "high"}},
	})
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	// llama-swap splits cmd with POSIX shell rules, so the quoted JSON is
	// one argument.
	if want := `--chat-template-kwargs '{"reasoning_effort":"high"}'`; !strings.Contains(cfg.Models["big"].Cmd, want) {
		t.Errorf("cmd missing %q:\n%s", want, cfg.Models["big"].Cmd)
	}
	if want := `--chat-template-kwargs '{"enable_thinking":false}'`; !strings.Contains(cfg.Models["small"].Cmd, want) {
		t.Errorf("cmd missing %q:\n%s", want, cfg.Models["small"].Cmd)
	}
	if strings.Contains(cfg.Models["embed"].Cmd, "chat-template-kwargs") {
		t.Errorf("an embedding model got the reasoning effort: %s", cfg.Models["embed"].Cmd)
	}
}

func TestVisionCommands(t *testing.T) {
	gguf := models.Model{ID: "chat", Pool: "pool-2", Path: "chat/a.gguf", VisionPath: "chat/mmproj-F16.gguf"}
	ink := models.Model{ID: "ink", Path: "ink/Inkling-2-Mini-SQ-20.strata", Engine: models.EngineStrata,
		Family: models.StrataInkling, VisionPath: "ink/Inkling-2-Mini-Vision-v2.strata"}
	q4 := models.Model{ID: "q4", Pool: "pool-1", Path: "q4/Qwen4-35B-A3B-Balanced.strata", Engine: models.EngineStrata,
		Family: models.StrataQwen4, VisionPath: "q4/Qwen4-35B-A3B-Vision.strata"}
	ms := []models.Model{gguf, ink, q4}
	hw := twoGPUs(hardware.LayoutSpan)
	cfg, _ := Generate(hw, ms, map[string]models.Settings{"chat": {Backend: "vulkan"}})
	for id, want := range map[string]string{
		"chat": "--mmproj /pools/pool-2/chat/mmproj-F16.gguf",
		"ink":  "--vision /models/ink/Inkling-2-Mini-Vision-v2.strata",
		"q4":   "--vision /pools/pool-1/q4/Qwen4-35B-A3B-Vision.strata",
	} {
		if cmd := cfg.Models[id].Cmd; !strings.Contains(cmd, want) {
			t.Errorf("%s: want %q in %q", id, want, cmd)
		}
	}
	cfg, _ = Generate(hw, ms, map[string]models.Settings{
		"chat": {Embedding: true}, "ink": {Vision: new(false)}, "q4": {Vision: new(false)},
	})
	for _, m := range ms {
		cmd := cfg.Models[m.ID].Cmd
		if cmd == "" || strings.Contains(cmd, "--mmproj") || strings.Contains(cmd, "--vision") {
			t.Errorf("expected a text-only command for %s, got %q", m.ID, cmd)
		}
	}
}

func TestNemoChonkPlacement(t *testing.T) {
	m := models.Model{ID: "nano", Path: "nano/NemoChonk-Nano-95B-A7B-Compact.strata", Engine: models.EngineStrata, Family: models.StrataNemoChonk}
	for _, tc := range []struct {
		layout, gpu string
		notes       int
	}{
		{"span", "0", 1},
		{"gpu:1", "1", 0},
	} {
		cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), []models.Model{m},
			map[string]models.Settings{m.ID: {Layout: tc.layout, CtxSize: 65536}})
		cmd := cfg.Models[m.ID].Cmd
		if len(issues) != tc.notes || !strings.Contains(cmd, "--family nemochonk --alias nano --gpus "+tc.gpu+" --context 65536 ") ||
			strings.Contains(cmd, "--kv ") {
			t.Errorf("layout %s: cmd = %q, issues = %+v", tc.layout, cmd, issues)
		}
	}
	for _, st := range []models.Settings{{Parallel: 2, StrataKV: "int8"}, {Parallel: 3}, {StrataKV: "bf16"}, {StrataKV: "fp16"}} {
		cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), []models.Model{m},
			map[string]models.Settings{m.ID: st})
		if st.Parallel == 2 {
			if cmd := cfg.Models[m.ID].Cmd; !strings.Contains(cmd, "--parallel 2 --kv int8") {
				t.Errorf("NCX opt-in settings lost: %q, issues = %+v", cmd, issues)
			}
		} else if _, ok := cfg.Models[m.ID]; ok {
			t.Errorf("unsupported NCX settings generated a model: %+v", st)
		}
	}
}

func TestGenerateStrataPrefill(t *testing.T) {
	for _, tc := range []struct {
		name, engine, family string
		supported            bool
	}{
		{"nemochonk", models.EngineStrata, models.StrataNemoChonk, true},
		{"qwen4", models.EngineStrata, models.StrataQwen4, false},
		{"inkling", models.EngineStrata, models.StrataInkling, false},
		{"unknown", models.EngineStrata, "unknown", false},
		{"gguf", "", models.StrataNemoChonk, false},
		{"edge0", models.EngineEdge0, models.StrataNemoChonk, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := models.Model{ID: tc.name, Path: tc.name + "/model", Engine: tc.engine, Family: tc.family}
			for _, st := range []models.Settings{
				{StrataPrefill: 2048}, {StrataPrefill: 4096}, {StrataPrefill: -1}, {StrataPrefill: 1024},
				{StrataPrefill: 2049}, {StrataPrefill: 8192}, {StrataDynamicPrefill: true},
				{StrataDynamicPrefill: true, StrataPrefill: 2048}, {StrataDynamicPrefill: true, StrataPrefill: 4096},
			} {
				st.Layout = "gpu:0"
				size := st.StrataPrefill
				plans := []StackPlan{{Name: "stack", Members: []StackMember{{Entry: "stack.chat", Model: m.ID, Settings: st}}}}
				cfg, issues := GenerateStacks(twoGPUs(hardware.LayoutPin), []models.Model{m}, map[string]models.Settings{m.ID: st}, plans)
				valid := tc.supported && ((st.StrataDynamicPrefill && size == 0) || (!st.StrataDynamicPrefill && (size == 2048 || size == 4096)))
				flag := " --prefill " + strconv.Itoa(size)
				if st.StrataDynamicPrefill {
					flag = " --dynamic-prefill"
				}
				for _, id := range []string{m.ID, "stack.chat"} {
					entry, ok := cfg.Models[id]
					if ok != valid {
						t.Errorf("prefill %d: %s presence = %v, issues = %+v", size, id, ok, issues)
					}
					if valid && (!strings.HasSuffix(entry.Cmd, flag) || (st.StrataDynamicPrefill && strings.Contains(entry.Cmd, " --prefill "))) {
						t.Errorf("prefill %d: %s command = %q", size, id, entry.Cmd)
					}
				}
				if valid {
					if len(issues) != 0 {
						t.Errorf("prefill %d: issues = %+v", size, issues)
					}
				} else {
					for _, id := range []string{m.ID, "stack.chat"} {
						found := false
						for _, issue := range issues {
							if issue.ID == id && issue.Skipped && strings.Contains(issue.Reason, "strata_") {
								found = true
							}
						}
						if !found {
							t.Errorf("prefill %d: missing rejection for %s: %+v", size, id, issues)
						}
					}
					if cfg.Routing != nil {
						t.Errorf("prefill %d: rejected stack remains routable", size)
					}
				}
			}
		})
	}
}

func TestGenerateStackStrataPrefill(t *testing.T) {
	m := models.Model{ID: "nano", Path: "nano/NemoChonk-Nano-95B-A7B-Compact.strata", Engine: models.EngineStrata, Family: models.StrataNemoChonk}
	for _, sizes := range [][2]int{{0, 2048}, {2048, 4096}, {4096, 0}} {
		st := models.Settings{Layout: "gpu:0", StrataPrefill: sizes[0]}
		stack := st
		stack.StrataPrefill = sizes[1]
		cfg, issues := GenerateStacks(twoGPUs(hardware.LayoutPin), []models.Model{m}, map[string]models.Settings{m.ID: st},
			[]StackPlan{{Name: "stack", Members: []StackMember{{Entry: "stack.chat", Model: m.ID, Settings: stack}}}})
		if len(issues) != 0 {
			t.Fatalf("prefill %v: issues = %+v", sizes, issues)
		}
		for id, size := range map[string]int{m.ID: sizes[0], "stack.chat": sizes[1]} {
			cmd := cfg.Models[id].Cmd
			if size == 0 {
				if cmd == "" || strings.Contains(cmd, "--prefill") {
					t.Errorf("%s: automatic prefill command = %q", id, cmd)
				}
			} else if !strings.HasSuffix(cmd, " --prefill "+strconv.Itoa(size)) {
				t.Errorf("%s: prefill %d command = %q", id, size, cmd)
			}
		}
	}
	for _, parallel := range []int{1, 2} {
		st := models.Settings{Layout: "gpu:0", Parallel: parallel, StrataDynamicPrefill: true}
		cfg, issues := GenerateStacks(twoGPUs(hardware.LayoutPin), []models.Model{m}, map[string]models.Settings{m.ID: st},
			[]StackPlan{{Name: "stack", Members: []StackMember{{Entry: "stack.chat", Model: m.ID, Settings: st}}}})
		if len(issues) != 0 {
			t.Fatalf("dynamic prefill %d slots: issues = %+v", parallel, issues)
		}
		for _, id := range []string{m.ID, "stack.chat"} {
			cmd := cfg.Models[id].Cmd
			if !strings.HasSuffix(cmd, " --dynamic-prefill") || strings.Contains(cmd, " --prefill ") ||
				!strings.Contains(cmd, " --parallel "+strconv.Itoa(parallel)) {
				t.Errorf("%s: dynamic prefill %d slots command = %q", id, parallel, cmd)
			}
		}
	}
}

func TestDynamicPolicyOverrides(t *testing.T) {
	m := models.Model{ID: "nano", Path: "nano/model.strata", Engine: models.EngineStrata, Family: models.StrataNemoChonk}
	for _, flag := range []string{"--no-weighted-prefill", "--no-tail-cache", "--batch-moe", "--persistent-cache", "--hip-peer"} {
		st := models.Settings{Layout: "gpu:0", Parallel: 1, StrataDynamicPrefill: true, Args: []string{flag, "--print-config"}}
		stack := st
		stack.Parallel = 2
		cfg, issues := GenerateStacks(twoGPUs(hardware.LayoutPin), []models.Model{m}, map[string]models.Settings{m.ID: st},
			[]StackPlan{{Name: "stack", Members: []StackMember{{Entry: "stack.chat", Model: m.ID, Settings: stack}}}})
		solo, paired := cfg.Models[m.ID].Cmd, cfg.Models["stack.chat"].Cmd
		if len(issues) != 0 || solo == "" || strings.Contains(solo, flag) || strings.Count(paired, flag) != 1 ||
			strings.Contains(solo+paired, "--print-config") {
			t.Errorf("policy %s: solo=%q stack=%q issues=%v", flag, solo, paired, issues)
		}
	}
}

func TestGenerateStrata(t *testing.T) {
	ink := models.Model{ID: "inkling-2-mini-sq-20", Path: "Inkling-2-Mini-SQ-20/Inkling-2-Mini-SQ-20.strata", Engine: models.EngineStrata, Family: models.StrataInkling}
	q4 := models.Model{ID: "qwen4-35b-a3b-balanced", Path: "Qwen4-35B-A3B-Balanced/Qwen4-35B-A3B-Balanced.strata", Engine: models.EngineStrata, Family: models.StrataQwen4}
	both := []models.Model{ink, q4}

	settings := map[string]models.Settings{
		"inkling-2-mini-sq-20":   {Layout: "gpu:1", CtxSize: 65536},
		"qwen4-35b-a3b-balanced": {Layout: "gpu:0"},
	}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), both, settings)
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	want := StrataLauncher + " --pack /models/Inkling-2-Mini-SQ-20/Inkling-2-Mini-SQ-20.strata --family inkling --alias inkling-2-mini-sq-20 --gpus 1 --context 65536 --port ${PORT}"
	if cmd := cfg.Models["inkling-2-mini-sq-20"].Cmd; cmd != want {
		t.Errorf("inkling cmd = %q, want %q", cmd, want)
	}
	want = StrataLauncher + " --pack /models/Qwen4-35B-A3B-Balanced/Qwen4-35B-A3B-Balanced.strata --family qwen4 --alias qwen4-35b-a3b-balanced --gpus 0 --context 32768 --port ${PORT}"
	if cmd := cfg.Models["qwen4-35b-a3b-balanced"].Cmd; cmd != want {
		t.Errorf("qwen4 cmd = %q, want %q", cmd, want)
	}

	for _, m := range both {
		for _, kv := range m.StrataKVTypes() {
			cfg, issues := Generate(twoGPUs(hardware.LayoutPin), []models.Model{m},
				map[string]models.Settings{m.ID: {StrataKV: kv}})
			if len(issues) != 0 || !strings.Contains(cfg.Models[m.ID].Cmd, " --kv "+kv) {
				t.Errorf("%s cache %s: config = %+v, issues = %+v", m.ID, kv, cfg.Models, issues)
			}
		}
	}
	for _, tc := range []struct {
		m  models.Model
		kv string
	}{
		{q4, "fp8"}, {q4, "unknown"}, {ink, "int8"},
		{models.Model{ID: "gguf", Path: "model.gguf"}, "fp16"},
		{models.Model{ID: "edge0", Path: "edge0", Engine: models.EngineEdge0}, "fp16"},
		{models.Model{ID: "unknown", Engine: models.EngineStrata, Family: "unknown"}, "int8"},
	} {
		cfg, issues := Generate(twoGPUs(hardware.LayoutPin), []models.Model{tc.m},
			map[string]models.Settings{tc.m.ID: {StrataKV: tc.kv}})
		if len(cfg.Models) != 0 || len(issues) != 1 || !issues[0].Skipped || !strings.Contains(issues[0].Reason, "strata_kv") {
			t.Errorf("%s cache %s: config = %+v, issues = %+v", tc.m.ID, tc.kv, cfg.Models, issues)
		}
	}

	settings[ink.ID] = models.Settings{Parallel: 64}
	settings[q4.ID] = models.Settings{Parallel: 9}
	cfg, issues = Generate(twoGPUs(hardware.LayoutSpan), both, settings)
	if !strings.Contains(cfg.Models[ink.ID].Cmd, "--parallel 64") || cfg.Models[q4.ID].Cmd != "" ||
		len(issues) != 1 || !issues[0].Skipped || issues[0].ID != q4.ID {
		t.Fatalf("family-specific slot limits: models = %+v, issues = %+v", cfg.Models, issues)
	}

	// Spanning: Inkling splits its experts across both GPUs. The Qwen4
	// engine runs on one GPU, so it goes to GPU 0 with a note.
	cfg, issues = Generate(twoGPUs(hardware.LayoutSpan), both, nil)
	if !strings.Contains(cfg.Models["inkling-2-mini-sq-20"].Cmd, " --gpus 0,1 ") {
		t.Errorf("inkling span cmd = %q", cfg.Models["inkling-2-mini-sq-20"].Cmd)
	}
	if !strings.Contains(cfg.Models["qwen4-35b-a3b-balanced"].Cmd, " --gpus 0 ") {
		t.Errorf("qwen4 span cmd = %q", cfg.Models["qwen4-35b-a3b-balanced"].Cmd)
	}
	if len(issues) != 1 || issues[0].ID != "qwen4-35b-a3b-balanced" || issues[0].Skipped {
		t.Errorf("want one note for the Qwen4 model: %+v", issues)
	}
	mx := cfg.Routing.Router.Settings.Matrix
	if len(mx.Sets) != 2 || mx.Sets["pinned"] == "" {
		t.Errorf("Qwen4 must be pinned, Inkling must span: sets = %+v", mx.Sets)
	}

	// The engines are built for HIP only, and have no embedding mode.
	hw := twoGPUs(hardware.LayoutSpan)
	hw.Backend = hardware.BackendVulkan
	cfg, issues = Generate(hw, both, nil)
	if len(cfg.Models) != 0 || len(issues) < 2 {
		t.Errorf("want both skipped on vulkan: models = %+v, issues = %+v", cfg.Models, issues)
	}
	cfg, _ = Generate(twoGPUs(hardware.LayoutSpan), []models.Model{ink}, map[string]models.Settings{"inkling-2-mini-sq-20": {Embedding: true}})
	if _, ok := cfg.Models["inkling-2-mini-sq-20"]; ok {
		t.Error("a Strata model cannot be an embedding model")
	}
}

func TestGenerateEdge0(t *testing.T) {
	edge0 := models.Model{ID: "edge0-145b-q3k", Path: "Edge0-145B-q3k", Engine: models.EngineEdge0, Context: 262144}
	chat := models.Model{ID: "chat-14b", Path: "chat-14b-Q8_0.gguf"}
	both := []models.Model{chat, edge0}

	// Spanning: a layer split across every selected GPU, in a set of its own.
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), both, nil)
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	want := Edge0Launcher + " --model-dir /models/Edge0-145B-q3k --alias edge0-145b-q3k --gpus 0,1 --context 131072 --port ${PORT}"
	if cmd := cfg.Models["edge0-145b-q3k"].Cmd; cmd != want {
		t.Errorf("span cmd = %q, want %q", cmd, want)
	}
	mx := cfg.Routing.Router.Settings.Matrix
	if len(mx.Sets) != 2 || mx.Sets["pinned"] != "" {
		t.Errorf("two spanning models must each run alone: sets = %+v", mx.Sets)
	}

	// Pinned to GPU 1: the chat model on GPU 0 can run beside it.
	settings := map[string]models.Settings{
		"edge0-145b-q3k": {Layout: "gpu:1", CtxSize: 65536},
		"chat-14b":       {Layout: "gpu:0"},
	}
	cfg, issues = Generate(twoGPUs(hardware.LayoutSpan), both, settings)
	if len(issues) != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	want = Edge0Launcher + " --model-dir /models/Edge0-145B-q3k --alias edge0-145b-q3k --gpus 1 --context 65536 --port ${PORT}"
	if cmd := cfg.Models["edge0-145b-q3k"].Cmd; cmd != want {
		t.Errorf("pinned cmd = %q, want %q", cmd, want)
	}
	mx = cfg.Routing.Router.Settings.Matrix
	if len(mx.Sets) != 1 || strings.Count(mx.Sets["pinned"], "&") != 1 {
		t.Errorf("models on different GPUs must share one set: sets = %+v", mx.Sets)
	}

	// The engine is built for HIP only.
	hw := twoGPUs(hardware.LayoutSpan)
	hw.Backend = hardware.BackendVulkan
	cfg, issues = Generate(hw, both, nil)
	if _, ok := cfg.Models["edge0-145b-q3k"]; ok || len(issues) != 1 || !issues[0].Skipped {
		t.Errorf("want the Edge0 model skipped on vulkan: models = %+v, issues = %+v", cfg.Models, issues)
	}
	if _, ok := cfg.Models["chat-14b"]; !ok {
		t.Error("the GGUF model must stay")
	}
}

// A model with backend vulkan on the HIP image runs the Vulkan build, with
// its own library path and Vulkan device names. The setting does not apply
// where the image has no such build, or to an engine model.
func TestGenerateModelBackend(t *testing.T) {
	gguf := models.Model{ID: "qwen4-35b-a3b-q8_0", Path: "Qwen4-35B-A3B-Q8_0/Qwen4-35B-A3B-Q8_0-00001-of-00002.gguf"}
	other := models.Model{ID: "small", Path: "small.gguf"}
	ink := models.Model{ID: "ink", Path: "Ink/Ink.strata", Engine: models.EngineStrata, Family: models.StrataInkling}
	all := []models.Model{gguf, other, ink}
	settings := map[string]models.Settings{
		"qwen4-35b-a3b-q8_0": {Layout: "span", Backend: "vulkan"},
		"small":              {Layout: "gpu:0"},
		"ink":                {Layout: "gpu:1", Backend: "vulkan"},
	}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), all, settings)
	q := cfg.Models["qwen4-35b-a3b-q8_0"]
	if !strings.HasPrefix(q.Cmd, VulkanServerBinary+" ") || !strings.Contains(q.Cmd, " --device Vulkan0,Vulkan1") {
		t.Errorf("vulkan cmd = %q", q.Cmd)
	}
	if len(q.Env) != 1 || q.Env[0] != "LD_LIBRARY_PATH="+VulkanLibDir {
		t.Errorf("vulkan env = %v", q.Env)
	}
	s := cfg.Models["small"]
	if !strings.HasPrefix(s.Cmd, ServerBinary+" ") || !strings.Contains(s.Cmd, " --device ROCm0") || s.Env != nil {
		t.Errorf("hip cmd = %q, env = %v", s.Cmd, s.Env)
	}
	if !strings.HasPrefix(cfg.Models["ink"].Cmd, StrataLauncher) {
		t.Errorf("strata cmd = %q", cfg.Models["ink"].Cmd)
	}
	if len(issues) != 1 || issues[0].ID != "ink" || issues[0].Skipped {
		t.Errorf("want one note for the Strata model: %+v", issues)
	}

	// The CUDA image has no HIP build: the model stays on CUDA.
	hw := twoGPUs(hardware.LayoutSpan)
	hw.Backend = hardware.BackendCUDA
	cfg, issues = Generate(hw, []models.Model{other}, map[string]models.Settings{"small": {Backend: "hip"}})
	if c := cfg.Models["small"].Cmd; !strings.HasPrefix(c, ServerBinary+" ") || !strings.Contains(c, "CUDA0") {
		t.Errorf("cuda cmd = %q", c)
	}
	if len(issues) != 1 || issues[0].Skipped {
		t.Errorf("want one note: %+v", issues)
	}
}

// The HIP drop-in also limits the Vulkan build to the selected GPUs.
func TestDropInHIPVulkanDevices(t *testing.T) {
	hw := hardware.Config{Backend: hardware.BackendHIP, GPUs: []int{1, 0}}
	got := DropIn(hardware.VariantAMD, hw, "r", "t")
	for _, want := range []string{"Environment=HIP_VISIBLE_DEVICES=0,1\n", "Environment=GGML_VK_VISIBLE_DEVICES=0,1\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("drop-in missing %q:\n%s", want, got)
		}
	}
}

// TestGenerateVoice checks that a voice model loads its projector without a
// chat template, runs on one GPU, and replaces the chat models of that GPU.
func TestGenerateVoice(t *testing.T) {
	ms := []models.Model{
		{ID: "chat", Path: "chat.gguf"},
		{ID: "voxcpm2", Path: "VoxCPM2/VoxCPM2-Q8_0.gguf", VisionPath: "VoxCPM2/mmproj-VoxCPM2-BF16.gguf", Kind: models.KindSpeech},
		{ID: "asr", Path: "asr/Qwen3-ASR-1.7B-Q8_0.gguf", VisionPath: "asr/mmproj-Qwen3-ASR-1.7B-Q8_0.gguf", Kind: models.KindTranscription},
	}
	cfg, issues := Generate(twoGPUs(hardware.LayoutSpan), ms, map[string]models.Settings{
		"chat":    {Layout: "gpu:1"},
		"voxcpm2": {Layout: "span", CtxSize: 4096, LoRA: []models.LoRA{{Adapter: "chat"}}},
	})
	if len(issues) != 2 || !strings.Contains(issues[0].Reason+issues[1].Reason, "runs on one GPU") ||
		!strings.Contains(issues[0].Reason+issues[1].Reason, "without a draft model") {
		t.Errorf("issues = %+v", issues)
	}
	vox := cfg.Models["voxcpm2"].Cmd
	for _, want := range []string{"--mmproj /models/VoxCPM2/mmproj-VoxCPM2-BF16.gguf", "--split-mode none --device ROCm1", "--ctx-size 4096"} {
		if !strings.Contains(vox, want) {
			t.Errorf("speech cmd lacks %q: %q", want, vox)
		}
	}
	if strings.Contains(vox, "--jinja") || strings.Contains(vox, "--lora") {
		t.Errorf("speech cmd has chat flags: %q", vox)
	}
	if asr := cfg.Models["asr"].Cmd; !strings.Contains(asr, "--mmproj /models/asr/mmproj-Qwen3-ASR-1.7B-Q8_0.gguf") || !strings.Contains(asr, "--device ROCm1") {
		t.Errorf("transcription cmd = %q", asr)
	}
	m := cfg.Routing.Router.Settings.Matrix
	fields := strings.Fields(strings.NewReplacer("(", "( ", ")", " )").Replace(m.Sets["pinned"]))
	for i, v := range fields {
		if id, ok := m.Vars[v]; ok {
			fields[i] = id
		}
	}
	set := strings.NewReplacer("( ", "(", " )", ")").Replace(strings.Join(fields, " "))
	if set != "(chat | voxcpm2 | asr)" {
		t.Errorf("pinned set = %q, want the voice models in place of the chat model on GPU 1", set)
	}

	_, issues = Generate(twoGPUs(hardware.LayoutSpan), ms[1:2], map[string]models.Settings{"voxcpm2": {Embedding: true}})
	if len(issues) != 1 || !issues[0].Skipped {
		t.Errorf("an embedding speech model: issues = %+v", issues)
	}
}

// expandSet returns a matrix set with its variables replaced by model IDs.
func expandSet(m Matrix, set string) string {
	fields := strings.Fields(strings.NewReplacer("(", "( ", ")", " )").Replace(m.Sets[set]))
	for i, v := range fields {
		if id, ok := m.Vars[v]; ok {
			fields[i] = id
		}
	}
	return strings.NewReplacer("( ", "(", " )", ")").Replace(strings.Join(fields, " "))
}

// TestGenerateStacks checks that a stack gets an entry for each member
// with the stack's settings, a set that runs the members with the
// embedding models, and the embedding models' evict cost. A stack that
// loses a member does not run.
func TestGenerateStacks(t *testing.T) {
	ms := []models.Model{
		{ID: "inkling", Path: "Inkling/Inkling-2-Mini-SQ-20.strata", Engine: models.EngineStrata, Family: models.StrataInkling},
		{ID: "vox", Path: "VoxCPM2/VoxCPM2-Q8_0.gguf", VisionPath: "VoxCPM2/mmproj-VoxCPM2-BF16.gguf", Kind: models.KindSpeech},
		{ID: "embed", Path: "embed-f16.gguf"},
	}
	settings := map[string]models.Settings{"embed": {Embedding: true}}
	plans := []StackPlan{
		{Name: "hermes", Members: []StackMember{
			{Entry: "hermes.chat", Model: "inkling", Settings: models.Settings{CtxSize: 65536, StrataKV: "fp8"}},
			{Entry: "hermes.speech.default", Model: "vox", Settings: models.Settings{Layout: "gpu:0", CtxSize: 4096}},
		}},
		{Name: "broken", Members: []StackMember{
			{Entry: "broken.chat", Model: "inkling"},
			{Entry: "broken.speech.default", Model: "gone"},
		}},
		{Name: "invalid-cache", Members: []StackMember{
			{Entry: "invalid-cache.chat", Model: "inkling", Settings: models.Settings{StrataKV: "int8"}},
		}},
	}
	cfg, issues := GenerateStacks(twoGPUs(hardware.LayoutSpan), ms, settings, plans)

	chat := cfg.Models["hermes.chat"]
	if !chat.Unlisted || chat.Name != "hermes.chat" || !strings.Contains(chat.Cmd, "--context 65536") || !strings.Contains(chat.Cmd, "--gpus 0,1") {
		t.Errorf("chat entry = %+v", chat)
	}
	if !strings.Contains(chat.Cmd, "--alias hermes.chat ") {
		t.Errorf("stack shares the standalone Strata work directory: %s", chat.Cmd)
	}
	if !strings.Contains(chat.Cmd, " --kv fp8") || strings.Contains(cfg.Models["inkling"].Cmd, " --kv ") {
		t.Errorf("stack cache setting leaked or was lost: stack = %q, standalone = %q", chat.Cmd, cfg.Models["inkling"].Cmd)
	}
	vox := cfg.Models["hermes.speech.default"]
	if !vox.Unlisted || !strings.Contains(vox.Cmd, "--device ROCm0") || !strings.Contains(vox.Cmd, "--ctx-size 4096") {
		t.Errorf("speech entry = %+v", vox)
	}
	if _, ok := cfg.Models["vox"]; !ok {
		t.Error("the plain entry of a stack member is gone")
	}
	if _, ok := cfg.Models["broken.chat"]; ok {
		t.Error("a stack with a missing member got entries")
	}
	if _, ok := cfg.Models["invalid-cache.chat"]; ok {
		t.Error("a stack with an unsupported cache format got an entry")
	}
	var lost bool
	for _, is := range issues {
		if is.ID == "broken" && is.Skipped {
			lost = true
		}
	}
	if !lost {
		t.Errorf("issues = %+v, want the broken stack skipped", issues)
	}

	m := cfg.Routing.Router.Settings.Matrix
	if got := expandSet(m, "stack-hermes"); got != "hermes.chat & hermes.speech.default & embed" {
		t.Errorf("stack set = %q", got)
	}
	if _, ok := m.Sets["stack-broken"]; ok {
		t.Error("the broken stack has a set")
	}
	for v, id := range m.Vars {
		if strings.HasPrefix(id, "hermes.") || id == "embed" {
			if m.EvictCosts[v] != embeddingEvictCost {
				t.Errorf("evict cost of %s = %d", id, m.EvictCosts[v])
			}
		}
	}
	for name, set := range m.Sets {
		if name != "stack-hermes" && strings.Contains(expandSet(m, name), "hermes.") {
			t.Errorf("set %s = %q holds a stack member", name, set)
		}
	}
}
