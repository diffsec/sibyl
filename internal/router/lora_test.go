package router

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
)

// withAdapters gives the local model "small" two LoRA adapters.
func withAdapters(t *testing.T, h *harness) {
	t.Helper()
	write(t, filepath.Join(h.dir, ModelsName), `[{"id":"small","context":1000,
		"presets":{"coding":{"temperature":0.6,"top_k":20}},
		"adapters":[{"id":"agent","index":0,"scale":1},{"id":"terse","index":1,"scale":0.5}]}]`)
	if err := h.router.Reload(); err != nil {
		t.Fatal(err)
	}
}

// loraOf returns the lora field of a request that the local model got.
func loraOf(t *testing.T, got map[string]any) []LoRAUse {
	t.Helper()
	raw, _ := json.Marshal(got["lora"])
	var out []LoRAUse
	_ = json.Unmarshal(raw, &out)
	return out
}

func TestAdapterRequests(t *testing.T) {
	h := newHarness(t, "")
	withAdapters(t, h)

	resp := h.post(t, "/v1/chat/completions", localKey, chatBody("small+agent", "hi"))
	if resp.StatusCode != 200 || resp.Header.Get("X-Sibyl-Route") != "local/small" {
		t.Fatalf("status %d route %q", resp.StatusCode, resp.Header.Get("X-Sibyl-Route"))
	}
	got := h.local.last()
	if got["model"] != "small" || !slices.Equal(loraOf(t, got), []LoRAUse{{ID: 0, Scale: 1}}) {
		t.Errorf("request %v", got)
	}

	// An adapter and a preset together. The model name chose the adapter,
	// so the client's own lora field is replaced.
	body := chatBody("small+terse:coding", "hi")
	body["lora"] = []map[string]any{{"id": 0, "scale": 2}}
	h.post(t, "/v1/chat/completions", localKey, body)
	got = h.local.last()
	if !slices.Equal(loraOf(t, got), []LoRAUse{{ID: 1, Scale: 0.5}}) || got["temperature"] != 0.6 {
		t.Errorf("request %v", got)
	}

	// The model alone runs without an adapter, and a client that sends its
	// own lora field keeps it.
	body = chatBody("small", "hi")
	body["lora"] = []map[string]any{{"id": 1, "scale": 0.25}}
	h.post(t, "/v1/chat/completions", localKey, body)
	if l := loraOf(t, h.local.last()); !slices.Equal(l, []LoRAUse{{ID: 1, Scale: 0.25}}) {
		t.Errorf("the client's own lora field = %v", l)
	}

	// Messages requests get the adapter too.
	h.post(t, "/v1/messages", localKey, map[string]any{"model": "small+agent", "max_tokens": 5,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if l := loraOf(t, h.local.last()); !slices.Equal(l, []LoRAUse{{ID: 0, Scale: 1}}) {
		t.Errorf("messages request lora = %v", l)
	}

	for _, name := range []string{"small+nope", "small+agent:poetry"} {
		if resp := h.post(t, "/v1/chat/completions", localKey, chatBody(name, "hi")); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", name, resp.StatusCode)
		}
	}
}

func TestAdapterModelList(t *testing.T) {
	h := newHarness(t, "")
	withAdapters(t, h)
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+localKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Data []struct {
			ID    string `json:"id"`
			Owner string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	for _, d := range out.Data {
		owners[d.ID] = d.Owner
	}
	if owners["small+agent"] != "sibyl-lora" || owners["small+terse"] != "sibyl-lora" {
		t.Errorf("models = %v, want small+agent and small+terse", owners)
	}
}

// A fallback to a provider must not carry llama-server's lora field.
func TestLoRAOnlyForTheLocalRoute(t *testing.T) {
	d := Decision{Route: Route{Model: "small"}, LoRA: []LoRAUse{{ID: 0, Scale: 1}}}
	if loraFor(d, Route{Provider: "cloud", Model: "big"}) != nil {
		t.Error("a provider route got the lora field")
	}
	if loraFor(d, Route{Model: "other"}) != nil {
		t.Error("another local model got the lora field")
	}
	if len(loraFor(d, d.Route)) != 1 {
		t.Error("the local route lost the lora field")
	}
}
