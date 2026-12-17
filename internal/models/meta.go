package models

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/diffsec/sibyl/internal/gguf"
)

// Meta is what the model file says about its context and the KV cache. The
// System API reads it from the GGUF header of the first shard.
type Meta struct {
	Architecture string `json:"architecture"`
	// Name is general.name, such as "Qwen3 32B", for the model family.
	Name string `json:"name,omitempty"`
	// BaseRepos are the Hugging Face repositories in general.base_model.*,
	// such as "Qwen/Qwen3.8-27B". The drafter finder starts from them when a
	// model has no download record.
	BaseRepos []string `json:"base_repos,omitempty"`
	// ContextLength is the native context, in tokens. llama-server uses it
	// when no context size is set.
	ContextLength int `json:"context_length,omitempty"`
	// KElems and VElems are the K and V cache elements per token, summed
	// over the layers that keep a full-length cache.
	KElems int64 `json:"kv_k_elements"`
	VElems int64 `json:"kv_v_elements"`
	// MaxLayerKV is the largest K plus V element count of one layer. A
	// quantized cache needs an f32 buffer of that size per token.
	MaxLayerKV int64 `json:"kv_max_layer_elements"`
	// IndexerElems are the per-token elements of a sparse attention
	// indexer, which llama.cpp keeps in f16.
	IndexerElems int64 `json:"indexer_elements,omitempty"`
	// MaskHeads is the number of attention heads of a model with a
	// relative-position bias, or 0. llama.cpp gives each head of such a
	// model its own attention mask, which grows with the context.
	MaskHeads int `json:"mask_heads,omitempty"`
	// AttentionLayers is the number of caches counted above. A looped
	// layer counts once for each pass.
	AttentionLayers int `json:"attention_layers"`
	// Looped tells that the model runs some blocks more than once for each
	// token, and LoopStart is the index of the first of those blocks.
	Looped    bool `json:"looped,omitempty"`
	LoopStart int  `json:"loop_start,omitempty"`
	// RecurrentLayers is the number of recurrent (SSM) layers, and
	// RecurrentElems the f32 elements of state that each one keeps for one
	// sequence: the convolution state and the SSM state. The state does not
	// grow with the context.
	RecurrentLayers int   `json:"recurrent_layers,omitempty"`
	RecurrentElems  int64 `json:"recurrent_elements,omitempty"`
	// Sampling holds the defaults that the file recommends. llama-server
	// applies them when a setting is not given.
	Sampling Sampling `json:"sampling,omitzero"`
	// GPUWeights is the size of the tensors that llama.cpp puts on the
	// GPUs, over all shards. It leaves out the input layer, which llama.cpp
	// keeps in system RAM. Zero means the tensors could not be read.
	GPUWeights int64 `json:"gpu_weight_bytes,omitempty"`
	// ExpertCount is the number of experts in each MoE layer, or 0 for a
	// dense model.
	ExpertCount int `json:"expert_count,omitempty"`
	// ExpertBytes is the size of the routed expert tensors of each block,
	// by block index. GPUWeights includes them.
	ExpertBytes []int64 `json:"expert_layer_bytes,omitempty"`
	// Reasoning is how the chat template sets the reasoning, if it can.
	Reasoning *ReasoningControl `json:"reasoning,omitempty"`
	// Type is general.type. An adapter file says "adapter". A model file
	// says "model", or leaves the key out.
	Type string `json:"type,omitempty"`
	// Adapter describes an adapter file, and is nil for a model.
	Adapter *AdapterMeta `json:"adapter,omitempty"`
	// tensors are the dimensions of each tensor over all shards, by name.
	// CheckLoRA compares an adapter with its model through them.
	tensors map[string][]int64
}

// AdapterMeta is what an adapter file says about itself.
type AdapterMeta struct {
	// Type is adapter.type. llama.cpp loads "lora" only.
	Type string `json:"type"`
	// Alpha is adapter.lora.alpha, which llama.cpp divides by the rank to
	// scale the update.
	Alpha float64 `json:"alpha,omitempty"`
	// ALoRA is true for an activated LoRA, which turns on only after its
	// invocation tokens appear in the prompt.
	ALoRA bool `json:"alora,omitempty"`
}

// IsAdapter reports an adapter file, which loads on top of a model and
// cannot run alone.
func (m Meta) IsAdapter() bool { return m.Type == "adapter" }

