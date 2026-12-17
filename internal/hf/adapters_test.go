package hf

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// The adapter search asks for GGUF repositories whose card names the
// model as an adapter base, marks the harness adapters, and skips a
// repository with a name that is not valid.
func TestSearchAdapters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/models" || !slices.Equal(q["filter"], []string{"gguf", "base_model:adapter:Qwen/Qwen4-35B-A3B"}) ||
			q.Get("sort") != "downloads" || q.Get("limit") != "5" {
			http.Error(w, "unexpected query "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `[{"id":"AtomicChat/Qwen4-35B-A3B-Pi-LoRA","downloads":12,"likes":3,"tags":["gguf","lora","harness-adapter"]},
			{"id":"u/Plain-LoRA","downloads":4},{"id":"../bad","downloads":1}]`)
	}))
	t.Cleanup(srv.Close)
	got, err := New(srv.URL, "").SearchAdapters(context.Background(), "Qwen/Qwen4-35B-A3B", 5)
	if err != nil {
		t.Fatal(err)
	}
	want := []Adapter{
		{Repo: "AtomicChat/Qwen4-35B-A3B-Pi-LoRA", Base: "Qwen/Qwen4-35B-A3B", Downloads: 12, Likes: 3, Harness: true},
		{Repo: "u/Plain-LoRA", Base: "Qwen/Qwen4-35B-A3B", Downloads: 4},
	}
	if !slices.Equal(got, want) {
		t.Errorf("adapters = %+v", got)
	}
	if _, err := New(srv.URL, "").SearchAdapters(context.Background(), "not a repo", 5); err == nil {
		t.Error("an invalid base was searched")
	}
}
