package download

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/models"
)

const rev = "4c577be098c274a1f579e072178db01dd3a8e449"

type fakeHub struct {
	files   map[string][]byte
	shaFor  map[string]string // override the advertised digest
	plain   map[string]bool   // path -> true: not in LFS, so the tree has its Git blob ID only
	cutOnce sync.Map          // path -> true: first GET stops halfway
	gets    atomic.Int32
	onGet   func(string)
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// gitBlob is the Git blob ID of b.
func gitBlob(b []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(b))
	_, _ = h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/models/o/r":
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": rev})
	case r.URL.Path == "/api/models/o/r/tree/"+rev:
		var tree []map[string]any
		for p, b := range h.files {
			sha := digest(b)
			if o, ok := h.shaFor[p]; ok {
				sha = o
			}
			if h.plain[p] {
				oid := gitBlob(b)
				if o, ok := h.shaFor[p]; ok {
					oid = o
				}
				tree = append(tree, map[string]any{"type": "file", "path": p, "size": len(b), "oid": oid})
				continue
			}
			tree = append(tree, map[string]any{"type": "file", "path": p, "size": len(b), "lfs": map[string]any{"oid": sha}})
		}
		_ = json.NewEncoder(w).Encode(tree)
	case strings.HasPrefix(r.URL.Path, "/o/r/resolve/"+rev+"/"):
		p := strings.TrimPrefix(r.URL.Path, "/o/r/resolve/"+rev+"/")
		if h.onGet != nil {
			h.onGet(p)
		}
		b, ok := h.files[p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h.gets.Add(1)
		if _, cut := h.cutOnce.LoadAndDelete(p); cut {
			// Promise the full body, send half, then drop the connection.
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b[:len(b)/2])
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				_ = conn.Close()
			}
			return
		}
		http.ServeContent(w, r, p, time.Time{}, bytes.NewReader(b))
	default:
		http.NotFound(w, r)
	}
}

