package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/ollama"
	"github.com/diffsec/sibyl/internal/router"
)

func TestRouterWritesEffectiveVision(t *testing.T) {
	f := newFixture(t)
	installed := []models.Model{
		{ID: "gguf", VisionPath: "mmproj.gguf"},
		{ID: "strata", Engine: models.EngineStrata, VisionPath: "Vision.strata"},
		{ID: "text"},
		{ID: "embed", VisionPath: "mmproj.gguf"},
		{ID: "hidden", VisionPath: "mmproj.gguf"},
	}
	off, on := false, true
	settings := map[string]models.Settings{"strata": {Vision: &off}, "text": {Vision: &on}, "embed": {Embedding: true}}
	if err := f.server.writeRouterModels(installed, settings, map[string]bool{"gguf": true, "strata": true, "text": true, "embed": true}); err != nil {
		t.Fatal(err)
	}
	cfg, err := router.LoadConfig(f.paths.routerDir())
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.ModelVision()
	for id, want := range map[string]bool{"gguf": true, "gguf:coding": true, "strata": false, "text": false, "embed": false} {
		if v, ok := got[id]; !ok || v != want {
			t.Errorf("%s vision=%v present=%v, want %v", id, v, ok, want)
		}
	}
	if _, ok := got["hidden"]; ok {
		t.Error("an unserved model was advertised")
	}
}

