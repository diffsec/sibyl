package models

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPickProjector(t *testing.T) {
	for _, tc := range []struct {
		model string
		files []string
		want  string
	}{
		{"Vision-7B-UD-Q4_K_XL.gguf_file", []string{"mmproj-BF16.gguf", "mmproj-F32.gguf", "mmproj-F16.gguf"}, "mmproj-F16.gguf"},
		{"Qwen2.5-VL-7B-Instruct-Q4_K_M-00001-of-00002.gguf", []string{"mmproj-F16.gguf", "mmproj-Qwen2.5-VL-7B-Instruct-Q8_0.gguf"}, "mmproj-Qwen2.5-VL-7B-Instruct-Q8_0.gguf"},
		{"Qwen3-VL-4B-Instruct.Q5_K_M.gguf", []string{"Qwen3-VL-4B-Instruct.mmproj-f16.gguf", "Qwen3-VL-8B-Instruct.mmproj-f16.gguf"}, "Qwen3-VL-4B-Instruct.mmproj-f16.gguf"},
		{"gemma-3-4b-it-Q8_0.gguf", []string{"mmproj-model-f16.gguf"}, "mmproj-model-f16.gguf"},
		{"qwen-7b.gguf", []string{"mmproj-qwen-72b-f16.gguf", "../mmproj.gguf", "mmproj --model.gguf", "mmproj.json"}, ""},
	} {
		if got := PickProjector(tc.model, tc.files); got != tc.want {
			t.Errorf("%s: picked %q, want %q", tc.model, got, tc.want)
		}
	}
}

func TestScanVisionIsolation(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Eye-Q4_K_M.gguf", "Eye-Q8_0.gguf", "mmproj-F16.gguf"} {
		touch(t, filepath.Join(root, name), 3)
	}
	got, err := Scan(root)
	if err != nil || len(got) != 2 || got[0].VisionSize != 3 || got[1].VisionSize != 3 {
		t.Fatalf("shared projector: %+v, %v", got, err)
	}
	touch(t, filepath.Join(root, "Other.gguf"), 1)
	touch(t, filepath.Join(root, "Eye.mmproj-f16.gguf"), 4)
	if err := os.Symlink("mmproj-F16.gguf", filepath.Join(root, "Other.mmproj-f16.gguf")); err != nil {
		t.Fatal(err)
	}
	got, err = Scan(root)
	if err != nil || len(got) != 3 || got[0].VisionSize != 4 || got[1].VisionSize != 4 || got[2].VisionPath != "" {
		t.Fatalf("ambiguous folder: %+v, %v", got, err)
	}
}

func TestStrataVisionSelection(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Inkling-2-Mini-SQ-20.strata", "Inkling-2-Mini-Vision.strata", "Inkling-2-Mini-Vision-v2.strata", "Qwen4-35B-A3B-Balanced.strata", "Qwen4-35B-A3B-Vision.strata"} {
		touch(t, filepath.Join(root, name), 5)
	}
	got, err := Scan(root)
	if err != nil || len(got) != 2 || got[0].VisionPath != "Inkling-2-Mini-Vision-v2.strata" || got[1].VisionPath != "Qwen4-35B-A3B-Vision.strata" {
		t.Fatalf("native vision selection: %+v, %v", got, err)
	}
	for _, m := range got {
		if m.VisionWeights(Settings{}) <= m.VisionSize || m.VisionWeights(Settings{Vision: new(false)}) != 0 {
			t.Errorf("unexpected vision budget for %s", m.ID)
		}
	}
}