func newManager(t *testing.T, hub *fakeHub) (*Manager, chan struct{}) {
	t.Helper()
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	done := make(chan struct{}, 4)
	m := &Manager{
		ModelsDir:    filepath.Join(dir, "models"),
		PoolsDir:     filepath.Join(dir, "pools"),
		StateFile:    filepath.Join(dir, "downloads.json"),
		HF:           hf.New(srv.URL, ""),
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnDone:       func() { done <- struct{}{} },
		StallTimeout: 5 * time.Second,
	}
	if err := os.MkdirAll(m.ModelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return m, done
}

func waitFor(t *testing.T, m *Manager, id string, want Status) Job {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if j, _ := m.Get(id); j.Status == want {
			return j
		} else if j.Status == Failed && want != Failed {
			t.Fatalf("job failed: %s", j.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	j, _ := m.Get(id)
	t.Fatalf("job %s is %s, want %s", id, j.Status, want)
	return j
}

func TestDownloadSplitWithResume(t *testing.T) {
	a := bytes.Repeat([]byte("A"), 300_000)
	b := bytes.Repeat([]byte("B"), 200_000)
	hub := &fakeHub{files: map[string][]byte{
		"Big-Q4-00001-of-00002.gguf": a,
		"Big-Q4-00002-of-00002.gguf": b,
		"Small.gguf":                 []byte("small"),
	}}
	hub.cutOnce.Store("Big-Q4-00001-of-00002.gguf", true)
	m, done := newManager(t, hub)

	j, err := m.Add(context.Background(), "o/r", "", "Big-Q4", "")
	if err != nil {
		t.Fatal(err)
	}
	if j.Revision != rev || j.BytesTotal != int64(len(a)+len(b)) || j.Dir != "Big-Q4" {
		t.Fatalf("job = %+v", j)
	}
	j = waitFor(t, m, j.ID, Done)
	<-done

	for name, want := range map[string][]byte{"Big-Q4-00001-of-00002.gguf": a, "Big-Q4-00002-of-00002.gguf": b} {
		got, err := os.ReadFile(filepath.Join(m.ModelsDir, "Big-Q4", name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: err %v, %d bytes", name, err, len(got))
		}
	}
	if _, err := os.Stat(filepath.Join(m.ModelsDir, "Big-Q4", ".sibyl-source.json")); err != nil {
		t.Errorf("provenance file missing: %v", err)
	}
	if _, err := os.Stat(m.partialDir(&j)); !os.IsNotExist(err) {
		t.Errorf("partial directory left behind: %v", err)
	}
	// The cut transfer must resume, not restart: 3 GETs for 2 files.
	if n := hub.gets.Load(); n != 3 {
		t.Errorf("GET count = %d, want 3", n)
	}

	if _, err := m.Add(context.Background(), "o/r", rev, "Big-Q4", ""); err == nil || !strings.Contains(err.Error(), "already installed") {
		t.Errorf("second add: err = %v, want already installed", err)
	}
}

func TestDownloadChecksumMismatch(t *testing.T) {
	hub := &fakeHub{
		files:  map[string][]byte{"Bad.gguf": []byte("payload")},
		shaFor: map[string]string{"Bad.gguf": strings.Repeat("0", 64)},
	}
	m, _ := newManager(t, hub)
	j, err := m.Add(context.Background(), "o/r", rev, "Bad", "")
	if err != nil {
		t.Fatal(err)
	}
	j = waitFor(t, m, j.ID, Failed)
	if !strings.Contains(j.Error, "SHA-256 mismatch") {
		t.Errorf("error = %q", j.Error)
	}
	if _, err := os.Stat(filepath.Join(m.ModelsDir, "Bad")); !os.IsNotExist(err) {
		t.Error("a model that failed its checksum was installed")
	}
	// The worker saves the state file after the status changes. Wait for
	// that save, or TempDir cleanup races its temporary file.
	deadline := time.Now().Add(10 * time.Second)
	for b, _ := os.ReadFile(m.StateFile); !strings.Contains(string(b), string(Failed)); b, _ = os.ReadFile(m.StateFile) {
		if time.Now().After(deadline) {
			t.Fatal("the failed job never reached the state file")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDownloadIntoPool(t *testing.T) {
	m, done := newManager(t, &fakeHub{files: map[string][]byte{"A.gguf": []byte("a")}})
	if _, err := m.Add(context.Background(), "o/r", rev, "A", "pool-1"); err == nil {
		t.Fatal("queued a download into a pool that does not exist")
	}
	if err := os.MkdirAll(filepath.Join(m.PoolsDir, "pool-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(context.Background(), "o/r", rev, "A", "../models"); err == nil {
		t.Fatal("queued a download outside the pools")
	}
	j, err := m.Add(context.Background(), "o/r", rev, "A", "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, j.ID, Done)
	<-done
	if b, err := os.ReadFile(filepath.Join(m.PoolsDir, "pool-1", "A", "A.gguf")); err != nil || string(b) != "a" {
		t.Fatalf("pool file: %q %v", b, err)
	}
}

func TestAddRejects(t *testing.T) {
	m, _ := newManager(t, &fakeHub{files: map[string][]byte{"A.gguf": []byte("a")}})
	ctx := context.Background()
	for _, c := range []struct{ repo, rev, variant string }{
		{"not-a-repo", "", "A"},
		{"o/r", "main", "A"},
		{"o/r", rev, "Missing"},
	} {
		if _, err := m.Add(ctx, c.repo, c.rev, c.variant, ""); err == nil {
			t.Errorf("Add(%q, %q, %q): want an error", c.repo, c.rev, c.variant)
		}
	}
}

func TestDirName(t *testing.T) {
	for in, want := range map[string]string{"sub/Model-Q4_K_M": "Model-Q4_K_M", "Odd name!": "Odd-name", "..": ""} {
		if got := DirName(in); got != want {
			t.Errorf("DirName(%q) = %q, want %q", in, got, want)
		}
	}
}

// An Edge0 repository downloads as one folder: the files keep their
// subfolders, a file outside LFS is checked against its Git blob ID, and the
// model card's assets stay out.
func TestDownloadEdge0Folder(t *testing.T) {
	hub := &fakeHub{
		files: map[string][]byte{
			"model.json":           []byte(`{"family":"Edge0","context":262144}`),
			"experts.bin":          bytes.Repeat([]byte("e"), 4096),
			"model-skeleton.gguf":  bytes.Repeat([]byte("g"), 2048),
			"mtp/experts.bin":      bytes.Repeat([]byte("m"), 1024),
			"tokenizer/vocab.json": []byte(`{"a":1}`),
			"assets/hero.png":      []byte("png"),
			".gitattributes":       []byte("x"),
		},
		plain: map[string]bool{"model.json": true, "tokenizer/vocab.json": true, ".gitattributes": true},
	}
	m, done := newManager(t, hub)
	// The GGUF file is a part of the folder, not a variant of its own.
	if _, err := m.Add(context.Background(), "o/r", "", "model-skeleton", ""); err == nil {
		t.Error("the folder's GGUF file was offered as a variant")
	}
	j, err := m.Add(context.Background(), "o/r", "", "r", "")
	if err != nil {
		t.Fatal(err)
	}
	if j.Dir != "r" || len(j.Files) != 5 {
		t.Fatalf("job = %+v", j)
	}
	waitFor(t, m, j.ID, Done)
	<-done
	for p, want := range hub.files {
		got, err := os.ReadFile(filepath.Join(m.ModelsDir, "r", filepath.FromSlash(p)))
		skipped := strings.HasPrefix(p, "assets/") || strings.HasPrefix(p, ".")
		switch {
		case skipped && err == nil:
			t.Errorf("%s was downloaded", p)
		case !skipped && (err != nil || !bytes.Equal(got, want)):
			t.Errorf("%s: err = %v, %d bytes, want %d", p, err, len(got), len(want))
		}
	}
}

func TestDownloadEdge0GitBlobMismatch(t *testing.T) {
	hub := &fakeHub{
		files: map[string][]byte{
			"model.json":  []byte(`{"family":"Edge0"}`),
			"experts.bin": bytes.Repeat([]byte("e"), 512),
		},
		plain:  map[string]bool{"model.json": true},
		shaFor: map[string]string{"model.json": strings.Repeat("ab", 20)},
	}
	m, _ := newManager(t, hub)
	j, err := m.Add(context.Background(), "o/r", "", "r", "")
	if err != nil {
		t.Fatal(err)
	}
	got := waitFor(t, m, j.ID, Failed)
	if !strings.Contains(got.Error, "Git blob ID mismatch") {
		t.Errorf("error = %q", got.Error)
	}
	if _, err := os.Stat(filepath.Join(m.ModelsDir, "r")); err == nil {
		t.Error("a folder with a bad file was installed")
	}
}

// An idle manager lets publication and retry tests control each transfer
// without a background worker or timing-dependent filesystem mutations.
func idleManager(t *testing.T, hub *fakeHub) *Manager {
	t.Helper()
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	root := t.TempDir()
	m := &Manager{
		ModelsDir: filepath.Join(root, "models"), PoolsDir: filepath.Join(root, "pools"),
		StateFile: filepath.Join(root, "downloads.json"), HF: hf.New(srv.URL, ""),
		HTTP: srv.Client(), StallTimeout: 5 * time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), jobs: make(map[string]*Job),
	}
	if err := os.MkdirAll(m.ModelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDownloadVisionCompanions(t *testing.T) {
	inkling := models.StrataVisionFiles(models.StrataInkling)[0]
	for _, c := range []struct {
		name, variant, vision string
		files                 map[string][]byte
		dest                  map[string]string
	}{
		{
			"gguf", "Model-Q4_K_M", "mmproj/mmproj-F16.gguf",
			map[string][]byte{"Model-Q4_K_M.gguf": []byte("base"), "mmproj/mmproj-F16.gguf": []byte("vision"), "mmproj/mmproj-F32.gguf": []byte("other")},
			map[string]string{"Model-Q4_K_M.gguf": "Model-Q4_K_M.gguf", "mmproj/mmproj-F16.gguf": "mmproj-F16.gguf"},
		},
		{
			"split", "Model-Q4_K_M", "mmproj-F16.gguf",
			map[string][]byte{"Model-Q4_K_M-00001-of-00002.gguf": []byte("base1"), "Model-Q4_K_M-00002-of-00002.gguf": []byte("base2"), "mmproj-F16.gguf": []byte("vision")},
			map[string]string{"Model-Q4_K_M-00001-of-00002.gguf": "Model-Q4_K_M-00001-of-00002.gguf", "Model-Q4_K_M-00002-of-00002.gguf": "Model-Q4_K_M-00002-of-00002.gguf", "mmproj-F16.gguf": "mmproj-F16.gguf"},
		},
		{
			"mainline", "Model-Q4_K_M", "Mainline_Support/mmproj-F16.gguf_file",
			map[string][]byte{"Mainline_Support/Model-Q4_K_M.gguf_file": []byte("base"), "Mainline_Support/mmproj-F16.gguf_file": []byte("vision")},
			map[string]string{"Mainline_Support/Model-Q4_K_M.gguf_file": "Model-Q4_K_M.gguf", "Mainline_Support/mmproj-F16.gguf_file": "mmproj-F16.gguf"},
		},
		{
			"inkling", "Inkling-2-Mini-SQ-20", inkling,
			map[string][]byte{"Inkling-2-Mini-SQ-20.strata": []byte("base"), inkling: []byte("vision")},
			map[string]string{"Inkling-2-Mini-SQ-20.strata": "Inkling-2-Mini-SQ-20.strata", inkling: inkling},
		},
		{
			"qwen4", "Qwen4-35B-A3B-Balanced", "Qwen4-35B-A3B-Vision.strata",
			map[string][]byte{"Qwen4-35B-A3B-Balanced.strata": []byte("base"), "Qwen4-35B-A3B-Vision.strata": []byte("vision"), "Qwen4-35B-A3B-MTP.strata": []byte("mtp"), "Qwen4-35B-A3B-PLE-Q4.gguf": []byte("ple")},
			map[string]string{"Qwen4-35B-A3B-Balanced.strata": "Qwen4-35B-A3B-Balanced.strata", "Qwen4-35B-A3B-Vision.strata": "Qwen4-35B-A3B-Vision.strata", "Qwen4-35B-A3B-MTP.strata": "Qwen4-35B-A3B-MTP.strata", "Qwen4-35B-A3B-PLE-Q4.gguf": "Qwen4-35B-A3B-PLE-Q4.gguf"},
		},
	} {
		for _, corrupt := range []bool{false, true} {
			t.Run(c.name+"/corrupt="+fmt.Sprint(corrupt), func(t *testing.T) {
				hub := &fakeHub{files: c.files}
				if corrupt {
					hub.shaFor = map[string]string{c.vision: strings.Repeat("0", 64)}
				}
				m := idleManager(t, hub)
				alone := strings.TrimSuffix(filepath.Base(c.vision), filepath.Ext(c.vision))
				if _, err := m.Add(context.Background(), "o/r", rev, alone, ""); err == nil {
					t.Fatal("offered an image companion as a standalone model")
				}
				j, err := m.Add(context.Background(), "o/r", rev, c.variant, "")
				if err != nil {
					t.Fatal(err)
				}
				var total int64
				for p := range c.dest {
					total += int64(len(c.files[p]))
				}
				if j.BytesTotal != total || len(j.Files) != len(c.dest) {
					t.Fatalf("job = %+v", j)
				}
				err = m.fetchAll(context.Background(), &j)
				if corrupt {
					if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
						t.Fatalf("error = %v, want companion checksum refusal", err)
					}
					if _, err := os.Stat(filepath.Join(m.ModelsDir, j.Dir)); !os.IsNotExist(err) {
						t.Fatal("installed a model with an unverified companion")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for p, dest := range c.dest {
					got, err := os.ReadFile(filepath.Join(m.ModelsDir, j.Dir, dest))
					if err != nil || !bytes.Equal(got, c.files[p]) {
						t.Errorf("%s: content %q, error %v", dest, got, err)
					}
				}
			})
		}
	}
}

func installWithoutVision(t *testing.T, m *Manager) (string, []byte) {
	t.Helper()
	j, err := m.Add(context.Background(), "o/r", rev, "Model-Q4_K_M", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.fetchAll(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	m.setStatus(m.jobs[j.ID], Done, "")
	dir := filepath.Join(m.ModelsDir, j.Dir)
	source, err := os.ReadFile(filepath.Join(dir, ".sibyl-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, source
}

func TestAddVisionToInstalledModel(t *testing.T) {
	hub := &fakeHub{files: map[string][]byte{"Model-Q4_K_M.gguf": []byte("base")}}
	m := idleManager(t, hub)
	dir, source := installWithoutVision(t, m)
	// The old and new commits may differ, provided all base file sources
	// match. Keep the old revision in the installed provenance.
	source = bytes.Replace(source, []byte(rev), []byte(strings.Repeat("b", 40)), 1)
	if err := os.WriteFile(filepath.Join(dir, ".sibyl-source.json"), source, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "user-notes.txt"), []byte("keep"), 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(dir, "Model-Q4_K_M.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	hub.files["mmproj-F16.gguf"] = []byte("vision")
	j, err := m.Add(context.Background(), "o/r", rev, "Model-Q4_K_M", "")
	if err != nil {
		t.Fatal(err)
	}
	if !j.CompanionOnly || len(j.Files) != 1 || j.Files[0].Path != "mmproj-F16.gguf" || j.BytesTotal != 6 {
		t.Fatalf("job = %+v", j)
	}
	if err := m.fetchAll(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{
		"Model-Q4_K_M.gguf": []byte("base"), "mmproj-F16.gguf": []byte("vision"),
		"user-notes.txt": []byte("keep"), ".sibyl-source.json": source,
	} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: content %q, error %v", name, got, err)
		}
	}
	after, err := os.Stat(filepath.Join(dir, "Model-Q4_K_M.gguf"))
	if err != nil || !os.SameFile(before, after) {
		t.Errorf("base weights were replaced: %v", err)
	}
	m.setStatus(m.jobs[j.ID], Done, "")
	if _, err := m.Add(context.Background(), "o/r", rev, "Model-Q4_K_M", ""); err == nil {
		t.Error("accepted an already-installed companion")
	}
	// A process restart after publication can finish the saved job without
	// downloading or overwriting anything.
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	var resumed Job
	if err := json.Unmarshal(data, &resumed); err != nil {
		t.Fatal(err)
	}
	gets := hub.gets.Load()
	if err := m.fetchAll(context.Background(), &resumed); err != nil || hub.gets.Load() != gets {
		t.Errorf("resume after publication: %v", err)
	}
}

func TestAddVisionRefusesDifferentInstall(t *testing.T) {
	for _, kind := range []string{"unmanaged", "different repo", "different variant", "changed digest", "changed path", "missing base", "symlink base", "existing companion", "symlink directory"} {
		t.Run(kind, func(t *testing.T) {
			hub := &fakeHub{files: map[string][]byte{"Model-Q4_K_M.gguf": []byte("base")}}
			m := idleManager(t, hub)
			dir, source := installWithoutVision(t, m)
			hub.files["mmproj-F16.gguf"] = []byte("vision")
			sourcePath := filepath.Join(dir, ".sibyl-source.json")
			switch kind {
			case "unmanaged":
				if err := os.Remove(sourcePath); err != nil {
					t.Fatal(err)
				}
			case "different repo":
				source = bytes.Replace(source, []byte(`"o/r"`), []byte(`"o/other"`), 1)
			case "different variant":
				source = bytes.Replace(source, []byte(`"Model-Q4_K_M"`), []byte(`"Other"`), 1)
			case "changed digest":
				hub.files["Model-Q4_K_M.gguf"] = []byte("next")
			case "changed path":
				hub.files["Mainline_Support/Model-Q4_K_M.gguf_file"] = hub.files["Model-Q4_K_M.gguf"]
				delete(hub.files, "Model-Q4_K_M.gguf")
			case "missing base", "symlink base":
				if err := os.Remove(filepath.Join(dir, "Model-Q4_K_M.gguf")); err != nil {
					t.Fatal(err)
				}
				if kind == "symlink base" {
					if err := os.Symlink(sourcePath, filepath.Join(dir, "Model-Q4_K_M.gguf")); err != nil {
						t.Fatal(err)
					}
				}
			case "existing companion":
				if err := os.WriteFile(filepath.Join(dir, "mmproj-F16.gguf"), []byte("user"), 0o640); err != nil {
					t.Fatal(err)
				}
			case "symlink directory":
				moved := dir + "-real"
				if err := os.Rename(dir, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, dir); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "different repo" || kind == "different variant" {
				if err := os.WriteFile(sourcePath, source, 0o640); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.Add(context.Background(), "o/r", rev, "Model-Q4_K_M", ""); err == nil {
				t.Fatal("accepted an unsafe companion upgrade")
			}
		})
	}
}

func TestVisionUpgradeRechecksBeforePublicationAndRetries(t *testing.T) {
	for _, collision := range []bool{false, true} {
		t.Run(fmt.Sprint(collision), func(t *testing.T) {
			hub := &fakeHub{files: map[string][]byte{"Model-Q4_K_M.gguf": []byte("base")}}
			m := idleManager(t, hub)
			dir, source := installWithoutVision(t, m)
			hub.files["mmproj-F16.gguf"] = []byte("vision")
			j, err := m.Add(context.Background(), "o/r", rev, "Model-Q4_K_M", "")
			if err != nil {
				t.Fatal(err)
			}
			hub.onGet = func(string) {
				dest, data := filepath.Join(dir, ".sibyl-source.json"), []byte(`{"repo":"o/other"}`)
				if collision {
					dest, data = filepath.Join(dir, "mmproj-F16.gguf"), []byte("keep")
				}
				if err := os.WriteFile(dest, data, 0o640); err != nil {
					t.Error(err)
				}
			}
			if err := m.fetchAll(context.Background(), &j); err == nil {
				t.Fatal("published after installed model or destination changed")
			}
			if collision {
				if got, err := os.ReadFile(filepath.Join(dir, "mmproj-F16.gguf")); err != nil || string(got) != "keep" {
					t.Fatalf("overwrote user file: %q, %v", got, err)
				}
				return
			}
			if _, err := os.Lstat(filepath.Join(dir, "mmproj-F16.gguf")); !os.IsNotExist(err) {
				t.Fatal("published a companion for changed base provenance")
			}
			hub.onGet = nil
			if err := os.WriteFile(filepath.Join(dir, ".sibyl-source.json"), source, 0o640); err != nil {
				t.Fatal(err)
			}
			m.setStatus(m.jobs[j.ID], Failed, "changed base")
			if err := m.Retry(j.ID); err != nil {
				t.Fatal(err)
			}
			gets := hub.gets.Load()
			if err := m.fetchAll(context.Background(), m.jobs[j.ID]); err != nil {
				t.Fatal(err)
			}
			if hub.gets.Load() != gets {
				t.Error("retry downloaded the already-complete companion again")
			}
		})
	}
}

func TestStrataVisionUpgradeRejectsSymlinkedTokenizer(t *testing.T) {
	const variant = "Inkling-2-Mini-SQ-20"
	hub := &fakeHub{files: map[string][]byte{
		variant + ".strata":        []byte("base"),
		"tokenizer/tokenizer.json": []byte("{}"),
	}}
	m := idleManager(t, hub)
	j, err := m.Add(context.Background(), "o/r", rev, variant, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.fetchAll(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	m.setStatus(m.jobs[j.ID], Done, "")
	dir := filepath.Join(m.ModelsDir, j.Dir)
	tokenizer := filepath.Join(dir, "tokenizer")
	if err := os.Rename(tokenizer, tokenizer+"-real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tokenizer+"-real", tokenizer); err != nil {
		t.Fatal(err)
	}
	vision := models.StrataVisionFiles(models.StrataInkling)[0]
	hub.files[vision] = []byte("vision")
	if _, err := m.Add(context.Background(), "o/r", rev, variant, ""); err == nil {
		t.Fatal("followed a symlinked installed tokenizer folder")
	}
	if err := os.Remove(tokenizer); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tokenizer+"-real", tokenizer); err != nil {
		t.Fatal(err)
	}
	upgrade, err := m.Add(context.Background(), "o/r", rev, variant, "")
	if err != nil {
		t.Fatal(err)
	}
	if !upgrade.CompanionOnly || len(upgrade.Files) != 1 || upgrade.Files[0].Path != vision {
		t.Fatalf("upgrade = %+v", upgrade)
	}
	if err := m.fetchAll(context.Background(), &upgrade); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, vision)); err != nil || string(got) != "vision" {
		t.Errorf("vision = %q, %v", got, err)
	}
}