// Exercise the HTTP handlers together, rather than testing image conversion in
// isolation: clients -> Ollama/router -> the local inference HTTP endpoint.
func TestLocalImageRequestForwarding(t *testing.T) {
	var pngBytes bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 1))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&pngBytes, img); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	uri := "data:image/png;base64," + encoded
	requests := make(chan map[string]any, 1)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("local request path=%s auth=%q content-type=%q", r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"red pixel"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}))
	defer local.Close()
	dir := t.TempDir()
	write(t, filepath.Join(dir, router.ModelsName), `[{"id":"gguf","vision":true,"presets":{"coding":{"temperature":0.6}}},{"id":"strata","vision":true}]`)
	write(t, filepath.Join(dir, router.ProfilesName), "profiles:\n  vision:\n    local_model: strata\n    rules:\n      - name: images stay local\n        when: {has_images: true}\n        route: local\n")
	rt := &router.Server{ConfigDir: dir, LocalURL: local.URL, DefaultKey: "client", OpenWebUIKey: "webui", HTTP: http.DefaultClient}
	if err := rt.Reload(); err != nil {
		t.Fatal(err)
	}
	routerServer := httptest.NewServer(rt.Handler())
	defer routerServer.Close()
	shim := &ollama.Shim{Upstream: routerServer.URL, HTTP: http.DefaultClient, Models: func(context.Context) ([]ollama.ModelInfo, error) {
		return []ollama.ModelInfo{{ID: "gguf", Vision: true}, {ID: "strata", Vision: true}}, nil
	}}
	mux := http.NewServeMux()
	shim.Register(mux)
	ollamaServer := httptest.NewServer(mux)
	defer ollamaServer.Close()
	parts := []any{
		map[string]any{"type": "text", "text": "Describe this"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": uri, "detail": "high"}},
		map[string]any{"type": "text", "text": "Keep the colour."},
	}
	for _, tc := range []struct {
		name, base, path, model, target, key string
		body                                 map[string]any
	}{
		{"gguf multipart", routerServer.URL, "/v1/chat/completions", "gguf", "gguf", "client", map[string]any{"messages": []any{map[string]any{"role": "user", "content": parts}}, "vendor": map[string]any{"keep": true}}},
		{"strata multipart", routerServer.URL, "/v1/chat/completions", "strata", "strata", "webui", map[string]any{"messages": []any{map[string]any{"role": "user", "content": parts}}}},
		{"preset", routerServer.URL, "/v1/chat/completions", "gguf:coding", "gguf", "client", map[string]any{"messages": []any{map[string]any{"role": "user", "content": parts}}}},
		{"profile", routerServer.URL, "/v1/chat/completions", "auto:vision", "strata", "webui", map[string]any{"messages": []any{map[string]any{"role": "user", "content": parts}}}},
		{"ollama chat", ollamaServer.URL, "/api/chat", "gguf", "gguf", "client", map[string]any{"messages": []any{map[string]any{"role": "user", "content": "Describe this", "images": []string{encoded}}}}},
		{"ollama image-only generate", ollamaServer.URL, "/api/generate", "strata", "strata", "webui", map[string]any{"images": []string{encoded}}},
		{"ollama data URI", ollamaServer.URL, "/api/chat", "strata", "strata", "client", map[string]any{"messages": []any{map[string]any{"role": "user", "content": "Describe this", "images": []string{uri}}}}},
		{"anthropic image", routerServer.URL, "/v1/messages", "strata", "strata", "webui", map[string]any{"max_tokens": 10, "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Describe this"}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": encoded}}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.body["model"], tc.body["stream"] = tc.model, false
			raw, _ := json.Marshal(tc.body)
			req, _ := http.NewRequest(http.MethodPost, tc.base+tc.path, bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+tc.key)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "red pixel") {
				t.Fatalf("response %d %s", resp.StatusCode, body)
			}
			sent := <-requests
			if sent["model"] != tc.target {
				t.Errorf("local model=%v, want %s", sent["model"], tc.target)
			}
			msgs := sent["messages"].([]any)
			content := msgs[0].(map[string]any)["content"].([]any)
			imagePart := content[1].(map[string]any)["image_url"].(map[string]any)
			if imagePart["url"] != uri {
				t.Fatal("image bytes or media type changed in transit")
			}
			if tc.path == "/v1/chat/completions" && !reflect.DeepEqual(content, parts) {
				t.Errorf("multipart text, image detail or order changed: %v", content)
			}
			if vendor, ok := tc.body["vendor"]; ok && !reflect.DeepEqual(sent["vendor"], vendor) {
				t.Error("client extension was dropped")
			}
		})
	}
}
func TestOpenWebUIVisionSync(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.paths.Models, "chat-14b.mmproj-f16.gguf"), "projector")
	write(t, f.paths.routerFile(router.ProfilesName), "profiles:\n  auto:\n    local_model: chat-14b\n  text:\n    local_model: big\n")
	installed, err := f.server.scanModels()
	if err != nil {
		t.Fatal(err)
	}
	updates := 0
	current := true
	webui := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer admin" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/models/model":
			if id := r.URL.Query().Get("id"); id == "big" || id == "auto:text" {
				t.Errorf("unrelated text-only override queried: %s", id)
			}
			if r.URL.Query().Get("id") != "chat-14b" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chat-14b", "name": "My chat", "params": map[string]string{"system": "Keep this"},
				"meta": map[string]any{"capabilities": map[string]bool{"vision": current}},
			})
		case "/api/v1/models/model/update":
			var model struct {
				Name   string            `json:"name"`
				Params map[string]string `json:"params"`
				Meta   struct {
					Capabilities map[string]bool `json:"capabilities"`
				} `json:"meta"`
			}
			_ = json.NewDecoder(r.Body).Decode(&model)
			if model.Name != "My chat" || model.Params["system"] != "Keep this" {
				t.Error("workspace choices were not preserved")
			}
			current = model.Meta.Capabilities["vision"]
			updates++
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected Open WebUI request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer webui.Close()
	f.server.OpenWebUI = &OpenWebUI{Base: webui.URL, URL: "http://router/v1"}
	write(t, f.server.owuiKeyFile(), "admin")
	for _, enabled := range []bool{false, false, true} {
		settings := map[string]models.Settings{"chat-14b": {Vision: &enabled}}
		if err := f.server.writeRouterModels(installed, settings, map[string]bool{"chat-14b": true, "big": true}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.server.syncOnce(); err != nil {
			t.Fatal(err)
		}
		if current != enabled {
			t.Errorf("Open WebUI vision=%v, want %v", current, enabled)
		}
	}
	if updates != 2 {
		t.Errorf("Open WebUI made %d writes, want disable and enable only", updates)
	}
}
