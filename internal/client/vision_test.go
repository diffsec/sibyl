package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestVisionTransportAndAvailability(t *testing.T) {
	var saved models.Settings
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut {
			if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
				t.Error(err)
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`[{"id":"vl","size_bytes":8589934592,"vision_path":"mmproj.gguf","vision_bytes":1073741824,"settings":{"vision":false}}]`))
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, HTTP: srv.Client()}
	list, err := c.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := list[0]
	if !m.VisionAvailable() || m.InstalledBytes() != 9<<30 || m.VisionStatus() != "Image input off" {
		t.Fatalf("installed vision model: %+v, %s", m, m.VisionStatus())
	}
	m.Settings.Layout = "gpu:0"
	if _, err := c.SetModel(context.Background(), m.ID, m.Settings); err != nil {
		t.Fatal(err)
	}
	if saved.Vision == nil || *saved.Vision || saved.Layout != "gpu:0" {
		t.Fatalf("saving another setting lost explicit off: %+v", saved)
	}
	for _, tc := range []struct {
		name      string
		model     models.Model
		settings  models.Settings
		available bool
		status    string
	}{
		{"automatic", models.Model{VisionPath: "p"}, models.Settings{}, true, "on (automatic)"},
		{"strata", models.Model{Engine: models.EngineStrata, VisionPath: "p"}, models.Settings{}, true, "on (automatic)"},
		{"text", models.Model{}, models.Settings{}, false, "no matching companion"},
		{"embedding", models.Model{VisionPath: "p"}, models.Settings{Embedding: true}, false, "embedding"},
		{"drafter", models.Model{VisionPath: "p", Drafter: true}, models.Settings{}, false, "drafters"},
		{"other engine", models.Model{Engine: models.EngineEdge0, VisionPath: "p"}, models.Settings{}, false, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{Model: tc.model, Settings: tc.settings}
			if m.VisionAvailable() != tc.available || !strings.Contains(m.VisionStatus(), tc.status) {
				t.Errorf("availability %v, status %q", m.VisionAvailable(), m.VisionStatus())
			}
		})
	}
}
