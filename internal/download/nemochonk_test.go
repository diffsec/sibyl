package download

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/models"
)

func nemoChonkHub() *fakeHub {
	return &fakeHub{files: map[string][]byte{
		"NemoChonk-Nano-95B-A7B-Compact.strata": []byte("compact"),
		"NemoChonk-Nano-95B-A7B-Ultra.strata":   []byte("ultra"),
		"NemoChonk-Nano-95B-A7B-Vision.strata":  []byte("vision"),
		"NemoChonk-Nano-95B-A7B-DMTP5.strata":   []byte("optional draft"),
		"NemoChonk-Nano-95B-A7B-Draft.strata":   []byte("unrelated draft"),
		"tokenizer/tekken.json":                 []byte("tekken"),
		"tokenizer/tokenizer.json":              []byte("tokenizer"),
		"tokenizer/generation_config.json":      []byte("generation config"),
		"tokenizer/chat_template.jinja":         []byte("chat template"),
	}, plain: map[string]bool{
		"tokenizer/tekken.json": true, "tokenizer/tokenizer.json": true,
		"tokenizer/generation_config.json": true, "tokenizer/chat_template.jinja": true,
	}}
}

func TestDownloadNemoChonkPack(t *testing.T) {
	for _, build := range []string{"Compact", "Ultra"} {
		t.Run(build, func(t *testing.T) {
			hub := nemoChonkHub()
			m := idleManager(t, hub)
			variant := "NemoChonk-Nano-95B-A7B-" + build
			j, err := m.Add(t.Context(), "o/r", rev, variant, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.fetchAll(t.Context(), &j); err != nil {
				t.Fatal(err)
			}
			folder := filepath.Join(m.ModelsDir, j.Dir)
			for p, body := range hub.files {
				included := p == variant+".strata" || p == "NemoChonk-Nano-95B-A7B-Vision.strata" || strings.HasPrefix(p, "tokenizer/")
				got, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(p)))
				if included {
					if err != nil || !bytes.Equal(got, body) {
						t.Errorf("%s: %q, %v", p, got, err)
					}
				} else if !os.IsNotExist(err) {
					t.Errorf("downloaded another pack or optional drafter %s", p)
				}
			}
			all, err := models.Scan(m.ModelsDir)
			if err != nil || len(all) != 1 || all[0].Family != models.StrataNemoChonk || all[0].RAM != 0 || all[0].Size != int64(len(hub.files[variant+".strata"])) || all[0].VisionSize != 6 {
				t.Fatalf("installed model: %+v, %v", all, err)
			}
			if hub.gets.Load() != 6 {
				t.Errorf("unexpected file downloads: %d", hub.gets.Load())
			}
		})
	}
}

func TestInstallNemoChonkVisionCanonical(t *testing.T) {
	const repo = "strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata"
	const pack = "NemoChonk-Nano-95B-A7B-Compact.strata"
	const vision = "NemoChonk-Nano-95B-A7B-Vision.strata"
	hub := nemoChonkHub()
	m := idleManager(t, hub)
	// Keep the fixture's existing routes while requiring discovery and download
	// to use the family's canonical repository, with no repository input.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, repo) {
			t.Errorf("requested noncanonical repository: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		r = r.Clone(r.Context())
		r.URL.Path = strings.Replace(r.URL.Path, repo, "o/r", 1)
		hub.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	m.HF, m.HTTP = hf.New(srv.URL, ""), srv.Client()
	folder := filepath.Join(m.ModelsDir, "manual")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(folder, pack)
	if err := os.WriteFile(base, hub.files[pack], 0o640); err != nil {
		t.Fatal(err)
	}
	all, err := models.Scan(m.ModelsDir)
	if err != nil || len(all) != 1 {
		t.Fatalf("manual model: %+v, %v", all, err)
	}
	j, err := m.AddVision(t.Context(), all[0], "", "")
	if err != nil || j.Repo != repo || j.Revision != rev || !j.CompanionOnly || len(j.Files) != 1 || len(j.BaseFiles) != 1 || j.Files[0].Path != vision || j.BaseFiles[0].Path != pack {
		t.Fatalf("companion job: %+v, %v", j, err)
	}
	if err := os.WriteFile(base, []byte("changed"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := m.fetchAll(t.Context(), &j); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") || hub.gets.Load() != 0 {
		t.Fatalf("unverified base accepted: %v, downloads %d", err, hub.gets.Load())
	}
	if err := os.WriteFile(base, hub.files[pack], 0o640); err != nil {
		t.Fatal(err)
	}
	if err := m.fetchAll(t.Context(), &j); err != nil {
		t.Fatal(err)
	}
	installed, err := models.Scan(m.ModelsDir)
	if err != nil || len(installed) != 1 || installed[0].ID != all[0].ID || installed[0].VisionSize != 6 || hub.gets.Load() != 1 {
		t.Fatalf("vision attachment: %+v, %v, downloads %d", installed, err, hub.gets.Load())
	}
	if got, err := os.ReadFile(base); err != nil || !bytes.Equal(got, hub.files[pack]) {
		t.Fatalf("modified original pack: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(folder, ".sibyl-source.json")); !os.IsNotExist(err) {
		t.Fatal("claimed ownership of manual pack")
	}
}
