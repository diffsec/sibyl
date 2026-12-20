package models

import (
	"slices"
	"testing"
)

func f(v float64) *float64 { return &v }
func i(v int) *int         { return &v }

func TestTuningValidate(t *testing.T) {
	cases := []struct {
		name    string
		s       Settings
		wantErr bool
	}{
		{"sampling ok", Settings{Sampling: Sampling{Temperature: f(0.7), TopK: i(20), TopP: f(0.95), MinP: f(0)}}, false},
		{"temperature too high", Settings{Sampling: Sampling{Temperature: f(9)}}, true},
		{"top_p above 1", Settings{Sampling: Sampling{TopP: f(1.5)}}, true},
		{"presence penalty negative ok", Settings{Sampling: Sampling{PresencePenalty: f(-1)}}, false},
		{"ngram-mod needs no draft", Settings{Speculative: Speculative{Types: []string{"ngram-mod"}, NgramModMin: i(4)}}, false},
		{"draft-mtp needs no draft", Settings{Speculative: Speculative{Types: []string{"draft-mtp"}}}, false},
		{"draft-dflash needs draft", Settings{Speculative: Speculative{Types: []string{"draft-dflash"}}}, true},
		{"draft model without a draft type", Settings{Speculative: Speculative{Types: []string{"ngram-mod"}, DraftModel: "x"}}, true},
		{"unknown spec type", Settings{Speculative: Speculative{Types: []string{"eagle9"}}}, true},
		{"draft_min above draft_max", Settings{Speculative: Speculative{Types: []string{"ngram-mod"}, DraftMax: i(4), DraftMin: i(8)}}, true},
		{"kv q8_0", Settings{KVCache: KVCache{TypeK: "q8_0", TypeV: "q8_0"}}, false},
		{"kv unknown", Settings{KVCache: KVCache{TypeK: "q3_x"}}, true},
		{"strata int8", Settings{StrataKV: "int8"}, false},
		{"strata fp16", Settings{StrataKV: "fp16"}, false},
		{"strata fp8", Settings{StrataKV: "fp8"}, false},
		{"strata k8v4", Settings{StrataKV: "k8v4"}, false},
		{"strata q4_0", Settings{StrataKV: "q4_0"}, false},
		{"strata unknown", Settings{StrataKV: "f16"}, true},
		{"strata shell input", Settings{StrataKV: "int8 --port 1"}, true},
		{"strata prefill automatic", Settings{StrataPrefill: 0}, false},
		{"strata prefill 2048", Settings{StrataPrefill: 2048}, false},
		{"strata prefill 4096", Settings{StrataPrefill: 4096}, false},
		{"strata prefill negative", Settings{StrataPrefill: -1}, true},
		{"strata prefill too small", Settings{StrataPrefill: 1024}, true},
		{"strata prefill arbitrary", Settings{StrataPrefill: 2049}, true},
		{"strata prefill too large", Settings{StrataPrefill: 8192}, true},
		{"strata dynamic prefill", Settings{StrataDynamicPrefill: true}, false},
		{"strata dynamic explicit base", Settings{StrataDynamicPrefill: true, StrataPrefill: 2048}, true},
		{"strata dynamic explicit large", Settings{StrataDynamicPrefill: true, StrataPrefill: 4096}, true},
		{"raw temp blocked", Settings{Args: []string{"--temp", "0.5"}}, true},
		{"raw spec-type blocked", Settings{Args: []string{"--spec-type=ngram-mod"}}, true},
		{"raw ctx blocked", Settings{Args: []string{"-c", "4096"}}, true},
		{"moe all layers with a cache", Settings{MoE: MoE{CPULayers: AllLayers, CacheMiB: 8192}}, false},
		{"moe first layers", Settings{MoE: MoE{CPULayers: 12}}, false},
		{"moe layers below all", Settings{MoE: MoE{CPULayers: -2}}, true},
		{"moe cache without host experts", Settings{MoE: MoE{CacheMiB: 1024}}, true},
		{"moe cache negative", Settings{MoE: MoE{CPULayers: 4, CacheMiB: -1}}, true},
		{"raw cpu-moe blocked", Settings{Args: []string{"--cpu-moe"}}, true},
		{"raw n-cpu-moe blocked", Settings{Args: []string{"-ncmoe", "4"}}, true},
		{"raw moe-cache-mib blocked", Settings{Args: []string{"--moe-cache-mib=512"}}, true},
	}
	for _, c := range cases {
		if err := c.s.Validate(2); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
	}
}

