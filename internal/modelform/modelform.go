// Package modelform turns model settings into the strings and lists that a
// form edits, and back. The TUI and the web console share it, so both
// check a value the same way.
package modelform

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/diffsec/sibyl/internal/models"
)

// Form holds model settings as the strings and lists that form fields
// edit. An empty string means "not set".
type Form struct {
	Layout          string
	CtxSize         string
	Parallel        string
	TensorSplit     string // comma separated
	Batch           string
	UBatch          string
	SplitMode       string // empty (layer), layer or row
	Backend         string // empty (the hardware choice), or a backend
	Embedding       bool
	Hidden          bool
	Vision          string // empty = automatic, "true" = on, "false" = off
	Temperature     string
	TopK            string
	TopP            string
	MinP            string
	RepeatPenalty   string
	PresencePenalty string
	SpecTypes       []string
	DraftModel      string
	DraftMax        string
	DraftMin        string
	NgramModMin     string
	NgramModMax     string
	KVTypeK         string
	KVTypeV         string
	StrataKV        string // empty = the Strata family default
	StrataPrefill   string // empty = the NemoChonk native default; "dynamic" = adaptive scratch
	MoELayers       string // empty, "all", or a number of layers
	MoECacheMiB     string
	Fit             string // quality (or empty) or context
	Preset          string // empty, or one of models.Presets
	// Reasoning is the template variable and its value as var=value, such
	// as reasoning_effort=low or enable_thinking=off. A value alone uses
	// ReasoningVar. Empty leaves the template's default.
	Reasoning    string
	ReasoningVar string
	// Adapters are the IDs of the LoRA adapters that the model loads, in
	// order. AdapterScales holds the scale of each, empty for 1.
	Adapters      []string
	AdapterScales map[string]string
	Args          string // space separated
}

func FmtFloat(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

func FmtInt(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

func FromSettings(s models.Settings) Form {
	f := Form{
		Layout:          s.Layout,
		Embedding:       s.Embedding,
		Hidden:          s.Hidden,
		Temperature:     FmtFloat(s.Sampling.Temperature),
		TopK:            FmtInt(s.Sampling.TopK),
		TopP:            FmtFloat(s.Sampling.TopP),
		MinP:            FmtFloat(s.Sampling.MinP),
		RepeatPenalty:   FmtFloat(s.Sampling.RepeatPenalty),
		PresencePenalty: FmtFloat(s.Sampling.PresencePenalty),
		SpecTypes:       append([]string(nil), s.Speculative.Types...),
		DraftModel:      s.Speculative.DraftModel,
		DraftMax:        FmtInt(s.Speculative.DraftMax),
		DraftMin:        FmtInt(s.Speculative.DraftMin),
		NgramModMin:     FmtInt(s.Speculative.NgramModMin),
		NgramModMax:     FmtInt(s.Speculative.NgramModMax),
		KVTypeK:         s.KVCache.TypeK,
		KVTypeV:         s.KVCache.TypeV,
		StrataKV:        s.StrataKV,
		MoELayers:       FmtMoELayers(s.MoE.CPULayers),
		Fit:             string(s.Fit),
		Preset:          s.Preset,
		SplitMode:       s.SplitMode,
		Backend:         s.Backend,

		Args: strings.Join(s.Args, " "),
	}
	if s.Vision != nil {
		f.Vision = strconv.FormatBool(*s.Vision)
	}
	if s.CtxSize > 0 {
		f.CtxSize = strconv.Itoa(s.CtxSize)
	}
	if s.StrataDynamicPrefill {
		f.StrataPrefill = "dynamic"
	} else if s.StrataPrefill != 0 {
		f.StrataPrefill = strconv.Itoa(s.StrataPrefill)
	}
	if s.Reasoning != nil {
		f.Reasoning = s.Reasoning.Var + "=" + s.Reasoning.Value
	}
	for _, l := range s.LoRA {
		f.Adapters = append(f.Adapters, l.Adapter)
		if l.Scale != 0 {
			if f.AdapterScales == nil {
				f.AdapterScales = map[string]string{}
			}
			f.AdapterScales[l.Adapter] = strconv.FormatFloat(l.Scale, 'f', -1, 64)
		}
	}
	if s.Parallel > 0 {
		f.Parallel = strconv.Itoa(s.Parallel)
	}
	if s.MoE.CacheMiB > 0 {
		f.MoECacheMiB = strconv.Itoa(s.MoE.CacheMiB)
	}
	if s.Batch > 0 {
		f.Batch = strconv.Itoa(s.Batch)
	}
	if s.UBatch > 0 {
		f.UBatch = strconv.Itoa(s.UBatch)
	}
	split := make([]string, len(s.TensorSplit))
	for i, v := range s.TensorSplit {
		split[i] = strconv.FormatFloat(v, 'f', -1, 64)
	}
	f.TensorSplit = strings.Join(split, ",")
	return f
}

func FmtMoELayers(n int) string {
	switch {
	case n == models.AllLayers:
		return "all"
	case n > 0:
		return strconv.Itoa(n)
	}
	return ""
}

// ParseMoELayers reads the experts field: empty, "all", or a number of
// layers.
func ParseMoELayers(v string) (int, error) {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "all") {
		return models.AllLayers, nil
	}
	n, err := ParseInt("experts in system RAM", v)
	if err != nil {
		return 0, fmt.Errorf("experts in system RAM: %q is not \"all\" or a whole number", v)
	}
	if n == nil {
		return 0, nil
	}
	return *n, nil
}

func ParseFloat(name, v string) (*float64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil, fmt.Errorf("%s: %q is not a number", name, v)
	}
	return &f, nil
}

