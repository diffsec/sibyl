package models

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
)

// writeTensors writes a GGUF file with the keys and the tensors, and
// returns its path.
func writeTensors(t *testing.T, kv map[string]any, ts []gguf.Tensor) string {
	t.Helper()
	data, err := gguf.EncodeTensors(kv, ts)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "f.gguf")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func tensor(name string, dims ...int64) gguf.Tensor {
	n := int64(1)
	for _, d := range dims {
		n *= d
	}
	return gguf.Tensor{Name: name, Size: n, Dims: dims}
}

// baseMeta is a llama model with a 64-wide embedding, one block and a
// vocabulary of 32 tokens.
func baseMeta(t *testing.T) Meta {
	t.Helper()
	m, err := ReadMeta(writeTensors(t, map[string]any{"general.architecture": "llama", "llama.block_count": 1}, []gguf.Tensor{
		tensor("token_embd.weight", 64, 32),
		tensor("blk.0.attn_q.weight", 64, 64),
		tensor("blk.0.ffn_down.weight", 128, 64),
		tensor("output.weight", 64, 32),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func adapterMeta(t *testing.T, kv map[string]any, ts ...gguf.Tensor) Meta {
	t.Helper()
	all := map[string]any{"general.architecture": "llama", "general.type": "adapter", "adapter.type": "lora", "adapter.lora.alpha": float32(16)}
	maps.Copy(all, kv)
	m, err := ReadMeta(writeTensors(t, all, ts))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A rank 8 adapter of the attention query and the token embedding.
var goodAdapter = []gguf.Tensor{
	tensor("blk.0.attn_q.weight.lora_a", 64, 8),
	tensor("blk.0.attn_q.weight.lora_b", 8, 64),
	tensor("token_embd.weight.lora_a", 8, 32),
	tensor("token_embd.weight.lora_b", 8, 64),
	tensor("blk.0.attn_norm.weight", 64),
}

func TestReadMetaOfAnAdapter(t *testing.T) {
	a := adapterMeta(t, map[string]any{"adapter.alora.invocation_tokens": []int{5, 6}}, goodAdapter...)
	if !a.IsAdapter() || a.Adapter == nil || a.Adapter.Type != "lora" || a.Adapter.Alpha != 16 || !a.Adapter.ALoRA {
		t.Fatalf("adapter meta = %+v %+v", a, a.Adapter)
	}
	if a.GPUWeights == 0 {
		t.Error("the adapter's tensors were not counted as GPU weights")
	}
	if m := baseMeta(t); m.IsAdapter() || m.Adapter != nil {
		t.Errorf("a model file was read as an adapter: %+v", m.Adapter)
	}
}

func TestCheckLoRA(t *testing.T) {
	base := baseMeta(t)
	if err := base.CheckLoRA(adapterMeta(t, nil, goodAdapter...)); err != nil {
		t.Fatalf("a matching adapter was refused: %v", err)
	}
	cases := []struct {
		name string
		kv   map[string]any
		ts   []gguf.Tensor
		want string
	}{
		{"another architecture", map[string]any{"general.architecture": "qwen3"}, goodAdapter, "for qwen3 models"},
		{"a control vector", map[string]any{"adapter.type": "control_vector"}, goodAdapter, "LoRA adapters only"},
		{"a tensor the model lacks", nil, []gguf.Tensor{
			tensor("blk.1.attn_q.weight.lora_a", 64, 8), tensor("blk.1.attn_q.weight.lora_b", 8, 64)}, "does not have"},
		{"a wider model", nil, []gguf.Tensor{
			tensor("blk.0.attn_q.weight.lora_a", 96, 8), tensor("blk.0.attn_q.weight.lora_b", 8, 64)}, "another shape"},
		{"a token embedding the wrong way round", nil, []gguf.Tensor{
			tensor("token_embd.weight.lora_a", 64, 8), tensor("token_embd.weight.lora_b", 8, 32)}, "another shape"},
		{"an untransposed lora_a", nil, []gguf.Tensor{
			tensor("blk.0.ffn_down.weight.lora_a", 128, 8), tensor("blk.0.ffn_down.weight.lora_b", 4, 64)}, "not transposed"},
		{"half a pair", nil, []gguf.Tensor{tensor("blk.0.attn_q.weight.lora_a", 64, 8)}, "one half"},
		{"a full weight", nil, []gguf.Tensor{tensor("blk.0.attn_q.weight", 64, 64)}, "not a LoRA tensor"},
	}
	for _, c := range cases {
		err := base.CheckLoRA(adapterMeta(t, c.kv, c.ts...))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if err := base.CheckLoRA(base); err == nil {
		t.Error("a model file was accepted as an adapter")
	}
}

// The adapters share the model's GPUs, so the automatic context is
// shorter with them.
func TestFitCountsAdapters(t *testing.T) {
	m := Meta{ContextLength: 1 << 20, KElems: 1024, VElems: 1024, AttentionLayers: 1}
	without := m.FitContext(FitInput{Weights: 4 << 30, VRAM: 8 << 30})
	with := m.FitContext(FitInput{Weights: 4 << 30, VRAM: 8 << 30, AdapterWeights: 1 << 30})
	if with.Adapters != 1<<30 || with.Ctx >= without.Ctx {
		t.Errorf("with adapters: %d tokens and %d adapter bytes; without: %d tokens", with.Ctx, with.Adapters, without.Ctx)
	}
}

func TestLoRASettings(t *testing.T) {
	ok := Settings{LoRA: []LoRA{{Adapter: "agent"}, {Adapter: "terse", Scale: 0.5}}}
	if err := ok.Validate(1); err != nil {
		t.Fatalf("valid adapters: %v", err)
	}
	if s := ok.LoRA[0].EffectiveScale(); s != 1 {
		t.Errorf("scale 0 runs at %v, want 1", s)
	}
	many := make([]LoRA, MaxLoRA+1)
	for i := range many {
		many[i] = LoRA{Adapter: "a" + string(rune('a'+i))}
	}
	for name, s := range map[string]Settings{
		"too many":    {LoRA: many},
		"twice":       {LoRA: []LoRA{{Adapter: "agent"}, {Adapter: "agent"}}},
		"not an ID":   {LoRA: []LoRA{{Adapter: "../agent"}}},
		"empty":       {LoRA: []LoRA{{}}},
		"negative":    {LoRA: []LoRA{{Adapter: "agent", Scale: -1}}},
		"too strong":  {LoRA: []LoRA{{Adapter: "agent", Scale: MaxLoRAScale + 1}}},
		"embedding":   {Embedding: true, LoRA: []LoRA{{Adapter: "agent"}}},
		"raw --lora":  {Args: []string{"--lora=/models/x.gguf"}},
		"raw no-init": {Args: []string{"--lora-init-without-apply"}},
	} {
		if err := s.Validate(1); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got := AdapterName("qwen", "agent"); got != "qwen+agent" {
		t.Errorf("AdapterName = %q", got)
	}
	if strings.Contains(ID("Qwen+LoRA/model+x.gguf"), AdapterSep) {
		t.Error("a model ID holds the adapter separator")
	}
}
