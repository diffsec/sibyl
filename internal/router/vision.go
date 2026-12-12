package router

import (
	"bytes"
	"encoding/json"
)

// ModelVision reports the effective image-input capability of local models,
// their presets and profiles. Unknown provider capabilities are not inferred.
func (c *Config) ModelVision() map[string]bool {
	out := make(map[string]bool, len(c.Models))
	for _, m := range c.Models {
		out[m.ID] = m.Vision && !m.Embedding
		for preset := range m.Presets {
			out[m.ID+":"+preset] = out[m.ID]
		}
	}
	for name, p := range c.Profiles.Profiles {
		enabled := out[p.LocalModel]
		if p.PreferLoaded {
			for _, m := range c.Models {
				if !m.Embedding && !out[m.ID] {
					enabled = false
				}
			}
		}
		check := func(s string) {
			route, err := ParseRoute(s, p.LocalModel, c.Providers)
			if err != nil || !route.Local() || !out[route.Model] {
				enabled = false
			}
		}
		for _, r := range p.Rules {
			check(r.Route)
		}
		for _, route := range p.Fallback {
			check(route)
		}
		id := "auto"
		if name != "auto" {
			id += ":" + name
		}
		out[id] = enabled
	}
	return out
}

// modelVisionMetadata keeps upstream metadata, including unrelated capability
// flags. Open WebUI reads the nested info.meta form from OpenAI connections.
func modelVisionMetadata(raw json.RawMessage, enabled bool) json.RawMessage {
	var model map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&model) != nil || model == nil {
		return raw
	}
	object := func(parent map[string]any, key string) map[string]any {
		child, _ := parent[key].(map[string]any)
		if child == nil {
			child = map[string]any{}
			parent[key] = child
		}
		return child
	}
	object(model, "capabilities")["vision"] = enabled
	meta := object(object(model, "info"), "meta")
	object(meta, "capabilities")["vision"] = enabled
	out, _ := json.Marshal(model)
	return out
}