// HostLayers returns the number of layers whose experts can go to system
// RAM. For a looped model that is the layers before the loop: on the test
// host (llama.cpp b12600, ROCm), Inkling 2 Mini, which loops from layer 6,
// answered correctly with the experts of 4, 5 and 6 layers in system RAM,
// and with a line of question marks at 7 and 8, with and without the cache.
func (m Meta) HostLayers() int {
	if m.Looped {
		return min(m.LoopStart, len(m.ExpertBytes))
	}
	return len(m.ExpertBytes)
}

// CheckMoE checks the MoE settings against the model file. llama.cpp
// refuses a MoE cache on a dense model, and it gives wrong output with the
// experts of a looped layer in system RAM.
func (m Meta) CheckMoE(moe MoE) error {
	if !moe.Enabled() {
		return nil
	}
	if m.ExpertCount == 0 {
		return errors.New("moe: the model file has no experts")
	}
	if !m.Looped {
		return nil
	}
	limit := m.HostLayers()
	if limit == 0 {
		return errors.New("moe.cpu_layers: the model loops from its first layer, and llama.cpp gives wrong output with the experts of a looped layer in system RAM")
	}
	if moe.CPULayers == AllLayers || moe.CPULayers > limit {
		return fmt.Errorf("moe.cpu_layers: use 1 to %d, because the model loops from layer %d, and llama.cpp gives wrong output with the experts of a looped layer in system RAM", limit, limit)
	}
	return nil
}

// Weights returns the bytes of weights on the GPUs: GPUWeights, or the
// file size when the tensors are not known.
func (m Meta) Weights(fileSize int64) int64 {
	if m.GPUWeights > 0 {
		return m.GPUWeights
	}
	return fileSize
}

// HostExperts returns the bytes of experts that the MoE settings keep in
// system RAM: those of the first CPULayers blocks, or of all of them.
func (m Meta) HostExperts(moe MoE) int64 {
	n := len(m.ExpertBytes)
	if moe.CPULayers != AllLayers {
		n = min(n, max(moe.CPULayers, 0))
	}
	var sum int64
	for _, b := range m.ExpertBytes[:n] {
		sum += b
	}
	return sum
}

// VRAMWeights returns the GPU memory for the weights and the MoE cache:
// the weights less the experts in system RAM, plus the cache. llama.cpp
// gives the cache no more slots than the experts in system RAM need.
func (m Meta) VRAMWeights(fileSize int64, moe MoE) int64 {
	host := m.HostExperts(moe)
	return m.Weights(fileSize) - host + min(int64(moe.CacheMiB)<<20, host)
}

// hostTensors are the input layer tensors. llama.cpp keeps them in system
// RAM because it only looks up rows of them. A per-layer embedding table
// can be close to half of a model.
var hostTensors = map[string]bool{
	"token_embd.weight":           true,
	"per_layer_token_embd.weight": true,
	"position_embd.weight":        true,
	"token_types.weight":          true,
}

// expertTensor matches the routed expert tensors of a block. It is
// LLM_FFN_EXPS_REGEX in llama.cpp b12600 (common/common.h), which
// --n-cpu-moe and --cpu-moe use. Shared experts (ffn_*_shexp) stay on
// the GPUs.
var expertTensor = regexp.MustCompile(`^blk\.([0-9]+)\.ffn_(up|down|gate|gate_up)_(ch|)exps`)

// readTensors lists the tensors of every shard of the model whose first
// shard is path.
func readTensors(path string) ([]gguf.Tensor, error) {
	var all []gguf.Tensor
	for _, p := range shardPaths(path) {
		ts, err := gguf.ReadTensors(p)
		if err != nil {
			return nil, err
		}
		all = append(all, ts...)
	}
	return all, nil
}

// tensorDims maps each tensor name to its dimensions.
func tensorDims(ts []gguf.Tensor) map[string][]int64 {
	out := make(map[string][]int64, len(ts))
	for _, t := range ts {
		out[t.Name] = t.Dims
	}
	return out
}

// SplitTensors sorts the tensors of all shards of a model by where
// llama.cpp puts them. gpu is the bytes on the GPUs, host the bytes of the
// input layer in system RAM, and experts the expert bytes of each block. A
// model with no output.weight uses its token embedding as the output
// layer, and llama.cpp puts a copy of it on the GPUs.
func SplitTensors(ts []gguf.Tensor) (gpu, host int64, experts []int64) {
	var embd int64
	output := false
	for _, t := range ts {
		switch t.Name {
		case "token_embd.weight":
			embd = t.Size
		case "output.weight":
			output = true
		}
		if hostTensors[t.Name] {
			host += t.Size
		} else {
			gpu += t.Size
		}
		if m := expertTensor.FindStringSubmatch(t.Name); m != nil {
			// block_count bounds the index in a valid file; the
			// limit keeps a corrupt name from allocating.
			if b, err := strconv.Atoi(m[1]); err == nil && b < maxMoELayers {
				for len(experts) <= b {
					experts = append(experts, 0)
				}
				experts[b] += t.Size
			}
		}
	}
	if !output {
		gpu += embd
	}
	return gpu, host, experts
}

