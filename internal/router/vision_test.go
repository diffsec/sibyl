package router

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestVisionModelMetadata(t *testing.T) {
	h := newHarness(t, "profiles:\n  auto:\n    local_model: small\n  mixed:\n    local_model: small\n    prefer_loaded: true\n  text:\n    local_model: embed\n  remote:\n    local_model: small\n    fallback: [cloud/big]\n")
	write(t, filepath.Join(h.dir, ModelsName), `[{"id":"small","vision":true,"presets":{"coding":{"temperature":0.6}}},{"id":"embed","embedding":true}]`)
	if err := h.router.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{defaultKey, owuiKey, hybridKey} {
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Data []struct {
				ID           string `json:"id"`
				Capabilities struct {
					Vision bool `json:"vision"`
				} `json:"capabilities"`
				Info struct {
					Meta struct {
						Capabilities struct {
							Vision bool `json:"vision"`
						} `json:"capabilities"`
					} `json:"meta"`
				} `json:"info"`
			} `json:"data"`
		}
		err = json.NewDecoder(resp.Body).Decode(&result)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("model list: %d %v", resp.StatusCode, err)
		}
		got := map[string]bool{}
		for _, m := range result.Data {
			got[m.ID] = m.Capabilities.Vision
			if m.Capabilities.Vision != m.Info.Meta.Capabilities.Vision {
				t.Errorf("%s Open WebUI and API capabilities differ", m.ID)
			}
		}
		for id, want := range map[string]bool{"small": true, "small:coding": true, "embed": false, "auto": true, "auto:mixed": true, "auto:text": false, "auto:remote": false} {
			if v, ok := got[id]; !ok || v != want {
				t.Errorf("key %s model %s vision=%v present=%v, want %v", key, id, v, ok, want)
			}
		}
	}
}

func TestVisionProfileAlternatives(t *testing.T) {
	cfg := &Config{Models: []LocalModel{{ID: "vision", Vision: true}, {ID: "text"}, {ID: "embed", Embedding: true, Vision: true}}, Profiles: ProfilesFile{Profiles: map[string]Profile{
		"auto":     {LocalModel: "vision"},
		"loaded":   {LocalModel: "vision", PreferLoaded: true},
		"fallback": {LocalModel: "vision", Fallback: []string{"text"}},
		"rule":     {LocalModel: "vision", Rules: []Rule{{Route: "text"}}},
	}}}
	got := cfg.ModelVision()
	for id, want := range map[string]bool{"vision": true, "embed": false, "auto": true, "auto:loaded": false, "auto:fallback": false, "auto:rule": false} {
		if got[id] != want {
			t.Errorf("%s vision=%v, want %v", id, got[id], want)
		}
	}
	cfg.Models[0].Presets = map[string]models.Sampling{"coding": {}}
	if !cfg.ModelVision()["vision:coding"] {
		t.Error("vision preset lost image capability")
	}
}

func TestVisionMetadataKeepsUpstreamFields(t *testing.T) {
	raw := json.RawMessage(`{"id":"v","created":9007199254740993,"vendor":{"opaque":1},"capabilities":{"tools":true,"vision":true},"info":{"params":{"temperature":0.7},"meta":{"description":"mine","capabilities":{"citations":false,"vision":true}}}}`)
	var got map[string]json.RawMessage
	if err := json.Unmarshal(modelVisionMetadata(raw, false), &got); err != nil {
		t.Fatal(err)
	}
	if string(got["created"]) != "9007199254740993" || string(got["vendor"]) != `{"opaque":1}` {
		t.Fatalf("upstream fields changed: %s", modelVisionMetadata(raw, false))
	}
	var info struct {
		Params map[string]float64 `json:"params"`
		Meta   struct {
			Description  string          `json:"description"`
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"meta"`
	}
	_ = json.Unmarshal(got["info"], &info)
	if info.Params["temperature"] != 0.7 || info.Meta.Description != "mine" || info.Meta.Capabilities["vision"] || info.Meta.Capabilities["citations"] {
		t.Errorf("metadata changed: %+v", info)
	}
	var caps map[string]bool
	_ = json.Unmarshal(got["capabilities"], &caps)
	if !caps["tools"] || caps["vision"] {
		t.Errorf("capabilities %v", caps)
	}
}