func TestTuningFlags(t *testing.T) {
	got := Sampling{Temperature: f(0.6), TopK: i(20), MinP: f(0)}.Flags()
	want := []string{"--temp", "0.6", "--top-k", "20", "--min-p", "0"}
	if !slices.Equal(got, want) {
		t.Errorf("sampling flags = %v, want %v", got, want)
	}
	got = Speculative{Types: []string{"draft-dflash", "ngram-mod"}, DraftMax: i(3)}.Flags("/models/d.gguf")
	want = []string{"--spec-type", "draft-dflash,ngram-mod", "--spec-draft-model", "/models/d.gguf", "--spec-draft-n-max", "3"}
	if !slices.Equal(got, want) {
		t.Errorf("speculative flags = %v, want %v", got, want)
	}
	if got := (Speculative{}).Flags(""); got != nil {
		t.Errorf("empty speculative flags = %v", got)
	}
	got = KVCache{TypeK: "q8_0", TypeV: "q8_0"}.Flags()
	want = []string{"--cache-type-k", "q8_0", "--cache-type-v", "q8_0"}
	if !slices.Equal(got, want) {
		t.Errorf("kv flags = %v, want %v", got, want)
	}
	got = MoE{CPULayers: AllLayers, CacheMiB: 4096}.Flags()
	want = []string{"--cpu-moe", "--moe-cache-mib", "4096"}
	if !slices.Equal(got, want) {
		t.Errorf("moe flags = %v, want %v", got, want)
	}
	got = MoE{CPULayers: 20}.Flags()
	want = []string{"--n-cpu-moe", "20"}
	if !slices.Equal(got, want) {
		t.Errorf("moe flags = %v, want %v", got, want)
	}
	if got := (MoE{}).Flags(); got != nil {
		t.Errorf("empty moe flags = %v", got)
	}
}

func TestSpeculativeRollback(t *testing.T) {
	seven := 7
	for _, tc := range []struct {
		s    Speculative
		want int
	}{
		{Speculative{}, 0},
		{Speculative{Types: []string{"ngram-mod"}}, 0},
		{Speculative{Types: []string{"draft-simple"}, DraftMax: &seven}, 0},
		{Speculative{Types: []string{"ngram-mod", "draft-dflash"}}, DefaultDraftMax},
		{Speculative{Types: []string{"draft-mtp"}, DraftMax: &seven}, 7},
	} {
		if got := tc.s.Rollback(); got != tc.want {
			t.Errorf("%+v: rollback %d, want %d", tc.s, got, tc.want)
		}
	}
}

func TestStrataKVFamilies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model Model
		types []string
	}{
		{"qwen4", Model{Engine: EngineStrata, Family: StrataQwen4}, []string{"int8", "fp16", "k8v4", "q4_0"}},
		{"inkling", Model{Engine: EngineStrata, Family: StrataInkling}, []string{"fp16", "fp8"}},
		{"nemochonk", Model{Engine: EngineStrata, Family: StrataNemoChonk}, []string{"int8"}},
		{"unknown family", Model{Engine: EngineStrata, Family: "unknown"}, nil},
		{"llama.cpp", Model{Family: StrataQwen4}, nil},
		{"edge0", Model{Engine: EngineEdge0}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.model.StrataKVTypes(); !slices.Equal(got, tc.types) {
				t.Fatalf("cache formats = %v, want %v", got, tc.types)
			}
			for _, kv := range []string{"", "int8", "bf16", "fp16", "fp8", "k8v4", "q4_0", "f16", "unknown"} {
				wantErr := kv != "" && !slices.Contains(tc.types, kv)
				if err := tc.model.CheckStrataKV(kv); (err != nil) != wantErr {
					t.Errorf("cache %q: err = %v, wantErr %v", kv, err, wantErr)
				}
			}
		})
	}
}

func TestStrataPrefillFamilies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     Model
		supported bool
	}{
		{"nemochonk", Model{Engine: EngineStrata, Family: StrataNemoChonk}, true},
		{"qwen4", Model{Engine: EngineStrata, Family: StrataQwen4}, false},
		{"inkling", Model{Engine: EngineStrata, Family: StrataInkling}, false},
		{"unknown family", Model{Engine: EngineStrata, Family: "unknown"}, false},
		{"llama.cpp", Model{Family: StrataNemoChonk}, false},
		{"edge0", Model{Engine: EngineEdge0, Family: StrataNemoChonk}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, size := range []int{0, 2048, 4096, -1, 1024, 2049, 8192} {
				for _, dynamic := range []bool{false, true} {
					wantErr := (size != 0 || dynamic) && (!tc.supported || (dynamic && size != 0) || (size != 0 && size != 2048 && size != 4096))
					if err := tc.model.CheckStrataPrefill(size, dynamic); (err != nil) != wantErr {
						t.Errorf("prefill %d dynamic %t: err = %v, wantErr %v", size, dynamic, err, wantErr)
					}
				}
			}
		})
	}
}
