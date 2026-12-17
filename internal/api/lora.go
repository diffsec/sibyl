package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/llamaswap"
	"github.com/diffsec/sibyl/internal/models"
)

// loraError tells why the installed file adapter cannot load on model m,
// or returns nil. byID holds every installed model. llama-server refuses
// to load a model when one of its adapters fails llama.cpp's checks, so
// these checks run before a setting is saved and before every apply.
func (s *Server) loraError(m models.Model, adapter string, byID map[string]models.Model) error {
	if m.Engine != "" {
		return fmt.Errorf("the %s engine cannot load adapters", m.Engine)
	}
	if m.Part() {
		return errors.New("a drafter or an adapter cannot load adapters")
	}
	a, ok := byID[adapter]
	switch {
	case !ok:
		return errors.New("the adapter is not installed")
	case !a.Adapter:
		return errors.New("the file is not an adapter")
	case strings.ContainsAny(a.Path, " \t\n\"'\\,"):
		// llama-server splits the --lora value at commas.
		return errors.New("its path contains spaces, quotes, backslashes or commas")
	}
	mm, am := s.modelMeta(m), s.modelMeta(a)
	if mm == nil || am == nil {
		return errors.New("the header of the model or of the adapter cannot be read")
	}
	return mm.CheckLoRA(*am)
}

// usableLoRA returns the settings with only the adapters that can load,
// and an issue for each adapter that it drops. The generator and the
// router's model list both read the result, so the adapter IDs in
// llama-server and in the router stay the same.
func (s *Server) usableLoRA(installed []models.Model, settings map[string]models.Settings) (map[string]models.Settings, []llamaswap.Issue) {
	byID := make(map[string]models.Model, len(installed))
	for _, m := range installed {
		byID[m.ID] = m
	}
	out := maps.Clone(settings)
	var issues []llamaswap.Issue
	for _, id := range slices.Sorted(maps.Keys(settings)) {
		st := settings[id]
		m, ok := byID[id]
		if !ok || len(st.LoRA) == 0 {
			continue
		}
		var keep []models.LoRA
		for _, l := range st.LoRA {
			if err := s.loraError(m, l.Adapter, byID); err != nil {
				issues = append(issues, llamaswap.Issue{ID: id, Reason: fmt.Sprintf("lora %s: %v; the model runs without it", l.Adapter, err)})
				continue
			}
			keep = append(keep, l)
		}
		st.LoRA = keep
		out[id] = st
	}
	return out, issues
}

// adapterWeights is the GPU memory of a model's adapters.
func (s *Server) adapterWeights(list []models.LoRA, byID map[string]models.Model) int64 {
	var sum int64
	for _, l := range list {
		a, ok := byID[l.Adapter]
		if !ok {
			continue
		}
		w := a.Size
		if meta := s.modelMeta(a); meta != nil {
			w = meta.Weights(a.Size)
		}
		sum += w
	}
	return sum
}

// adapterTTL is how long an adapter search stays cached.
const adapterTTL = 6 * time.Hour

// adapterView is one adapter repository that the finder offers.
type adapterView struct {
	hf.Adapter
	// Match is "model" when the card names the model or the repository it
	// was converted from, and "base" for a model further up. An adapter
	// for the base model was trained on other weights, and the tensor
	// check refuses it when the shapes differ.
	Match string `json:"match"`
	// Installed is the ID of an installed adapter from this repository.
	Installed string `json:"installed,omitempty"`
}

type adaptersView struct {
	Model    string         `json:"model"`
	Source   string         `json:"source,omitempty"`
	Lineage  map[string]int `json:"lineage,omitempty"`
	Adapters []adapterView  `json:"adapters"`
	Searched time.Time      `json:"searched"`
}

// adapterCache keeps the last adapter search for each model.
type adapterCache struct {
	mu      sync.Mutex
	entries map[string]adaptersView
}

func (c *adapterCache) get(id string) (adaptersView, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.entries[id]
	return v, ok && time.Since(v.Searched) < adapterTTL
}

func (c *adapterCache) put(v adaptersView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]adaptersView{}
	}
	c.entries[v.Model] = v
}

// findAdapters searches Hugging Face for LoRA adapters of model m and of
// the models that it was made from.
func (s *Server) findAdapters(ctx context.Context, m models.Model, installed []models.Model) (adaptersView, error) {
	v := adaptersView{Model: m.ID, Adapters: []adapterView{}, Searched: time.Now()}
	var lineage map[string]int
	v.Source, lineage = s.lineage(ctx, m)
	v.Lineage = lineage
	byRepo := map[string]string{}
	for _, im := range installed {
		if !im.Adapter {
			continue
		}
		if r := s.sourceRepo(im); r != "" {
			if _, ok := byRepo[r]; !ok {
				byRepo[r] = im.ID
			}
		}
	}
	seen := map[string]bool{}
	for _, base := range slices.Sorted(maps.Keys(lineage)) {
		depth := lineage[base]
		found, err := s.HF.SearchAdapters(ctx, base, 30)
		if err != nil {
			return v, err
		}
		for _, a := range found {
			if seen[a.Repo] || a.Repo == v.Source {
				continue
			}
			seen[a.Repo] = true
			a.Depth = depth
			match := "base"
			if depth <= 1 {
				match = "model"
			}
			v.Adapters = append(v.Adapters, adapterView{Adapter: a, Match: match, Installed: byRepo[a.Repo]})
		}
	}
	slices.SortFunc(v.Adapters, func(a, b adapterView) int {
		return cmp.Or(cmp.Compare(a.Depth, b.Depth), cmp.Compare(b.Downloads, a.Downloads), cmp.Compare(a.Repo, b.Repo))
	})
	return v, nil
}

// getAdapters lists the LoRA adapters on Hugging Face for one model. A
// cached search is reused for adapterTTL, unless ?refresh=1.
func (s *Server) getAdapters(w http.ResponseWriter, r *http.Request) {
	if s.HF == nil {
		writeError(w, http.StatusServiceUnavailable, errString("no Hugging Face client"))
		return
	}
	id := r.PathValue("id")
	installed, err := s.scanModels()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	i := slices.IndexFunc(installed, func(m models.Model) bool { return m.ID == id })
	switch {
	case i < 0:
		writeError(w, http.StatusNotFound, errString("model is not installed"))
		return
	case installed[i].Part():
		writeError(w, http.StatusUnprocessableEntity, errString("the model is a drafter or an adapter"))
		return
	case installed[i].Engine != "":
		writeError(w, http.StatusUnprocessableEntity, fmt.Errorf("the %s engine cannot load adapters", installed[i].Engine))
		return
	}
	if v, ok := s.adapters.get(id); ok && r.URL.Query().Get("refresh") != "1" {
		writeJSON(w, http.StatusOK, v)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), drafterSearchTimeout)
	defer cancel()
	v, err := s.findAdapters(ctx, installed[i], installed)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	s.adapters.put(v)
	writeJSON(w, http.StatusOK, v)
}
