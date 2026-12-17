package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/router"
)

// TestVoiceModels checks that the projector marks a speech and a
// transcription model, that each gets a small context and no fit, that
// llama-swap serves each one with its projector, and that the router lists
// them without presets and the Ollama list leaves them out.
func TestVoiceModels(t *testing.T) {
	f := newFixture(t)
	model := func(arch string) string {
		return ggufFile(t, map[string]any{"general.architecture": arch, arch + ".block_count": 1, arch + ".context_length": 32768})
	}
	write(t, filepath.Join(f.paths.Models, "s2-pro", "s2-pro-Q8_0.gguf"), model("qwen3"))
	write(t, filepath.Join(f.paths.Models, "s2-pro", "mmproj-s2-pro-BF16.gguf"),
		ggufFile(t, map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true, "clip.has_gen_audio_encoder": true}))
	write(t, filepath.Join(f.paths.Models, "asr", "Qwen3-ASR-1.7B-Q8_0.gguf"), model("qwen3vl"))
	write(t, filepath.Join(f.paths.Models, "asr", "mmproj-Qwen3-ASR-1.7B-Q8_0.gguf"),
		ggufFile(t, map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true}))

	if code, b := f.do(t, "PUT", "/models/s2-pro--s2-pro-q8_0", `{"embedding":true}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("an embedding speech model = %d %v", code, b)
	}
	if code, b := f.do(t, "PUT", "/models/s2-pro--s2-pro-q8_0", `{}`, true); code != http.StatusOK {
		t.Fatalf("apply = %d %v", code, b)
	}

	code, body := f.doRaw(t, "GET", "/models")
	if code != http.StatusOK {
		t.Fatalf("models = %d %s", code, body)
	}
	var list []modelView
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, m := range list {
		kinds[m.ID] = m.Kind
		if m.Voice() && (m.Vision || m.Fit != nil) {
			t.Errorf("%s: vision %v, fit %+v, want neither", m.ID, m.Vision, m.Fit)
		}
	}
	if kinds["s2-pro--s2-pro-q8_0"] != models.KindSpeech || kinds["asr--qwen3-asr-1.7b-q8_0"] != models.KindTranscription || kinds["chat-14b"] != "" {
		t.Fatalf("kinds = %v", kinds)
	}

	cfg, err := os.ReadFile(f.paths.llamaSwapFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"--mmproj /models/s2-pro/mmproj-s2-pro-BF16.gguf --ctx-size 4096",
		"--mmproj /models/asr/mmproj-Qwen3-ASR-1.7B-Q8_0.gguf --ctx-size 8192",
	} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("llama-swap config lacks %q:\n%s", want, cfg)
		}
	}

	raw, err := os.ReadFile(f.paths.routerFile(router.ModelsName))
	if err != nil {
		t.Fatal(err)
	}
	var local []router.LocalModel
	if err := json.Unmarshal(raw, &local); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(local, func(m router.LocalModel) bool { return m.ID == "s2-pro--s2-pro-q8_0" })
	if i < 0 || local[i].Kind != models.KindSpeech || local[i].Context != models.SpeechContext || local[i].Presets != nil || local[i].Vision {
		t.Errorf("router model = %+v", local)
	}

	infos, err := f.server.OllamaModels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range infos {
		if m.ID == "s2-pro--s2-pro-q8_0" || m.ID == "asr--qwen3-asr-1.7b-q8_0" {
			t.Errorf("the Ollama list has the voice model %s", m.ID)
		}
	}
}
