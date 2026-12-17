package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/router"
)

func ggufFile(t *testing.T, kv map[string]any, ts ...gguf.Tensor) string {
	t.Helper()
	data, err := gguf.EncodeTensors(kv, ts)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func dims(name string, d ...int64) gguf.Tensor {
	n := int64(1)
	for _, x := range d {
		n *= x
	}
	return gguf.Tensor{Name: name, Size: n, Dims: d}
}

// writeLoRAModels installs a llama model and three adapters: one that
// fits it, one for a wider model, and one for another architecture.
func writeLoRAModels(t *testing.T, f *fixture) {
	t.Helper()
	write(t, filepath.Join(f.paths.Models, "Qwen", "Qwen.gguf"), ggufFile(t,
		map[string]any{"general.architecture": "llama", "llama.block_count": 1, "llama.context_length": 4096},
		dims("token_embd.weight", 64, 32), dims("blk.0.attn_q.weight", 64, 64), dims("output.weight", 64, 32)))
	adapter := func(arch string, width int64) string {
		return ggufFile(t, map[string]any{"general.architecture": arch, "general.type": "adapter", "adapter.type": "lora", "adapter.lora.alpha": float32(16)},
			dims("blk.0.attn_q.weight.lora_a", width, 8), dims("blk.0.attn_q.weight.lora_b", 8, 64))
	}
	write(t, filepath.Join(f.paths.Models, "Agent-LoRA", "Agent-LoRA.gguf"), adapter("llama", 64))
	write(t, filepath.Join(f.paths.Models, "Agent-LoRA", ".sibyl-source.json"), `{"repo":"h/Agent-LoRA"}`)
	write(t, filepath.Join(f.paths.Models, "Wide-LoRA", "Wide-LoRA.gguf"), adapter("llama", 96))
	write(t, filepath.Join(f.paths.Models, "Other-LoRA", "Other-LoRA.gguf"), adapter("qwen3", 64))
}

// TestLoRAAdapters checks that an adapter file is not a model of its own,
// that a model loads only the adapters that pass llama.cpp's checks, that
// llama-server gets them at scale 0, and that the router and the Ollama
// list name them as <model>+<adapter>.
func TestLoRAAdapters(t *testing.T) {
	f := newFixture(t)
	writeLoRAModels(t, f)

	code, body := f.doRaw(t, "GET", "/models")
	if code != http.StatusOK {
		t.Fatalf("models = %d %s", code, body)
	}
	var list []modelView
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(m modelView) bool { return m.ID == "agent-lora" })
	if i < 0 || !list[i].Adapter || list[i].Meta == nil || list[i].Meta.Adapter == nil || list[i].Meta.Adapter.Type != "lora" {
		t.Fatalf("agent-lora = %+v", list)
	}

	if code, b := f.do(t, "PUT", "/models/agent-lora", `{}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("settings of an adapter = %d %v", code, b)
	}
	for adapter, want := range map[string]string{
		"wide-lora":  "another shape",
		"other-lora": "for qwen3 models",
		"missing":    "not installed",
		"chat-14b":   "not an adapter",
	} {
		code, b := f.do(t, "PUT", "/models/qwen", `{"lora":[{"adapter":"`+adapter+`"}]}`, true)
		if code != http.StatusUnprocessableEntity || !strings.Contains(b["error"].(string), want) {
			t.Errorf("%s: %d %v, want %q", adapter, code, b, want)
		}
	}
	if code, b := f.do(t, "PUT", "/models/qwen", `{"lora":[{"adapter":"agent-lora","scale":0.5}]}`, true); code != http.StatusOK {
		t.Fatalf("a fitting adapter = %d %v", code, b)
	}
	cfg, err := os.ReadFile(f.paths.llamaSwapFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), "--lora /models/Agent-LoRA/Agent-LoRA.gguf --lora-init-without-apply") {
		t.Errorf("llama-swap config lacks the adapter:\n%s", cfg)
	}
	if strings.Contains(string(cfg), "agent-lora:") {
		t.Errorf("the adapter is a llama-swap model:\n%s", cfg)
	}
	var local []router.LocalModel
	raw, err := os.ReadFile(f.paths.routerFile(router.ModelsName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &local); err != nil {
		t.Fatal(err)
	}
	j := slices.IndexFunc(local, func(m router.LocalModel) bool { return m.ID == "qwen" })
	if j < 0 || !slices.Equal(local[j].Adapters, []router.LocalAdapter{{ID: "agent-lora", Index: 0, Scale: 0.5}}) {
		t.Errorf("router models = %+v", local)
	}
	if slices.ContainsFunc(local, func(m router.LocalModel) bool { return strings.HasSuffix(m.ID, "-lora") }) {
		t.Errorf("an adapter is a router model: %+v", local)
	}

	ol, err := f.server.OllamaModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range ol {
		names = append(names, m.ID)
	}
	if !slices.Contains(names, "qwen+agent-lora") || slices.Contains(names, "agent-lora") {
		t.Errorf("Ollama list = %v", names)
	}

	for _, path := range []string{"/models/agent-lora/load", "/models/agent-lora/benchmark"} {
		if code, _ := f.do(t, "POST", path, "", true); code != http.StatusUnprocessableEntity {
			t.Errorf("POST %s = %d, want 422", path, code)
		}
	}

	// A deleted adapter drops out with an issue, and the model still runs.
	code, b := f.do(t, "DELETE", "/models/agent-lora", "", true)
	if code != http.StatusOK {
		t.Fatalf("delete = %d %v", code, b)
	}
	issues, _ := json.Marshal(b["issues"])
	if !strings.Contains(string(issues), "lora agent-lora: the adapter is not installed; the model runs without it") {
		t.Errorf("issues = %s", issues)
	}
	cfg, _ = os.ReadFile(f.paths.llamaSwapFile())
	if strings.Contains(string(cfg), "--lora") || !strings.Contains(string(cfg), "Qwen.gguf") {
		t.Errorf("after the delete:\n%s", cfg)
	}
}

// TestAdapterFinder checks that the finder searches the model's lineage
// for adapter repositories and marks the one that is installed.
func TestAdapterFinder(t *testing.T) {
	f := newFixture(t)
	writeLoRAModels(t, f)
	write(t, filepath.Join(f.paths.Models, "Qwen", ".sibyl-source.json"), `{"repo":"u/Qwen-GGUF"}`)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/u/Qwen-GGUF", "/api/models/u/Qwen":
			_, _ = io.WriteString(w, `{"cardData":{}}`)
		case "/api/models":
			q := r.URL.Query()
			if !slices.Contains(q["filter"], "gguf") {
				http.Error(w, "no gguf filter", http.StatusBadRequest)
				return
			}
			switch {
			case slices.Contains(q["filter"], "base_model:adapter:u/Qwen"):
				_, _ = io.WriteString(w, `[{"id":"h/Agent-LoRA","downloads":9,"tags":["gguf","lora","harness-adapter"]},{"id":"x/Plain-LoRA","downloads":20}]`)
			default:
				_, _ = io.WriteString(w, `[]`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	f.server.HF = hf.New(hub.URL, "")

	code, body := f.doRaw(t, "GET", "/models/qwen/adapters")
	if code != http.StatusOK {
		t.Fatalf("adapters = %d %s", code, body)
	}
	var v adaptersView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	if v.Source != "u/Qwen-GGUF" || len(v.Adapters) != 2 {
		t.Fatalf("view = %+v", v)
	}
	first, second := v.Adapters[0], v.Adapters[1]
	if first.Repo != "x/Plain-LoRA" || first.Harness || first.Installed != "" || first.Match != "model" {
		t.Errorf("first = %+v", first)
	}
	if second.Repo != "h/Agent-LoRA" || !second.Harness || second.Installed != "agent-lora" {
		t.Errorf("second = %+v", second)
	}
	if code, _ := f.doRaw(t, "GET", "/models/agent-lora/adapters"); code != http.StatusUnprocessableEntity {
		t.Errorf("adapters of an adapter = %d, want 422", code)
	}
}