func ParseInt(name, v string) (*int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %q is not a whole number", name, v)
	}
	return &n, nil
}

// Settings converts the form back. The API validates the ranges.
func (f Form) Settings() (models.Settings, error) {
	s := models.Settings{
		Layout:    f.Layout,
		Embedding: f.Embedding,
		Hidden:    f.Hidden,
		Args:      strings.Fields(f.Args),
		KVCache:   models.KVCache{TypeK: f.KVTypeK, TypeV: f.KVTypeV},
		Fit:       models.FitMode(f.Fit),
		Preset:    f.Preset,
		SplitMode: f.SplitMode,
		Backend:   f.Backend,
		StrataKV:  f.StrataKV,
	}
	if f.Vision != "" {
		switch f.Vision {
		case "true", "false":
			on := f.Vision == "true"
			s.Vision = &on
		default:
			return s, errors.New("image input: choose automatic, on or off")
		}
	}
	if v := strings.TrimSpace(f.Reasoning); v != "" {
		name, value, ok := strings.Cut(v, "=")
		if !ok {
			name, value = f.ReasoningVar, v
		}
		if name == "" {
			return s, errors.New("reasoning: give the template variable as var=value")
		}
		// The API checks the value against the model's template.
		s.Reasoning = &models.Reasoning{Var: name, Value: value}
	}
	var err error
	if ctx, e := ParseInt("context size", f.CtxSize); e != nil {
		return s, e
	} else if ctx != nil {
		s.CtxSize = *ctx
	}
	if n, e := ParseInt("parallel requests", f.Parallel); e != nil {
		return s, e
	} else if n != nil {
		s.Parallel = *n
	}
	if f.StrataPrefill == "dynamic" {
		s.StrataDynamicPrefill = true
	} else if n, e := ParseInt("prefill chunk", f.StrataPrefill); e != nil {
		return s, e
	} else if n != nil {
		s.StrataPrefill = *n
	}
	if n, e := ParseInt("batch size", f.Batch); e != nil {
		return s, e
	} else if n != nil {
		s.Batch = *n
	}
	if n, e := ParseInt("micro-batch size", f.UBatch); e != nil {
		return s, e
	} else if n != nil {
		s.UBatch = *n
	}
	if s.MoE.CPULayers, err = ParseMoELayers(f.MoELayers); err != nil {
		return s, err
	}
	if n, e := ParseInt("expert GPU cache", f.MoECacheMiB); e != nil {
		return s, e
	} else if n != nil {
		s.MoE.CacheMiB = *n
	}
	for _, part := range strings.FieldsFunc(f.TensorSplit, func(r rune) bool { return r == ',' || r == ' ' }) {
		v, e := ParseFloat("tensor split", part)
		if e != nil {
			return s, e
		}
		s.TensorSplit = append(s.TensorSplit, *v)
	}
	floats := []struct {
		name string
		in   string
		out  **float64
	}{
		{"temperature", f.Temperature, &s.Sampling.Temperature},
		{"top p", f.TopP, &s.Sampling.TopP},
		{"min p", f.MinP, &s.Sampling.MinP},
		{"repeat penalty", f.RepeatPenalty, &s.Sampling.RepeatPenalty},
		{"presence penalty", f.PresencePenalty, &s.Sampling.PresencePenalty},
	}
	for _, x := range floats {
		if *x.out, err = ParseFloat(x.name, x.in); err != nil {
			return s, err
		}
	}
	ints := []struct {
		name string
		in   string
		out  **int
	}{
		{"top k", f.TopK, &s.Sampling.TopK},
		{"draft max", f.DraftMax, &s.Speculative.DraftMax},
		{"draft min", f.DraftMin, &s.Speculative.DraftMin},
		{"ngram-mod min", f.NgramModMin, &s.Speculative.NgramModMin},
		{"ngram-mod max", f.NgramModMax, &s.Speculative.NgramModMax},
	}
	for _, x := range ints {
		if *x.out, err = ParseInt(x.name, x.in); err != nil {
			return s, err
		}
	}
	for _, t := range f.SpecTypes {
		if t != "none" {
			s.Speculative.Types = append(s.Speculative.Types, t)
		}
	}
	for _, id := range f.Adapters {
		l := models.LoRA{Adapter: id}
		scale, err := ParseFloat("scale of "+id, f.AdapterScales[id])
		if err != nil {
			return s, err
		}
		if scale != nil {
			l.Scale = *scale
		}
		s.LoRA = append(s.LoRA, l)
	}
	// A draft model with no type that loads it did nothing, and the form
	// used to drop it without a word.
	if f.DraftModel != "" && !slices.ContainsFunc(s.Speculative.Types, models.NeedsDraftModel) {
		return s, fmt.Errorf("draft model %s: tick the type that loads it under speculative decoding types, "+
			"such as draft-dflash for a DFlash drafter or draft-eagle3 for an EAGLE-3 drafter, or set the draft model to None", f.DraftModel)
	}
	if len(s.Speculative.Types) > 0 {
		s.Speculative.DraftModel = f.DraftModel
	}
	return s, nil
}

