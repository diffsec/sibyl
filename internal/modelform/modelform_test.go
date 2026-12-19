package modelform

import (
	"reflect"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestSettingsFormRoundTrip(t *testing.T) {
	temp, topP, topK, draftMax := 0.6, 0.95, 20, 3
	in := models.Settings{
		Layout:      "gpu:1",
		CtxSize:     262144,
		Sampling:    models.Sampling{Temperature: &temp, TopP: &topP, TopK: &topK},
		Speculative: models.Speculative{Types: []string{"draft-simple"}, DraftModel: "drafter", DraftMax: &draftMax},
		KVCache:     models.KVCache{TypeK: "q8_0", TypeV: "q8_0"},
		StrataKV:    "k8v4",
		MoE:         models.MoE{CPULayers: models.AllLayers, CacheMiB: 8192},
		Args:        []string{"--batch-size=2048"},
		Reasoning:   &models.Reasoning{Var: "reasoning_effort", Value: "high"},
		LoRA:        []models.LoRA{{Adapter: "agent"}, {Adapter: "concise", Scale: 0.5}},
	}
	out, err := FromSettings(in).Settings()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Errorf("round trip changed settings:\n in  %+v\n out %+v", in, out)
	}
}

func TestSettingsFormEmptyAndErrors(t *testing.T) {
	out, err := Form{}.Settings()
	if err != nil {
		t.Fatal(err)
	}
	if out.Sampling.Temperature != nil || out.CtxSize != 0 || out.Speculative.Types != nil {
		t.Errorf("empty form = %+v", out)
	}
	if _, err := (Form{Temperature: "warm"}).Settings(); err == nil {
		t.Error("want an error for a non-numeric temperature")
	}
	if _, err := (Form{TopK: "2.5"}).Settings(); err == nil {
		t.Error("want an error for a fractional top k")
	}
	if out, err := (Form{MoELayers: " 12 "}).Settings(); err != nil || out.MoE.CPULayers != 12 {
		t.Errorf("moe layers 12 = %+v, %v", out.MoE, err)
	}
	if _, err := (Form{MoELayers: "most"}).Settings(); err == nil {
		t.Error("want an error for experts in system RAM that is not all or a number")
	}
	if _, err := (Form{Adapters: []string{"agent"}, AdapterScales: map[string]string{"agent": "strong"}}).Settings(); err == nil {
		t.Error("want an error for an adapter scale that is not a number")
	}
	if out, err := (Form{Adapters: []string{"agent"}, AdapterScales: map[string]string{"agent": " "}}).Settings(); err != nil || out.LoRA[0].Scale != 0 {
		t.Errorf("an empty adapter scale = %+v, %v, want 0, which means 1", out.LoRA, err)
	}
	// A draft model without a speculative type is dropped, and "none" is not a type.
	out, _ = Form{SpecTypes: []string{"none"}, DraftModel: "x"}.Settings()
	if out.Speculative.Types != nil || out.Speculative.DraftModel != "" {
		t.Errorf("speculative = %+v", out.Speculative)
	}
}

func TestDraftModelNeedsItsType(t *testing.T) {
	f := Form{DraftModel: "flint-dflash2-q8_0"}
	if _, err := f.Settings(); err == nil || !strings.Contains(err.Error(), "draft-dflash") {
		t.Errorf("a draft model with no type: %v", err)
	}
	f.SpecTypes = []string{"ngram-mod"}
	if _, err := f.Settings(); err == nil {
		t.Error("a draft model with only an ngram type saved")
	}
	f.SpecTypes = []string{"draft-dflash"}
	s, err := f.Settings()
	if err != nil || s.Speculative.DraftModel != "flint-dflash2-q8_0" {
		t.Errorf("draft-dflash with its drafter: %+v, %v", s.Speculative, err)
	}
}

func TestVisionPreferenceRoundTrip(t *testing.T) {
	off, on := false, true
	for _, preference := range []*bool{nil, &off, &on} {
		in := models.Settings{Vision: preference}
		f := FromSettings(in)
		f.Layout = "gpu:1"
		out, err := f.Settings()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out.Vision, preference) || out.Layout != "gpu:1" {
			t.Errorf("preference %v became %+v", preference, out)
		}
		if out.Vision != nil && out.Vision == preference {
			t.Error("saving the form aliases the original preference")
		}
	}
	if _, err := (Form{Vision: "maybe"}).Settings(); err == nil {
		t.Error("an invalid image-input preference was accepted")
	}
}

func TestStrataSlotSettingsRoundTrip(t *testing.T) {
	for _, parallel := range []int{0, 1, 8, 64} {
		in := models.Settings{CtxSize: 32768, Parallel: parallel}
		f := FromSettings(in)
		f.Layout = "gpu:1"
		out, err := f.Settings()
		if err != nil {
			t.Fatal(err)
		}
		if out.Parallel != parallel || out.CtxSize != in.CtxSize || out.Layout != "gpu:1" {
			t.Errorf("saving Strata settings with %d slots: %+v", parallel, out)
		}
	}
	if _, err := (Form{Parallel: "1.5"}).Settings(); err == nil {
		t.Error("a fractional slot count was accepted")
	}
}
