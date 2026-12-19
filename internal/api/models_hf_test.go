package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/models"
)

func TestWeightsFit(t *testing.T) {
	const gib = int64(1) << 30
	vram, ram := 44*gib, 62*gib
	for _, c := range []struct {
		name      string
		gpu, host int64
		want      Fit
	}{
		// unsloth/Qwen4-35B-A3B-GGUF Q8_0: 35.6 GiB on the GPUs, and a
		// 20.3 GiB per-layer table in the second shard.
		{"table in RAM", 36 * gib, 20 * gib, FitGPU},
		{"table over half the RAM", 36 * gib, 40 * gib, FitNo},
		{"weights over VRAM", 50 * gib, 2 * gib, FitSplit},
		{"too large", 80 * gib, 2 * gib, FitNo},
	} {
		if got := weightsFit(c.gpu, c.host, vram, ram); got != c.want {
			t.Errorf("%s: weightsFit = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestTensorFitsIncludesVision(t *testing.T) {
	const rev = "4c577be098c274a1f579e072178db01dd3a8e449"
	data, err := gguf.EncodeTensors(map[string]any{"general.architecture": "qwen4"}, []gguf.Tensor{
		{Name: "blk.0.ffn_up.weight", Size: 4096},
		{Name: "per_layer_token_embd.weight", Size: 8192},
	})
	if err != nil {
		t.Fatal(err)
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/o/m/resolve/"+rev+"/Model-Q8_0.gguf" {
			t.Errorf("unexpected tensor request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data)
	}))
	t.Cleanup(hub.Close)
	s := &Server{HF: hf.New(hub.URL, ""), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, c := range []struct {
		name   string
		vision int64
		known  bool
		want   Fit
	}{
		{"base fits", 0, true, FitGPU},
		{"companion exceeds VRAM", 4096, true, FitSplit},
		{"companion exceeds available memory", 32768, true, FitNo},
		{"unknown VRAM", 4096, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := hf.Variant{Name: "Model-Q8_0", Size: int64(len(data)) + c.vision, VisionSize: c.vision, Files: []hf.File{
				{Path: "Model-Q8_0.gguf", Size: int64(len(data))},
				{Path: "mmproj-F16.gguf", Size: c.vision},
			}}
			got := s.tensorFits(context.Background(), "o/m", rev, []hf.Variant{v}, 6144, 32768, c.known)
			if got[0] != c.want {
				t.Errorf("fit = %s, want %s", got[0], c.want)
			}
		})
	}
}

func TestHFStrataVisionFit(t *testing.T) {
	const rev = "4c577be098c274a1f579e072178db01dd3a8e449"
	const gib = int64(1) << 30
	f := newFixture(t)
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		write(t, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_total"), strconv.FormatInt(4*gib, 10))
	}
	if code, body := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`, true); code != http.StatusOK {
		t.Fatalf("hardware = %d %v", code, body)
	}
	visionName := models.StrataVisionFiles(models.StrataInkling)[0]
	sha := strings.Repeat("a", 64)
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			entries := []map[string]any{{
				"type": "file", "path": "Inkling-2-Mini-SQ-20.strata", "size": 3 * gib,
				"lfs": map[string]string{"oid": sha},
			}}
			if enabled {
				entries = append(entries, map[string]any{
					"type": "file", "path": visionName, "size": gib / 2,
					"lfs": map[string]string{"oid": sha},
				})
			}
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(entries)
			}))
			t.Cleanup(hub.Close)
			f.server.HF = hf.New(hub.URL, "")
			code, raw := f.doRaw(t, http.MethodGet, "/hf/repos/o/m?revision="+rev)
			if code != http.StatusOK {
				t.Fatalf("status = %d: %s", code, raw)
			}
			var view repoView
			if err := json.Unmarshal(raw, &view); err != nil {
				t.Fatal(err)
			}
			if len(view.Variants) != 1 {
				t.Fatalf("repo = %+v", view)
			}
			want, vision, size := FitGPU, int64(0), 3*gib
			if enabled {
				want, vision, size = FitNo, gib/2, 3*gib+gib/2
			}
			v := view.Variants[0]
			if v.Fit != want || v.VisionSize != vision || v.Size != size {
				t.Errorf("variant = %+v, want fit %s, vision %d, size %d", v, want, vision, size)
			}
		})
	}
}

func TestNemoChonkFit(t *testing.T) {
	const gib = 1 << 30
	compact := hf.Variant{Name: "NemoChonk-Nano-95B-A7B-Compact", Size: 38 * gib, VisionSize: 2 * gib}
	ultra := hf.Variant{Name: "NemoChonk-Nano-95B-A7B-Ultra", Size: 49 * gib, VisionSize: 2 * gib}
	for _, tc := range []struct {
		v          hf.Variant
		first, ram int64
		want       Fit
	}{
		{compact, 8, 64, FitNo},
		{compact, 10, 32, FitSplit},
		{compact, 24, 0, FitUnknown},
		{ultra, 10, 32, FitNo},
		{ultra, 24, 62, FitSplit},
	} {
		if got := nemoChonkFit(tc.v, tc.first*gib-kvReserve, tc.ram*gib); got != tc.want {
			t.Errorf("%s on %d GiB GPU and %d GiB host = %s, want %s", tc.v.Name, tc.first, tc.ram, got, tc.want)
		}
	}
}

func TestQwenVisionFitNeedsOneCard(t *testing.T) {
	f := newFixture(t)
	const gib = 1 << 30
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		write(t, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_total"), strconv.Itoa(6*gib))
	}
	if code, body := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`, true); code != http.StatusOK {
		t.Fatalf("hardware = %d %v", code, body)
	}
	var files []map[string]any
	for name, size := range map[string]int{
		"Qwen4-35B-A3B-Balanced.strata": 3 * gib,
		"Qwen4-35B-A3B-Vision.strata":   gib / 2,
		"Qwen4-35B-A3B-MTP.strata":      gib / 8,
		"Qwen4-35B-A3B-PLE-Q4.gguf":     gib,
	} {
		files = append(files, map[string]any{"type": "file", "path": name, "size": size, "lfs": map[string]string{"oid": strings.Repeat("a", 64)}})
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(files)
	}))
	t.Cleanup(hub.Close)
	f.server.HF = hf.New(hub.URL, "")
	_, raw := f.doRaw(t, "GET", "/hf/repos/o/m?revision="+strings.Repeat("a", 40))
	var view repoView
	if err := json.Unmarshal(raw, &view); err != nil || view.VRAM != 8*gib || len(view.Variants) != 1 || view.Variants[0].Fit != FitNo {
		t.Fatalf("pack and reader fit in aggregate but not on the first GPU: %s, %v", raw, err)
	}
}
