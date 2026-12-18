package tui

import (
	"fmt"

	"charm.land/huh/v2"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
)

func modelSamplingGroup(m client.Model, f *settingsForm) *huh.Group {
	return huh.NewGroup(samplingFields(func() client.Model { return m }, f, false, &f.Preset)...).
		Title("Sampling defaults").Description("Empty uses the value in grey. Clients can still override these per request.")
}

func samplingFields(model func() client.Model, f *settingsForm, inherit bool, binding any) []huh.Field {
	empty, note := "None", ""
	switch {
	case inherit:
		empty = "Inherit model preset"
		note = "Chat only. Blank fields inherit the individual model setting; 0 is an explicit override. A stack preset beats model fields; explicit stack values beat the preset. Edge0 does not support sampling overrides."
	case model().Engine == models.EngineStrata:
		note = "None uses Strata defaults. A preset supplies initial values; explicit values take priority."
	default:
		note = presetNote(model().Meta)
	}
	opts := []huh.Option[string]{huh.NewOption(empty, "")}
	for _, p := range models.Presets {
		opts = append(opts, huh.NewOption(p, p))
	}
	fields := []huh.Field{huh.NewSelect[string]().Title("Preset").Inline(true).Options(opts...).Value(&f.Preset).
		Description(note).Validate(func(value string) error {
		if value != "" && model().Engine == models.EngineEdge0 {
			return fmt.Errorf("Edge0 does not support sampling presets")
		}
		return nil
	})}
	for _, field := range []struct {
		title, limits, strataLimits, fallback string
		whole                                 bool
		value                                 *string
		pick                                  func(models.Sampling) *float64
	}{
		{"Temperature", "0 to 5", "0 to 5", "0.8", false, &f.Temperature, func(s models.Sampling) *float64 { return s.Temperature }},
		{"Top K", "0 to 1000", "1 to 64", "40", true, &f.TopK, func(s models.Sampling) *float64 { return intAsFloat(s.TopK) }},
		{"Top P", "0 to 1", "greater than 0, up to 1", "0.95", false, &f.TopP, func(s models.Sampling) *float64 { return s.TopP }},
		{"Min P", "0 to 1", "0 to 1", "0.05", false, &f.MinP, func(s models.Sampling) *float64 { return s.MinP }},
		{"Repeat penalty", "0 to 5", "greater than 0, up to 5", "llama.cpp default", false, &f.RepeatPenalty, func(s models.Sampling) *float64 { return s.RepeatPenalty }},
		{"Presence penalty", "-2 to 2", "0 to 2", "llama.cpp default", false, &f.PresencePenalty, func(s models.Sampling) *float64 { return s.PresencePenalty }},
	} {
		input := optionalNumber(field.title, "", field.whole, field.value).
			DescriptionFunc(func() string {
				m := model()
				if m.Engine == models.EngineEdge0 {
					return "Unsupported by Edge0; leave empty."
				}
				limits := field.limits
				if m.Engine == models.EngineStrata {
					limits = field.strataLimits
				}
				if inherit {
					limits += ". Blank inherits; explicit values override the stack preset and model setting."
				}
				return limits
			}, binding).
			PlaceholderFunc(func() string {
				if inherit {
					if f.Preset != "" {
						return "from stack preset"
					}
					return "inherit model setting"
				}
				m := model()
				fallback := field.fallback
				if m.Engine == models.EngineStrata {
					fallback = "Strata default"
				}
				if f.Preset != "" {
					if ps, err := models.PresetSampling(f.Preset, m.Meta); err == nil {
						if value := field.pick(ps); value != nil {
							return presetHint(f.Preset, value)
						}
					}
					return fallback
				}
				if m.Meta != nil && field.pick(m.Meta.Sampling) != nil {
					return samplingHint(field.pick(m.Meta.Sampling), fallback)
				}
				if m.Engine == models.EngineStrata || fallback == "llama.cpp default" {
					return fallback
				}
				return samplingHint(nil, fallback)
			}, &f.Preset)
		fields = append(fields, input)
	}
	return fields
}
