package models

import (
	"path/filepath"
	"testing"
)

func TestScanNemoChonk(t *testing.T) {
	root := t.TempDir()
	const prefix = "NemoChonk-Nano-95B-A7B-"
	for _, build := range []string{"Compact", "Ultra", "Vision", "DMTP5", "Draft", "Unknown"} {
		touch(t, filepath.Join(root, prefix+build+".strata"), 7)
	}
	for _, name := range []string{"tekken.json", "tokenizer.json", "generation_config.json", "chat_template.jinja"} {
		touch(t, filepath.Join(root, "tokenizer", name), 3)
	}
	all, err := Scan(root)
	if err != nil || len(all) != 2 {
		t.Fatalf("models: %+v, %v", all, err)
	}
	for i, build := range []string{"Compact", "Ultra"} {
		m := all[i]
		if m.Path != prefix+build+".strata" || m.Engine != EngineStrata || m.Family != StrataNemoChonk || m.Size != 7 || m.Shards != 1 || m.RAM != 0 {
			t.Errorf("pack: %+v", m)
		}
		if m.VisionPath != prefix+"Vision.strata" || m.VisionSize != 7 || !m.VisionEnabled(Settings{}) || m.VisionWeights(Settings{}) != 0 {
			t.Errorf("CPU image companion: %+v", m)
		}
		if m.VisionEnabled(Settings{Vision: new(false)}) || m.CanInstallVision(Settings{}) {
			t.Errorf("installed companion settings: %+v", m)
		}
	}
	m := Model{Engine: EngineStrata, Family: StrataNemoChonk}
	if !m.CanInstallVision(Settings{}) || m.CanInstallVision(Settings{Embedding: true}) {
		t.Fatal("incorrect companion installation eligibility")
	}
	if got := VisionBudget(StrataNemoChonk, 7); got != VisionBudget(StrataQwen4, 7) {
		t.Errorf("CPU image budget: %d", got)
	}
}

func TestNemoChonkContextAndSlots(t *testing.T) {
	m := Model{ID: "nano", Engine: EngineStrata, Family: StrataNemoChonk}
	for _, ctx := range []int{-1, 0, 1, 4095, 4096, 32768, 1048576, 1048577} {
		wantErr := ctx != 0 && (ctx < 4096 || ctx > 1048576)
		if err := m.CheckStrataContext(ctx); (err != nil) != wantErr {
			t.Errorf("context %d: %v, want error %v", ctx, err, wantErr)
		}
	}
	for _, other := range []Model{{}, {Engine: EngineStrata, Family: StrataQwen4}, {Family: StrataNemoChonk}} {
		if err := other.CheckStrataContext(1048577); err != nil {
			t.Errorf("restricted another engine: %v", err)
		}
	}
	for _, slots := range []int{-1, 0, 1, 2, 3, MaxParallel} {
		if err := m.CheckSlots(slots); (err != nil) != (slots < 0 || slots > 2) {
			t.Errorf("slots %d: %v", slots, err)
		}
	}
	if m.Slots(0) != 1 || m.MaxSlots() != 2 {
		t.Fatal("NCX must default to one slot and support an opt-in second slot")
	}
}

func TestNemoChonkSampling(t *testing.T) {
	m := Model{Engine: EngineStrata, Family: StrataNemoChonk}
	for _, tc := range []struct {
		name string
		s    Sampling
		bad  bool
	}{
		{"defaults", Sampling{}, false},
		{"neutral penalties", Sampling{RepeatPenalty: new(1.0), PresencePenalty: new(0.0)}, false},
		{"model card sampling", Sampling{Temperature: new(1.0), TopK: new(0), TopP: new(1.0), MinP: new(0.005)}, false},
		{"repetition", Sampling{RepeatPenalty: new(1.1)}, true},
		{"zero repetition", Sampling{RepeatPenalty: new(0.0)}, true},
		{"presence", Sampling{PresencePenalty: new(0.1)}, true},
		{"negative presence", Sampling{PresencePenalty: new(-0.1)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.CheckSampling(tc.s); (err != nil) != tc.bad {
				t.Errorf("sampling: %v, want error %v", err, tc.bad)
			}
		})
	}
}