// shardPaths returns every shard of a split model from its first shard,
// or path alone.
func shardPaths(path string) []string {
	dir, name := filepath.Split(path)
	m := splitShard.FindStringSubmatch(name)
	if m == nil {
		return []string{path}
	}
	n, _ := strconv.Atoi(m[3])
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, filepath.Join(dir, fmt.Sprintf("%s-%05d-of-%s.gguf", m[1], i, m[3])))
	}
	return out
}

// computePerToken is llama.cpp's compute buffer growth per context token
// with flash attention and the default batch sizes. It was measured on the
// test host (llama.cpp b11889, ROCm, two RX 7900 XTX) on four models, and
// matched within 0.4% on three of them.
const computePerToken = 8192

// DefaultUBatch is llama-server's --ubatch-size when it is not set.
const DefaultUBatch = 512

// maskBytes is the compute buffer growth of a model with per-head attention
// masks (Meta.MaskHeads), for each context token and each token of the
// micro-batch: 8 bytes for each head, and 6 more. It was measured on the
// test host (llama.cpp b12600, ROCm, one RX 7900 XTX) on Inkling 2 Mini,
// which has 24 heads: the VRAM change between two context sizes gave 197.6,
// 197.7 and 197.7 bytes at micro-batches of 256, 512 and 1024.
func maskBytes(heads int) float64 { return float64(8*heads + 6) }

// computeBytes is the compute buffer growth per context token.
func (m Meta) computeBytes(ubatch int) float64 {
	if m.MaskHeads == 0 {
		return computePerToken
	}
	if ubatch <= 0 {
		ubatch = DefaultUBatch
	}
	return maskBytes(m.MaskHeads) * float64(ubatch)
}

// cacheBytes are the bytes per element of each KV cache type: ggml stores
// the quantized types in blocks of 32 elements.
var cacheBytes = map[string]float64{
	"f32": 4, "f16": 2, "bf16": 2,
	"q8_0": 34.0 / 32, "q4_0": 18.0 / 32, "q4_1": 20.0 / 32,
	"iq4_nl": 18.0 / 32, "q5_0": 22.0 / 32, "q5_1": 24.0 / 32,
}

func quantized(t string) bool { return t != "" && t != "f32" && t != "f16" && t != "bf16" }

// BytesPerToken estimates the GPU memory that one token of context costs:
// the KV cache plus the compute buffers that grow with the context. An
// empty cache type is f16, llama-server's default. ubatch is the
// micro-batch size, and 0 is llama-server's default. Only a model with
// per-head attention masks costs more with a larger micro-batch.
func (m Meta) BytesPerToken(typeK, typeV string, ubatch int) int64 {
	bk, ok := cacheBytes[typeK]
	if !ok {
		bk = 2
	}
	bv, ok := cacheBytes[typeV]
	if !ok {
		bv = 2
	}
	per := float64(m.KElems)*bk + float64(m.VElems)*bv + float64(m.IndexerElems)*2 + m.computeBytes(ubatch)
	// The measurements on Inkling 2 Mini show no f32 buffer next to the
	// masks: q8_0 saved 15,362 bytes per token, which is the cache alone.
	if m.MaskHeads == 0 && (quantized(typeK) || quantized(typeV)) {
		per += 4 * float64(m.MaxLayerKV)
	}
	return int64(per)
}

// draftArchs are the llama.cpp b13082 architectures (src/llama-arch.cpp)
// that only draft tokens for a target model.
var draftArchs = map[string]bool{"dflash": true, "eagle3": true}

// DraftOnly reports a model that only drafts tokens for another model and
// cannot answer requests by itself.
func (m Meta) DraftOnly() bool { return draftArchs[m.Architecture] }

// DefaultSlots is the number of sequences that llama-server b11889 runs
// when --parallel is not set (tools/server/server.cpp).
const DefaultSlots = 4

// RecurrentBytes is the memory of the recurrent state for slots sequences.
// Speculative decoding keeps rollback more copies of each sequence's state,
// so a rejected draft can be undone (n_rs_seq in llama.cpp).
func (m Meta) RecurrentBytes(slots, rollback int) int64 {
	if slots <= 0 {
		slots = DefaultSlots
	}
	return int64(slots) * int64(1+rollback) * int64(m.RecurrentLayers) * m.RecurrentElems * 4
}

