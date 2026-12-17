package models

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
)

// MaxLoRA is the most adapters that one model loads.
const MaxLoRA = 8

// MaxLoRAScale bounds the scale of an adapter. llama.cpp takes any
// number, but an update four times as strong as it was trained is
// already far outside what the adapter learned.
const MaxLoRAScale = 4

// AdapterSep joins a model and one of its adapters in a model name, as
// in qwen3-32b+agent. ID never puts it in a model ID.
const AdapterSep = "+"

// LoRA is one LoRA adapter that a model loads. llama-server loads it at
// scale 0, so a request for the model alone gets the model alone. A
// request for <model>+<adapter> turns the adapter on for that request.
type LoRA struct {
	// Adapter is the ID of an installed adapter file.
	Adapter string `yaml:"adapter" json:"adapter"`
	// Scale multiplies the adapter's update. 0 means 1, the scale that
	// the adapter was trained at.
	Scale float64 `yaml:"scale,omitempty" json:"scale,omitempty"`
}

// EffectiveScale is the scale that a request for the adapter gets.
func (l LoRA) EffectiveScale() float64 {
	if l.Scale == 0 {
		return 1
	}
	return l.Scale
}

// AdapterName is the model name that a client sends for model with
// adapter.
func AdapterName(model, adapter string) string { return model + AdapterSep + adapter }

// modelID matches the IDs that ID makes.
var modelID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// validateLoRA checks the adapter list of a model's settings.
func validateLoRA(list []LoRA) error {
	if len(list) > MaxLoRA {
		return fmt.Errorf("lora: %d adapters, and a model loads at most %d", len(list), MaxLoRA)
	}
	seen := map[string]bool{}
	for _, l := range list {
		if !modelID.MatchString(l.Adapter) {
			return fmt.Errorf("lora: %q is not the ID of an installed adapter", l.Adapter)
		}
		if seen[l.Adapter] {
			return fmt.Errorf("lora: %s is listed twice", l.Adapter)
		}
		seen[l.Adapter] = true
		if math.IsNaN(l.Scale) || l.Scale < 0 || l.Scale > MaxLoRAScale {
			return fmt.Errorf("lora: the scale of %s must be 0 to %d, where 0 means 1", l.Adapter, MaxLoRAScale)
		}
	}
	return nil
}

// CheckLoRA checks that adapter a can load on top of model m. These are
// the checks that llama.cpp b13082 makes when it loads an adapter
// (src/llama-adapter.cpp). llama-server refuses to load the model at all
// when one of its adapters fails them, so Sibyl refuses the setting
// first. A model or an adapter whose tensors could not be read passes
// the tensor checks, and llama.cpp makes them at load time.
func (m Meta) CheckLoRA(a Meta) error {
	if !a.IsAdapter() || a.Adapter == nil {
		return errors.New("the file is not an adapter")
	}
	if a.Adapter.Type != "lora" {
		return fmt.Errorf("llama.cpp loads LoRA adapters only, and this is a %q adapter", a.Adapter.Type)
	}
	if a.Architecture != m.Architecture {
		return fmt.Errorf("the adapter is for %s models, and this model is %s", a.Architecture, m.Architecture)
	}
	if len(m.tensors) == 0 || len(a.tensors) == 0 {
		return nil
	}
	type pair struct{ a, b []int64 }
	pairs := map[string]*pair{}
	get := func(name string) *pair {
		if pairs[name] == nil {
			pairs[name] = &pair{}
		}
		return pairs[name]
	}
	for name, dims := range a.tensors {
		switch {
		case strings.HasSuffix(name, ".lora_a"):
			get(strings.TrimSuffix(name, ".lora_a")).a = dims
		case strings.HasSuffix(name, ".lora_b"):
			get(strings.TrimSuffix(name, ".lora_b")).b = dims
		case strings.HasSuffix(name, "_norm.weight"):
			// llama.cpp skips the norm vectors of an adapter.
		default:
			return fmt.Errorf("the adapter has the tensor %s, which is not a LoRA tensor", name)
		}
	}
	names := make([]string, 0, len(pairs))
	for n := range pairs {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, name := range names {
		p := pairs[name]
		if p.a == nil || p.b == nil {
			return fmt.Errorf("the adapter has only one half of the pair for %s", name)
		}
		base, ok := m.tensors[name]
		if !ok {
			return fmt.Errorf("the adapter changes %s, which this model does not have, so it was made for another model", name)
		}
		if len(base) < 2 || len(p.a) < 2 || len(p.b) < 2 {
			return fmt.Errorf("the tensor %s does not have two dimensions", name)
		}
		// llama.cpp stores the A and B of the token embedding the other
		// way around (llm_build_inp_embd).
		if strings.HasSuffix(name, "token_embd.weight") {
			if base[0] != p.b[1] || base[1] != p.a[1] {
				return fmt.Errorf("the adapter's %s has another shape than this model's, so it was made for another model", name)
			}
			continue
		}
		if base[0] != p.a[0] || base[1] != p.b[1] {
			return fmt.Errorf("the adapter's %s has another shape than this model's, so it was made for another model", name)
		}
		if p.a[1] != p.b[0] {
			return fmt.Errorf("the adapter's %s.lora_a is not transposed, and llama.cpp no longer loads such adapters", name)
		}
	}
	return nil
}
