package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/owui"
	"github.com/diffsec/sibyl/internal/router"
)

// OpenWebUI holds the Open WebUI integration state.
type OpenWebUI struct {
	Base string // http://open-webui:8080
	// URL is the OpenAI base URL of the router, which Open WebUI uses for
	// chat and embeddings: http://router:8080/v1.
	URL string
	// Key is the router key of the client "open-webui".
	Key string
	// OldURLs are earlier connection URLs that the sync replaces, such as
	// llama-swap's from before the router.
	OldURLs []string
	// syncMu runs one sync at a time. A later sync waits rather than
	// skipping, so the last configuration change always reaches Open WebUI.
	syncMu     sync.Mutex
	mu         sync.Mutex
	lastSync   string
	lastErr    string
	lastSyncAt time.Time
}

func (s *Server) owuiKeyFile() string { return filepath.Join(s.Paths.Config, "open-webui.key") }

func (s *Server) owuiClient() (*owui.Client, error) {
	key, err := os.ReadFile(s.owuiKeyFile())
	if err != nil {
		return nil, err
	}
	return owui.New(s.OpenWebUI.Base, strings.TrimSpace(string(key))), nil
}

// embeddingModel is the first installed model marked as an embedding model.
func (s *Server) embeddingModel() (string, error) {
	installed, err := s.scanModels()
	if err != nil {
		return "", err
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		return "", err
	}
	var ids []string
	for _, m := range installed {
		if settings[m.ID].Embedding {
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}

// SyncOpenWebUI points Open WebUI's model connection at the router, and its
// document embeddings at the embedding model, if an admin key is stored. It
// runs in the background after each configuration change. GET
// /integrations/open-webui reports the result.
func (s *Server) SyncOpenWebUI() { _ = s.syncOpenWebUI() }

// syncOpenWebUI syncs, records the result, and returns the error.
func (s *Server) syncOpenWebUI() error {
	if s.OpenWebUI == nil {
		return nil
	}
	o := s.OpenWebUI
	o.syncMu.Lock()
	defer o.syncMu.Unlock()

	result, err := s.syncOnce()
	o.mu.Lock()
	o.lastSync, o.lastSyncAt = result, time.Now().UTC()
	o.lastErr = ""
	if err != nil {
		o.lastErr = err.Error()
		s.Log.Warn("open webui sync", "err", err)
	}
	o.mu.Unlock()
	return err
}

// SyncOpenWebUIAtStart syncs once Open WebUI answers. At boot the System
// API often starts first, so it tries every interval, up to tries times.
func (s *Server) SyncOpenWebUIAtStart(ctx context.Context, interval time.Duration, tries int) {
	for i := 0; i < tries; i++ {
		if s.syncOpenWebUI() == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (s *Server) syncOnce() (string, error) {
	c, err := s.owuiClient()
	if errors.Is(err, os.ErrNotExist) {
		return "no key stored", nil
	}
	if err != nil {
		return "", err
	}
	o := s.OpenWebUI
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var notes []string
	if o.Key != "" {
		changed, err := c.SyncConnection(ctx, o.URL, o.Key, o.OldURLs...)
		if err != nil {
			return "", fmt.Errorf("set the model connection: %w", err)
		}
		if changed {
			s.Log.Info("open webui connection set", "url", o.URL)
			notes = append(notes, "connected to the router")
		}
	}
	vision, err := s.openWebUIVision()
	if err != nil {
		return "", err
	}
	if changed, err := c.SyncModelVision(ctx, vision); err != nil {
		return "", fmt.Errorf("set model vision capabilities: %w", err)
	} else if changed {
		notes = append(notes, "updated model vision capabilities")
	}
	model, err := s.embeddingModel()
	if err != nil {
		return "", err
	}
	if model == "" {
		return strings.Join(append(notes, "no embedding model installed"), "; "), nil
	}
	changed, err := c.Sync(ctx, model, o.URL, o.Key)
	if err != nil {
		return "", err
	}
	if changed {
		s.Log.Info("open webui embedding model set", "model", model)
		return strings.Join(append(notes, "set embedding model "+model), "; "), nil
	}
	return strings.Join(append(notes, "embedding model "+model+" already set"), "; "), nil
}

// openWebUIVision limits workspace updates to models with companions. Plain
// OpenAI models already receive capabilities from the router's model list.
func (s *Server) openWebUIVision() (map[string]bool, error) {
	installed, err := s.scanModels()
	if err != nil {
		return nil, err
	}
	companion := map[string]bool{}
	for _, m := range installed {
		if m.VisionPath != "" && !m.Voice() {
			companion[m.ID] = true
		}
	}
	if len(companion) == 0 {
		return nil, nil
	}
	cfg, err := router.LoadConfig(s.Paths.routerDir())
	if err != nil {
		return nil, err
	}
	all := cfg.ModelVision()
	out := map[string]bool{}
	for _, m := range cfg.Models {
		if companion[m.ID] {
			out[m.ID] = all[m.ID]
			for preset := range m.Presets {
				id := m.ID + ":" + preset
				out[id] = all[id]
			}
		}
	}
	for name, p := range cfg.Profiles.Profiles {
		relevant := companion[p.LocalModel] || p.PreferLoaded
		check := func(s string) {
			rt, err := router.ParseRoute(s, p.LocalModel, cfg.Providers)
			if err == nil && rt.Local() && companion[rt.Model] {
				relevant = true
			}
		}
		for _, rule := range p.Rules {
			check(rule.Route)
		}
		for _, route := range p.Fallback {
			check(route)
		}
		if relevant {
			id := "auto"
			if name != "auto" {
				id += ":" + name
			}
			out[id] = all[id]
		}
	}
	return out, nil
}

type owuiStatus struct {
	Configured bool   `json:"configured"`
	Desired    string `json:"embedding_model,omitempty"`
	LastSync   string `json:"last_sync,omitempty"`
	LastSyncAt string `json:"last_sync_at,omitempty"`
	Error      string `json:"error,omitempty"`
}

func (s *Server) getOpenWebUI(w http.ResponseWriter, _ *http.Request) {
	if s.OpenWebUI == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("the Open WebUI integration is not configured"))
		return
	}
	_, err := os.Stat(s.owuiKeyFile())
	st := owuiStatus{Configured: err == nil}
	st.Desired, _ = s.embeddingModel()
	o := s.OpenWebUI
	o.mu.Lock()
	st.LastSync, st.Error = o.lastSync, o.lastErr
	if !o.lastSyncAt.IsZero() {
		st.LastSyncAt = o.lastSyncAt.Format(time.RFC3339)
	}
	o.mu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) putOpenWebUI(w http.ResponseWriter, r *http.Request) {
	if s.OpenWebUI == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("the Open WebUI integration is not configured"))
		return
	}
	var req struct {
		APIKey string `json:"api_key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	key := strings.TrimSpace(req.APIKey)
	if key == "" || len(key) > 512 || strings.ContainsAny(key, " \t\r\n") {
		writeError(w, http.StatusBadRequest, errors.New("api_key: give the Open WebUI API key"))
		return
	}
	// Check the key before storing it: it must reach an admin-only endpoint.
	if _, err := owui.New(s.OpenWebUI.Base, key).Embedding(r.Context()); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	if err := hardware.WriteFileAtomic(s.owuiKeyFile(), []byte(key), 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.SyncOpenWebUI()
	s.getOpenWebUI(w, r)
}

func (s *Server) deleteOpenWebUI(w http.ResponseWriter, r *http.Request) {
	if err := os.Remove(s.owuiKeyFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.getOpenWebUI(w, r)
}

type connectRequest struct {
	// CreateAdmin creates the first Open WebUI account, on a fresh install.
	CreateAdmin bool   `json:"create_admin"`
	Name        string `json:"name"`
	Email       string `json:"email"`
	Password    string `json:"password"`
}

// connectOpenWebUI logs in to Open WebUI as an admin (or creates the first
// admin), turns on API keys, gets the admin's API key, and stores only the
// key. The password is used for this request only.
func (s *Server) connectOpenWebUI(w http.ResponseWriter, r *http.Request) {
	if s.OpenWebUI == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("the Open WebUI integration is not configured"))
		return
	}
	var req connectRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" || req.Password == "" || len(req.Password) > 256 {
		writeError(w, http.StatusBadRequest, errors.New("give the admin email and password"))
		return
	}
	if req.CreateAdmin && strings.TrimSpace(req.Name) == "" {
		req.Name = "Admin"
	}

	c := owui.New(s.OpenWebUI.Base, "")
	var token string
	var err error
	if req.CreateAdmin {
		token, err = c.SignUp(r.Context(), req.Name, req.Email, req.Password)
	} else {
		token, err = c.SignIn(r.Context(), req.Email, req.Password)
	}
	req.Password = ""
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	if _, err := c.EnableAPIKeys(r.Context(), token); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("turn on API keys: %w", err))
		return
	}
	key, err := c.APIKey(r.Context(), token)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("get API key: %w", err))
		return
	}
	if err := hardware.WriteFileAtomic(s.owuiKeyFile(), []byte(key), 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.SyncOpenWebUI()
	s.getOpenWebUI(w, r)
}