// StrataKVDefault labels the omitted native cache setting in both consoles.
func StrataKVDefault(m models.Model) string {
	switch m.Family {
	case models.StrataQwen4:
		return "Default (int8, recommended)"
	case models.StrataNemoChonk:
		return "Default (bf16)"
	default:
		return "Automatic (Strata default)"
	}
}

// StrataKVHelp describes the cache precision choices supported by this pack.
func StrataKVHelp(m models.Model) string {
	const stacks = " Changing the format disables stacks with existing memory measurements until you measure the model again."
	if m.Family == models.StrataInkling {
		return "Empty uses Strata's automatic cache choice. fp16 keeps full cache precision and uses more GPU memory; fp8 reduces cache memory with a precision tradeoff." + stacks
	}
	if m.Family == models.StrataNemoChonk {
		return "Empty uses bf16 for full cache precision. int8 reduces KV cache GPU memory with a precision tradeoff. Context is per request; two slots keep independent caches." + stacks
	}
	return "Empty uses Strata's recommended int8 cache. fp16 keeps full cache precision and uses more GPU memory; k8v4 uses 8-bit keys and 4-bit values, and q4_0 uses 4-bit keys and values. Lower precision saves cache memory but can reduce answer quality." + stacks
}

// StrataPrefillHelp explains NemoChonk's native prompt chunk tradeoff.
const StrataPrefillHelp = "Automatic uses the GPU default. Fixed 4096 leaves less GPU memory for experts. Dynamic uses 2048 and borrows expert memory for 4096 on long text prompts, returning it before replies. Measure again after a change to use this model in stacks."

// NumberCheck is a form validator for optional numbers.
func NumberCheck(whole bool) func(string) error {
	return func(v string) error {
		var err error
		if whole {
			_, err = ParseInt("value", v)
		} else {
			_, err = ParseFloat("value", v)
		}
		return err
	}
}
