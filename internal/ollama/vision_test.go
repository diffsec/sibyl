package ollama

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestShowEffectiveVision(t *testing.T) {
	shim := &Shim{Models: func(context.Context) ([]ModelInfo, error) {
		return []ModelInfo{{ID: "vision", Vision: true}, {ID: "disabled"}, {ID: "text"}, {ID: "embedding", Vision: true, Embedding: true}}, nil
	}}
	mux := http.NewServeMux()
	shim.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, tc := range []struct {
		id                string
		vision, embedding bool
	}{{"vision", true, false}, {"disabled", false, false}, {"text", false, false}, {"embedding", false, true}} {
		code, body := post(t, srv, "/api/show", `{"model":"`+tc.id+`"}`)
		var result struct {
			Capabilities []string `json:"capabilities"`
		}
		if err := json.Unmarshal([]byte(body), &result); err != nil || code != http.StatusOK {
			t.Fatalf("show %s: %d %s %v", tc.id, code, body, err)
		}
		caps := map[string]bool{}
		for _, cap := range result.Capabilities {
			caps[cap] = true
		}
		if caps["vision"] != tc.vision || caps["embedding"] != tc.embedding || caps["completion"] == tc.embedding {
			t.Errorf("show %s capabilities=%v", tc.id, result.Capabilities)
		}
	}
}

func TestOllamaJPEGAndDataURIForwarding(t *testing.T) {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	base64Image := base64.StdEncoding.EncodeToString(encoded.Bytes())
	uri := "data:image/jpeg;base64," + base64Image
	srv, up := newShim(t)
	for _, image := range []string{base64Image, uri} {
		body, _ := json.Marshal(map[string]any{"model": "chat", "stream": false, "messages": []any{map[string]any{"role": "user", "content": "Describe", "images": []string{image}}}})
		code, response := post(t, srv, "/api/chat", string(body))
		if code != http.StatusOK {
			t.Fatalf("chat %d %s", code, response)
		}
		messages := up.lastChat["messages"].([]any)
		parts := messages[0].(map[string]any)["content"].([]any)
		url := parts[1].(map[string]any)["image_url"].(map[string]any)["url"]
		if url != uri {
			t.Error("JPEG bytes or MIME type changed")
		}
	}
}

func TestGenerationRejectsTrailingBody(t *testing.T) {
	srv, up := newShim(t)
	for _, path := range []string{"/api/chat", "/api/generate"} {
		code, body := post(t, srv, path, `{"model":"chat","prompt":"hello","messages":[{"role":"user","content":"hello"}]} {"extra":true}`)
		if code != http.StatusBadRequest || !strings.Contains(body, "one JSON value") {
			t.Errorf("%s accepted trailing request: %d %s", path, code, body)
		}
		if up.lastChat != nil {
			t.Error("invalid body reached inference")
		}
	}
}
