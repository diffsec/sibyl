package models

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
)

// TestProjectorKind uses the keys of the ggml-org projectors that ran on the
// test host: VoxCPM2 and Chatterbox Turbo have an audio generator and a
// speaker encoder, Qwen3-ASR has an audio encoder only.
func TestProjectorKind(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		kv   map[string]any
		want string
	}{
		"voxcpm2":    {map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true, "clip.has_gen_audio_encoder": true}, KindSpeech},
		"qwen3-asr":  {map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true}, KindTranscription},
		"qwen2.5-vl": {map[string]any{"general.type": "clip-vision", "clip.has_vision_encoder": true}, ""},
		"omni":       {map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true, "clip.has_vision_encoder": true}, ""},
	} {
		data, err := gguf.Encode(tc.kv)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name+".gguf")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ProjectorKind(path)
		if err != nil || got != tc.want {
			t.Errorf("%s: kind %q, err %v, want %q", name, got, err, tc.want)
		}
	}
	if _, err := ProjectorKind(filepath.Join(dir, "missing.gguf")); err == nil {
		t.Error("a missing projector gave no error")
	}
}

// TestVoiceProjectorNames checks that the scan pairs each ggml-org voice
// model with its projector, which carries the kind.
func TestVoiceProjectorNames(t *testing.T) {
	for model, proj := range map[string]string{
		"VoxCPM2-Q8_0.gguf":          "mmproj-VoxCPM2-BF16.gguf",
		"chatterbox-turbo-Q8_0.gguf": "mmproj-chatterbox-turbo-F16.gguf",
		"s2-pro-Q8_0.gguf":           "mmproj-s2-pro-BF16.gguf",
		"Qwen3-ASR-1.7B-Q8_0.gguf":   "mmproj-Qwen3-ASR-1.7B-Q8_0.gguf",
	} {
		if got := PickProjector(model, []string{proj, "mmproj-Other-F16.gguf"}); got != proj {
			t.Errorf("%s: projector %q, want %q", model, got, proj)
		}
	}
}