// ContextBytes estimates the GPU memory for ctx tokens of context. A ctx of
// 0 means the native context.
func (m Meta) ContextBytes(ctx int, typeK, typeV string, ubatch int) int64 {
	if ctx <= 0 {
		ctx = m.ContextLength
	}
	return int64(ctx) * m.BytesPerToken(typeK, typeV, ubatch)
}

// maxLoopPasses bounds loop.count, so that a corrupt header cannot
// overflow the estimate.
const maxLoopPasses = 64

// archKeys are the architecture keys that ReadMeta uses, without the
// "<architecture>." prefix.
var archKeys = []string{
	"context_length", "block_count", "nextn_predict_layers", "embedding_length",
	"attention.head_count", "attention.head_count_kv", "attention.key_length", "attention.value_length",
	"attention.recurrent_layers", "full_attention_interval", "attention.sliding_window", "attention.sliding_window_pattern",
	"attention.indexer.head_count", "attention.indexer.key_length", "attention.relative_extent",
	"expert_count", "loop.start", "loop.end", "loop.count",
	"ssm.conv_kernel", "ssm.inner_size", "ssm.state_size", "ssm.group_count",
}

// ReadMeta reads the GGUF header of a model file.
func ReadMeta(path string) (Meta, error) {
	vals, err := gguf.ReadFile(path, func(k string) bool {
		if k == "general.architecture" || k == "general.name" || k == "general.type" || k == "tokenizer.chat_template" ||
			strings.HasPrefix(k, "general.sampling.") || strings.HasPrefix(k, "adapter.") || baseRepoKey.MatchString(k) {
			return true
		}
		// Architecture names have no dot, so the rest of the key follows
		// the first one.
		_, rest, ok := strings.Cut(k, ".")
		return ok && slices.Contains(archKeys, rest)
	})
	if err != nil {
		return Meta{}, err
	}
	m := metaFrom(vals["general.architecture"].Str, vals)
	m.Name = vals["general.name"].Str
	m.BaseRepos = baseRepos(vals)
	m.Reasoning = DetectReasoning(vals["tokenizer.chat_template"].Str)
	m.Type = vals["general.type"].Str
	if m.IsAdapter() {
		m.Adapter = &AdapterMeta{
			Type:  vals["adapter.type"].Str,
			Alpha: vals["adapter.lora.alpha"].Num,
			ALoRA: len(vals["adapter.alora.invocation_tokens"].Array) > 0,
		}
	}
	// Without the tensors, the fit counts the whole file as GPU weights.
	// A model with no output.weight uses its token embedding as the
	// output layer, and llama.cpp puts a copy of it on the GPUs.
	if ts, err := readTensors(path); err == nil {
		m.GPUWeights, _, m.ExpertBytes = SplitTensors(ts)
		m.tensors = tensorDims(ts)
	}
	return m, nil
}

var baseRepoKey = regexp.MustCompile(`^general\.base_model\.[0-9]+\.repo_url$`)

// baseRepos returns the Hugging Face repositories of the base_model URLs,
// in key order.
func baseRepos(vals map[string]gguf.Value) []string {
	var keys []string
	for k := range vals {
		if baseRepoKey.MatchString(k) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		u := vals[k].Str
		for _, p := range []string{"https://huggingface.co/", "http://huggingface.co/"} {
			if r, ok := strings.CutPrefix(u, p); ok && strings.Count(r, "/") == 1 {
				out = append(out, r)
			}
		}
	}
	return out
}

