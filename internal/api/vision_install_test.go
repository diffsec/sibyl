package api

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diffsec/sibyl/internal/download"
	"github.com/diffsec/sibyl/internal/hf"
)

func TestDownloadVisionByModel(t *testing.T) {
	const rev = "4c577be098c274a1f579e072178db01dd3a8e449"
	for _, tc := range []struct {
		folder, pack, companion string
	}{
		{"Inkling-2-Mini-Strata", "Inkling-2-Mini-SQ-20.strata", "Inkling-2-Mini-Vision-v2.strata"},
		{"Qwen4-35B-A3B-Strata", "Qwen4-35B-A3B-Balanced.strata", "Qwen4-35B-A3B-Vision.strata"},
	} {
		t.Run(tc.folder, func(t *testing.T) {
			f := newFixture(t)
			repo := "strata-engine/" + tc.folder
			folder := filepath.Join(f.paths.Models, tc.folder)
			files := map[string]string{tc.pack: "base weights", tc.companion: "vision"}
			if strings.HasPrefix(tc.pack, "Qwen4") {
				files["Qwen4-35B-A3B-MTP.strata"] = "mtp"
				files["Qwen4-35B-A3B-PLE-Q4.gguf"] = "ple"
			}
			var tree []map[string]any
			for name, data := range files {
				if name != tc.companion {
					write(t, filepath.Join(folder, name), data)
				}
				tree = append(tree, map[string]any{"type": "file", "path": name, "size": len(data), "lfs": map[string]string{"oid": fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}})
			}
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/models/" + repo:
					_ = json.NewEncoder(w).Encode(map[string]string{"sha": rev})
				case "/api/models/" + repo + "/tree/" + rev:
					_ = json.NewEncoder(w).Encode(tree)
				case "/" + repo + "/resolve/" + rev + "/" + tc.companion:
					_, _ = w.Write([]byte(files[tc.companion]))
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(hub.Close)
			s := f.server
			applied := make(chan struct{}, 1)
			s.Downloads = &download.Manager{ModelsDir: f.paths.Models, StateFile: filepath.Join(f.paths.Config, "downloads.json"),
				HF: hf.New(hub.URL, ""), Log: s.Log, OnDone: func() { s.OnDownloadDone(); applied <- struct{}{} }}
			if err := s.Downloads.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if code, body := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0],"layout":"span"}`, true); code != http.StatusOK {
				t.Fatalf("hardware: %d %v", code, body)
			}
			id := strings.ToLower(tc.folder + "--" + strings.TrimSuffix(tc.pack, ".strata"))
			payload := `{"model_id":"` + id + `"}`
			code, body := f.do(t, "POST", "/downloads", payload, true)
			if code != http.StatusAccepted || body["companion_only"] != true || body["dir"] != tc.folder || body["bytes_total"] != float64(6) {
				t.Fatalf("queue: %d %v", code, body)
			}
			select {
			case <-applied:
			case <-time.After(3 * time.Second):
				t.Fatalf("no apply: %+v", s.Downloads.List())
			}
			cfg, err := os.ReadFile(f.paths.llamaSwapFile())
			if err != nil || !strings.Contains(string(cfg), "--vision /models/"+tc.folder+"/"+tc.companion) {
				t.Fatalf("model was not updated in place: %s %v", cfg, err)
			}
			if code, body = f.do(t, "POST", "/downloads", payload, true); code != http.StatusUnprocessableEntity {
				t.Fatalf("duplicate: %d %v", code, body)
			}
		})
	}
}

func TestDownloadVisionByModelRefusals(t *testing.T) {
	f := newFixture(t)
	f.server.Downloads = &download.Manager{}
	if code, body := f.do(t, "PUT", "/models/chat-14b", `{"embedding":true}`, true); code != http.StatusOK {
		t.Fatalf("embedding: %d %v", code, body)
	}
	for payload, want := range map[string]int{
		`{"model_id":"big","pool":"pool-1"}`:         http.StatusBadRequest,
		`{"model_id":"big","variant":"other"}`:       http.StatusBadRequest,
		`{"model_id":"big","dir":"outside"}`:         http.StatusBadRequest,
		`{"model_id":"missing"}`:                     http.StatusNotFound,
		`{"model_id":"chat-14b","repo":"org/model"}`: http.StatusUnprocessableEntity,
		`{"model_id":"big"}`:                         http.StatusUnprocessableEntity,
		`{"model_id":"big","repo":"../model"}`:       http.StatusUnprocessableEntity,
	} {
		if code, body := f.do(t, "POST", "/downloads", payload, true); code != want {
			t.Errorf("%s: got %d %v, want %d", payload, code, body, want)
		}
	}
}
