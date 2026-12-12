package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
)

func TestVisionApply(t *testing.T) {
	f := newFixture(t)
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		write(t, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_total"), strconv.Itoa(6<<30))
	}
	data, err := gguf.Encode(map[string]any{
		"general.architecture": "llama", "llama.block_count": 32, "llama.context_length": 131072,
		"llama.attention.head_count": 8, "llama.attention.head_count_kv": 8, "llama.attention.key_length": 128,
	})
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(f.paths.Models, "eye")
	write(t, filepath.Join(folder, "eye.gguf"), string(data))
	write(t, filepath.Join(folder, "mmproj-F16.gguf"), "")
	if err := os.Truncate(filepath.Join(folder, "mmproj-F16.gguf"), 1<<30); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`, true); code != http.StatusOK {
		t.Fatalf("hardware: %d %v", code, body)
	}
	check := func(enabled bool) int {
		t.Helper()
		_, raw := f.doRaw(t, "GET", "/models")
		var list []modelView
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		cfg, err := os.ReadFile(f.paths.llamaSwapFile())
		if err != nil || strings.Contains(string(cfg), "--mmproj /models/eye/mmproj-F16.gguf") != enabled {
			t.Fatalf("vision %v: config %s, err %v", enabled, cfg, err)
		}
		for _, m := range list {
			if m.ID != "eye" {
				continue
			}
			if m.Vision != enabled || m.VisionSize != 1<<30 || m.Fit == nil || len(m.Fit.TensorSplit) != 2 {
				t.Fatalf("vision %v: %+v", enabled, m)
			}
			if split := m.Fit.TensorSplit; (split[0] < split[1]) != enabled {
				t.Errorf("vision %v: split %v", enabled, split)
			}
			return m.Fit.Ctx
		}
		t.Fatal("missing eye model")
		return 0
	}
	on := check(true)
	if code, b := f.do(t, "PUT", "/models/eye", `{"vision":false}`, true); code != http.StatusOK {
		t.Fatalf("disable: %d %v", code, b)
	}
	if off := check(false); off <= on {
		t.Fatalf("projector not budgeted: text context %d, vision %d", off, on)
	}
	if code, _ := f.do(t, "PUT", "/models/eye", `{"vision":true,"embedding":true}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("vision on an embedding model: %d", code)
	}
	if code, _ := f.do(t, "PUT", "/models/chat-14b", `{"vision":true}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("vision without a companion: %d", code)
	}
}

func TestDeleteSharedProjector(t *testing.T) {
	f := newFixture(t)
	folder := filepath.Join(f.paths.Models, "shared")
	for _, name := range []string{"eye-Q4_K_M.gguf", "eye-Q8_0.gguf", "mmproj-F16.gguf", ".sibyl-source.json"} {
		write(t, filepath.Join(folder, name), "x")
	}
	for i, id := range []string{"shared--eye-q4_k_m", "shared--eye-q8_0"} {
		if code, b := f.do(t, "DELETE", "/models/"+id, "", true); code != http.StatusOK {
			t.Fatalf("delete: %d %v", code, b)
		}
		if i == 0 {
			if _, err := os.Stat(filepath.Join(folder, "mmproj-F16.gguf")); err != nil {
				t.Errorf("projector still needed: %v", err)
			}
		}
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("download folder still present: %v", err)
	}
}