func metaFrom(arch string, vals map[string]gguf.Value) Meta {
	get := func(k string) gguf.Value { return vals[arch+"."+k] }
	m := Meta{Architecture: arch, ContextLength: get("context_length").Int(), ExpertCount: get("expert_count").Int()}

	layers := get("block_count").Int()
	// The last nextn_predict_layers blocks are multi-token prediction
	// layers, which llama-server loads only for draft-mtp.
	layers -= get("nextn_predict_layers").Int()
	if layers <= 0 {
		return m
	}
	// Some headers give the head count once, and some give it for each
	// layer, as ggml-org/Inkling-2-Mini-GGUF does.
	heads := largest(get("attention.head_count"))
	embd := get("embedding_length").Num
	kLen, vLen := get("attention.key_length").Num, get("attention.value_length").Num
	if kLen == 0 && heads > 0 {
		kLen = embd / heads
	}
	if vLen == 0 {
		vLen = kLen
	}
	headsKV := perLayer(get("attention.head_count_kv"), layers)
	if headsKV == nil {
		headsKV = perLayer(get("attention.head_count"), layers)
	}
	recurrent := perLayer(get("attention.recurrent_layers"), layers)
	// Without the list, a hybrid model gives the interval of its full
	// attention layers: with 4, layers 3, 7, 11 and so on keep a cache, as
	// llama.cpp reads it.
	if n := get("full_attention_interval").Int(); recurrent == nil && n > 1 {
		recurrent = make([]float64, layers)
		for i := range recurrent {
			if (i+1)%n != 0 {
				recurrent[i] = 1
			}
		}
	}
	// A sliding-window layer keeps only the window, so its cache does not
	// grow with the context.
	swa := perLayer(get("attention.sliding_window_pattern"), layers)
	if get("attention.sliding_window").Num == 0 {
		swa = nil
	}
	idx := get("attention.indexer.head_count").Num * get("attention.indexer.key_length").Num
	if get("attention.relative_extent").Num > 0 {
		m.MaskHeads = int(heads)
	}

	// A recurrent layer keeps a convolution state of (conv_kernel - 1) x
	// (inner_size + 2 x group_count x state_size) and an SSM state of
	// state_size x inner_size, as llama.cpp b11889 sizes them for Mamba 2
	// and the gated delta net of qwen35. On Qwen3.8-27B (48 recurrent
	// layers) these give the "R (f32): 180.00 MiB, S (f32): 4608.00 MiB"
	// that llama-server logged for 4 sequences and 7 rollback copies.
	inner, state := get("ssm.inner_size").Num, get("ssm.state_size").Num
	if inner > 0 && state > 0 {
		conv := max(get("ssm.conv_kernel").Num-1, 0) * (inner + 2*get("ssm.group_count").Num*state)
		m.RecurrentElems = int64(conv + state*inner)
	}

	// A looped model runs the blocks from loop.start to loop.end - 1
	// loop.count times for each token, with the same weights. Each pass
	// keeps its own cache, so a looped block costs loop.count caches
	// (the cache slots of inkling2_loop in llama.cpp b12600,
	// src/models/inkling2-loop.cpp).
	loopStart, loopEnd := get("loop.start").Int(), get("loop.end").Int()
	passes := min(get("loop.count").Int(), maxLoopPasses)
	if passes > 1 && loopEnd > loopStart {
		m.Looped, m.LoopStart = true, max(loopStart, 0)
	}

	for i := 0; i < layers; i++ {
		if recurrent != nil && recurrent[i] != 0 {
			m.RecurrentLayers++
			continue
		}
		if swa != nil && swa[i] != 0 {
			continue
		}
		caches := int64(1)
		if passes > 1 && i >= loopStart && i < loopEnd {
			caches = int64(passes)
		}
		h := 0.0
		if headsKV != nil {
			h = headsKV[i]
		}
		if h == 0 {
			continue
		}
		k, v := int64(h*kLen), int64(h*vLen)
		m.KElems += caches * k
		m.VElems += caches * v
		m.MaxLayerKV = max(m.MaxLayerKV, k+v)
		m.IndexerElems += caches * int64(idx)
		m.AttentionLayers += int(caches)
	}

	s := func(k string) *float64 {
		if v, ok := vals["general.sampling."+k]; ok && !v.IsArr {
			n := v.Num
			return &n
		}
		return nil
	}
	m.Sampling.Temperature, m.Sampling.TopP, m.Sampling.MinP = s("temp"), s("top_p"), s("min_p")
	if v := s("top_k"); v != nil {
		n := int(*v)
		m.Sampling.TopK = &n
	}
	return m
}

// largest returns a scalar, or the largest value of a per-layer array.
func largest(v gguf.Value) float64 {
	if v.IsArr && len(v.Array) > 0 {
		return slices.Max(v.Array)
	}
	return v.Num
}

// perLayer turns a scalar or a per-layer array into one value per layer.
// It returns nil when the key is missing.
func perLayer(v gguf.Value, layers int) []float64 {
	if v.IsArr {
		if len(v.Array) == 0 {
			return nil
		}
		out := slices.Clone(v.Array)
		for len(out) < layers {
			out = append(out, out[len(out)-1])
		}
		return out[:layers]
	}
	if v.Num == 0 {
		return nil
	}
	out := make([]float64, layers)
	for i := range out {
		out[i] = v.Num
	}
	return out
}
