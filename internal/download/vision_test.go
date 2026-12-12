package download

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestInstallManualProjector(t *testing.T) {
	const first = "Luna-Q4_K_M-00001-of-00002.gguf"
	const second = "Luna-Q4_K_M-00002-of-00002.gguf"
	hub := &fakeHub{files: map[string][]byte{
		"Q4/" + first: []byte("one"), "Q4/" + second: []byte("two"), "mmproj-F16.gguf": []byte("vision"),
	}}
	m := idleManager(t, hub)
	dir := filepath.Join(m.PoolsDir, "pool-2", "manual", "shared")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	put := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	put(first, "one")
	put(second, "bad") // same size, different digest
	put("Other.gguf", "unrelated")
	all, err := models.ScanAll(m.ModelsDir, m.PoolsDir)
	if err != nil || len(all) != 2 {
		t.Fatalf("models: %+v, %v", all, err)
	}
	model := all[0]
	j, err := m.AddVision(t.Context(), model, "o/r", "")
	if err != nil || j.BytesTotal != 6 || j.Pool != "pool-2" || j.Revision != rev || !j.CompanionOnly {
		t.Fatalf("queue: %+v, %v", j, err)
	}
	if _, err := m.AddVision(t.Context(), model, "o/r", rev); err == nil {
		t.Fatal("queued a duplicate install")
	}
	if err := m.fetchAll(t.Context(), &j); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") || hub.gets.Load() != 0 {
		t.Fatalf("expected refusal before any download, got %v, GETs %d", err, hub.gets.Load())
	}
	if got, err := os.ReadFile(filepath.Join(dir, second)); err != nil || string(got) != "bad" {
		t.Fatalf("altered original shard: %q, %v", got, err)
	}
	put(second, "two")
	// A restarted manager must remember the original folder, all the shards
	// and the pinned source, even without a .sibyl-source.json file.
	restarted := &Manager{ModelsDir: m.ModelsDir, PoolsDir: m.PoolsDir, StateFile: m.StateFile, Log: m.Log, HF: m.HF}
	if err := restarted.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, restarted, j.ID, Done)
	all, err = models.ScanAll(m.ModelsDir, m.PoolsDir)
	if err != nil || len(all) != 2 || all[0].ID != model.ID || all[0].VisionSize != 6 || all[1].VisionPath != "" || hub.gets.Load() != 1 {
		t.Fatalf("wrong attachment: %+v, GETs %d, %v", all, hub.gets.Load(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".sibyl-source.json")); !os.IsNotExist(err) {
		t.Fatal("claimed ownership of a manual installation")
	}
}

func TestInstallVisionRefusals(t *testing.T) {
	const name = "Inkling-2-Mini-SQ-20.strata"
	const companion = "Inkling-2-Mini-Vision-v2.strata"
	for _, scenario := range []string{"wrong variant", "existing", "changed", "symlink", "collision", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			hub := &fakeHub{files: map[string][]byte{name: []byte("base"), companion: []byte("vision")}}
			m := idleManager(t, hub)
			folder := filepath.Join(m.ModelsDir, "mine")
			if err := os.Mkdir(folder, 0o750); err != nil {
				t.Fatal(err)
			}
			base, dest := filepath.Join(folder, name), filepath.Join(folder, companion)
			if err := os.WriteFile(base, hub.files[name], 0o600); err != nil {
				t.Fatal(err)
			}
			list, err := models.Scan(m.ModelsDir)
			if err != nil || len(list) != 1 {
				t.Fatalf("models: %+v, %v", list, err)
			}
			switch scenario {
			case "wrong variant":
				delete(hub.files, name)
				hub.files["Inkling-2-Mini-SQ-22.strata"] = []byte("base")
			case "symlink":
				if err := os.Rename(folder, folder+"-real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(folder+"-real", folder); err != nil {
					t.Fatal(err)
				}
			case "existing":
				if err := os.WriteFile(dest, []byte("custom"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			j, err := m.AddVision(ctx, list[0], "o/r", rev)
			if scenario == "existing" || scenario == "wrong variant" || scenario == "symlink" {
				if err == nil || len(m.List()) > 0 {
					t.Fatalf("queued unsafe job: %+v", j)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			hub.onGet = func(string) {
				switch scenario {
				case "changed":
					if err := os.Rename(base, base+".old"); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(base, []byte("edit"), 0o600); err != nil {
						t.Error(err)
					}
				case "collision":
					if err := os.WriteFile(dest, []byte("custom"), 0o600); err != nil {
						t.Error(err)
					}
				}
			}
			if scenario == "cancel" {
				cancel()
			}
			if err := m.fetchAll(ctx, &j); err == nil {
				t.Fatal("expected installation to stop")
			}
			data, err := os.ReadFile(dest)
			if scenario == "collision" {
				if err != nil || string(data) != "custom" {
					t.Fatalf("changed an existing file: %q, %v", data, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("unexpected publication: %q, %v", data, err)
			}
		})
	}
}
