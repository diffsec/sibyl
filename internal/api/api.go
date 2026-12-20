// Package api is the Sibyl System API. Caddy serves it under /system on port 8443.
package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/diffsec/sibyl/internal/download"
	"github.com/diffsec/sibyl/internal/gpu"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/hostctl"
	"github.com/diffsec/sibyl/internal/llamaswap"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/ollama"
	"github.com/diffsec/sibyl/internal/stacks"
)

// Paths are the directories that the API reads and writes, as seen inside its container.
type Paths struct {
	Config    string // hardware.yaml, models.yaml, llama-swap/config.yaml
	Models    string // GGUF files
	Pools     string // one directory per model pool, such as pool-1
	DropIn    string // llama-swap.container.d in the sibyl user's Quadlet directory
	SysfsRoot string // normally /sys
	MemInfo   string // normally /proc/meminfo
}

func (p Paths) hardwareFile() string  { return filepath.Join(p.Config, "hardware.yaml") }
func (p Paths) settingsFile() string  { return filepath.Join(p.Config, "models.yaml") }
func (p Paths) llamaSwapFile() string { return filepath.Join(p.Config, "llama-swap", "config.yaml") }
func (p Paths) dropInFile() string    { return filepath.Join(p.DropIn, "backend.conf") }

// Server holds the API state.
type Server struct {
	Paths     Paths
	Host      *hostctl.Client
	HostAgent *hostctl.HostClient // privileged host actions, nil if not configured
	HostWait  time.Duration       // 0 means 45 seconds
	Token     string
	Registry  string
	ImageTag  string
	// Variant is the host image's GPU variant. It decides the backends.
	Variant   hardware.Variant
	Version   string
	Log       *slog.Logger
	HF        *hf.Client
	Downloads *download.Manager
	Ollama    *ollama.Shim
	OpenWebUI *OpenWebUI
	Arcane    *Arcane
	Catalog   *Catalog
	// GitHubBase is https://github.com, or a test server.
	GitHubBase string
	// RouterURL is the model router, such as http://router:8080.
	RouterURL string
	// LlamaSwapURL is llama-swap, such as http://llama-swap:8080. Drafter
	// tests send their requests there, past the router.
	LlamaSwapURL string
	// ProviderHTTP checks provider keys. Nil means a default client.
	ProviderHTTP *http.Client

	// mu serializes every change to the configuration files.
	mu sync.Mutex

	metaMu    sync.Mutex
	metaCache map[string]cachedMeta
	// drafters caches the drafter searches on Hugging Face, and adapters
	// the LoRA adapter searches.
	drafters     drafterCache
	adapters     adapterCache
	drafterTests drafterTests
	measures     measureJobs
	loads        loads
	optimize     optimizeRuns
	// tunePoll is how often the optimizer reads the host agent's status.
	// Tests shorten it.
	tunePoll time.Duration
	// reloadWait is how long a drafter test waits for llama-swap to read
	// a new configuration. Tests shorten it.
	reloadWait time.Duration
}

// cachedMeta is a model's GGUF metadata, valid while the file keeps its
// size and modification time.
type cachedMeta struct {
	size int64
	mod  time.Time
	meta *models.Meta
	kind string // of a projector: models.ProjectorKind
}

// modelMeta reads the GGUF metadata of a model's first file, or returns nil
// when the header cannot be read.
func (s *Server) modelMeta(m models.Model) *models.Meta {
	if m.Engine != "" {
		return nil // not a GGUF model: its path is a folder
	}
	path := filepath.Join(m.Root(s.Paths.Models, s.Paths.Pools), m.Path)
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if c, ok := s.metaCache[path]; ok && c.size == fi.Size() && c.mod.Equal(fi.ModTime()) {
		return c.meta
	}
	var meta *models.Meta
	if mt, err := models.ReadMeta(path); err == nil {
		meta = &mt
	} else {
		s.Log.Warn("read model metadata", "model", m.ID, "err", err)
	}
	if s.metaCache == nil {
		s.metaCache = map[string]cachedMeta{}
	}
	s.metaCache[path] = cachedMeta{size: fi.Size(), mod: fi.ModTime(), meta: meta}
	return meta
}

// projectorKind reads the kind of voice model that a GGUF model's projector
// makes, or "" for a model with no projector or an image projector.
func (s *Server) projectorKind(m models.Model) string {
	if m.Engine != "" || m.VisionPath == "" {
		return ""
	}
	path := filepath.Join(m.Root(s.Paths.Models, s.Paths.Pools), m.VisionPath)
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if c, ok := s.metaCache[path]; ok && c.size == fi.Size() && c.mod.Equal(fi.ModTime()) {
		return c.kind
	}
	kind, err := models.ProjectorKind(path)
	if err != nil {
		s.Log.Warn("read projector metadata", "model", m.ID, "err", err)
	}
	if s.metaCache == nil {
		s.metaCache = map[string]cachedMeta{}
	}
	s.metaCache[path] = cachedMeta{size: fi.Size(), mod: fi.ModTime(), kind: kind}
	return kind
}

// scanModels lists the installed models and marks the drafters and the
// adapters, which llama-swap, the router and the Ollama list do not serve,
// and the speech and transcription models.
func (s *Server) scanModels() ([]models.Model, error) {
	installed, err := models.ScanAll(s.Paths.Models, s.Paths.Pools)
	if err != nil {
		return nil, err
	}
	for i, m := range installed {
		installed[i].Kind = s.projectorKind(m)
		meta := s.modelMeta(m)
		if meta == nil {
			continue
		}
		installed[i].Drafter = meta.DraftOnly()
		installed[i].Adapter = meta.IsAdapter()
	}
	return installed, nil
}

// Handler returns the HTTP routes. Every route except /health needs the bearer token.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	auth := http.NewServeMux()
	auth.HandleFunc("GET /status", s.getStatus)
	auth.HandleFunc("GET /gpus", s.getGPUs)
	auth.HandleFunc("GET /hardware", s.getHardware)
	auth.HandleFunc("PUT /hardware", s.putHardware)
	auth.HandleFunc("GET /models", s.getModels)
	auth.HandleFunc("PUT /models/{id}", s.putModel)
	auth.HandleFunc("DELETE /models/{id}", s.deleteModel)
	auth.HandleFunc("POST /models/{id}/benchmark", s.startBenchmark)
	auth.HandleFunc("GET /models/{id}/benchmark", s.getBenchmark)
	auth.HandleFunc("POST /models/{id}/optimize", s.startOptimize)
	auth.HandleFunc("GET /models/{id}/optimize", s.getOptimize)
	auth.HandleFunc("DELETE /models/{id}/optimize", s.cancelOptimize)
	auth.HandleFunc("POST /models/{id}/optimize/apply", s.applyOptimize)
	auth.HandleFunc("GET /models/{id}/drafters", s.getDrafters)
	auth.HandleFunc("GET /models/{id}/adapters", s.getAdapters)
	auth.HandleFunc("POST /models/{id}/load", s.loadModel)
	auth.HandleFunc("POST /models/{id}/unload", s.unloadModel)
	auth.HandleFunc("GET /running", s.getRunning)
	auth.HandleFunc("POST /models/{id}/drafter-test", s.startDrafterTest)
	auth.HandleFunc("GET /models/{id}/drafter-test", s.getDrafterTest)
	auth.HandleFunc("POST /models/{id}/measure", s.startMeasure)
	auth.HandleFunc("GET /models/{id}/measure", s.getMeasure)
	auth.HandleFunc("GET /stacks", s.getStacks)
	auth.HandleFunc("PUT /stacks/{name}", s.putStack)
	auth.HandleFunc("DELETE /stacks/{name}", s.deleteStack)
	auth.HandleFunc("POST /stacks/{name}/load", s.loadStack)
	auth.HandleFunc("POST /stacks/{name}/fit", s.fitStackPreview)
	auth.HandleFunc("GET /voices", s.getVoices)
	auth.HandleFunc("PUT /voices/{name}", s.putVoice)
	auth.HandleFunc("DELETE /voices/{name}", s.deleteVoice)
	auth.HandleFunc("POST /apply", s.postApply)
	auth.HandleFunc("GET /services", s.getServices)
	auth.HandleFunc("GET /integrations/open-webui", s.getOpenWebUI)
	auth.HandleFunc("PUT /integrations/open-webui", s.putOpenWebUI)
	auth.HandleFunc("DELETE /integrations/open-webui", s.deleteOpenWebUI)
	auth.HandleFunc("POST /integrations/open-webui/connect", s.connectOpenWebUI)
	auth.HandleFunc("POST /services/{name}/restart", s.restartService)
	auth.HandleFunc("GET /host", s.getHost)
	auth.HandleFunc("GET /host/requests/{id}", s.getHostRequest)
	auth.HandleFunc("PUT /host/hostname", s.putHostname)
	auth.HandleFunc("PUT /host/network/{iface}", s.putNetwork)
	auth.HandleFunc("POST /host/network/confirm", s.confirmNetwork)
	auth.HandleFunc("POST /host/update/check", s.postUpdateCheck)
	auth.HandleFunc("POST /host/update/apply", s.postUpdateApply)
	auth.HandleFunc("POST /host/reboot", s.postReboot)
	auth.HandleFunc("PUT /host/update/window", s.putUpdateWindow)
	auth.HandleFunc("POST /host/tailscale", s.postTailscale)
	auth.HandleFunc("DELETE /host/tailscale", s.deleteTailscale)
	auth.HandleFunc("PUT /host/users/{name}", s.putUser)
	auth.HandleFunc("DELETE /host/users/{name}", s.deleteUser)
	auth.HandleFunc("GET /pools", s.getPools)
	auth.HandleFunc("POST /pools", s.createPool)
	auth.HandleFunc("DELETE /pools/{name}", s.detachPool)
	auth.HandleFunc("GET /integrations/huggingface", s.getHuggingFace)
	auth.HandleFunc("PUT /integrations/huggingface", s.putHuggingFace)
	auth.HandleFunc("DELETE /integrations/huggingface", s.deleteHuggingFace)
	auth.HandleFunc("GET /hf/search", s.hfSearch)
	auth.HandleFunc("GET /hf/repos/{owner}/{name}", s.hfRepo)
	auth.HandleFunc("GET /downloads", s.listDownloads)
	auth.HandleFunc("POST /downloads", s.addDownload)
	auth.HandleFunc("GET /downloads/{id}", s.getDownload)
	auth.HandleFunc("DELETE /downloads/{id}", s.cancelDownload)
	auth.HandleFunc("POST /downloads/{id}/retry", s.retryDownload)
	auth.HandleFunc("GET /integrations/arcane", s.getArcane)
	auth.HandleFunc("GET /router", s.getRouter)
	auth.HandleFunc("POST /router/clients", s.postRouterClient)
	auth.HandleFunc("PUT /router/clients/{name}", s.putRouterClient)
	auth.HandleFunc("POST /router/clients/{name}/key", s.postRouterClientKey)
	auth.HandleFunc("DELETE /router/clients/{name}", s.deleteRouterClient)
	auth.HandleFunc("PUT /router/providers/{name}", s.putRouterProvider)
	auth.HandleFunc("DELETE /router/providers/{name}", s.deleteRouterProvider)
	auth.HandleFunc("PUT /router/profiles", s.putRouterProfiles)
	auth.HandleFunc("POST /router/explain", s.postRouterExplain)
	auth.HandleFunc("POST /router/classify", s.postRouterClassify)
	auth.HandleFunc("GET /router/examples", s.getRouterExamples)
	auth.HandleFunc("PUT /router/examples", s.putRouterExamples)
	auth.HandleFunc("GET /router/stats", s.getRouterStats)
	auth.HandleFunc("GET /router/calibration", s.getRouterCalibration)
	auth.HandleFunc("DELETE /router/calibration", s.deleteRouterCalibration)
	auth.HandleFunc("POST /router/calibration/apply", s.postRouterCalibrationApply)
	auth.HandleFunc("GET /router/catalog", s.getCatalog)
	auth.HandleFunc("GET /router/catalog/{id}", s.getCatalogProvider)
	auth.HandleFunc("POST /router/catalog/refresh", s.postCatalogRefresh)
	// The Ollama shim is for inference clients, so it takes router client
	// keys, not the System API key. The router checks them.
	if s.Ollama != nil {
		s.Ollama.Register(mux)
	}
	mux.Handle("/", s.requireToken(auth))
	return mux
}

func (s *Server) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || s.Token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
			writeError(w, http.StatusUnauthorized, errors.New("missing or invalid API key"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) getStatus(w http.ResponseWriter, _ *http.Request) {
	gpus, gerr := gpu.Detect(s.Paths.SysfsRoot)
	st, serr := s.Host.Status()
	hw, herr := hardware.Load(s.Paths.hardwareFile(), s.Variant, gpus)
	resp := map[string]any{
		"version":   s.Version,
		"image_tag": s.ImageTag,
		"variant":   s.Variant,
		"backends":  hardware.Backends(s.Variant),
		"gpus":      len(gpus),
		"hardware":  hw,
		"services":  st,
	}
	var errs []string
	for _, e := range []error{gerr, serr, herr} {
		if e != nil {
			errs = append(errs, e.Error())
		}
	}
	if len(errs) > 0 {
		resp["errors"] = errs
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) getGPUs(w http.ResponseWriter, _ *http.Request) {
	gpus, err := gpu.Detect(s.Paths.SysfsRoot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, gpus)
}

func (s *Server) getHardware(w http.ResponseWriter, _ *http.Request) {
	hw, err := s.hardware()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, hw)
}

func (s *Server) putHardware(w http.ResponseWriter, r *http.Request) {
	var hw hardware.Config
	if err := readJSON(r, &hw); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	gpus, err := gpu.Detect(s.Paths.SysfsRoot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := hw.Validate(s.Variant, gpus); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := hardware.Save(s.Paths.hardwareFile(), hw); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.respondApply(w)
}

type modelView struct {
	models.Model
	Settings models.Settings `json:"settings"`
	Vision   bool            `json:"vision"`
	// Fit is the context size and KV cache types that the model runs
	// with, which Sibyl chooses where the settings leave them open.
	Fit       *models.Fit `json:"fit,omitempty"`
	Benchmark *Benchmark  `json:"benchmark,omitempty"`
	// Optimize is the model's last optimizer run.
	Optimize *OptimizeState `json:"optimize,omitempty"`
	// Drafters is the number of drafters on Hugging Face for the model,
	// from the last search. It is missing until a search finishes.
	Drafters *int `json:"drafters,omitempty"`
	// Meta is what the model file says about its context, for the context
	// size and memory estimate. It is missing when the header is unreadable.
	Meta *models.Meta `json:"meta,omitempty"`
	// Measured is the last measurement of the model's VRAM, if one ran.
	Measured *Measurement `json:"measured,omitempty"`
}

func (s *Server) getModels(w http.ResponseWriter, _ *http.Request) {
	installed, err := s.scanModels()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	hw, _ := s.hardware()
	gpus, _ := gpu.Detect(s.Paths.SysfsRoot)
	_, fits, _ := s.effectiveAll(installed, settings, hw, gpus)
	out := make([]modelView, len(installed))
	for i, m := range installed {
		st := settings[m.ID]
		out[i] = modelView{Model: m, Settings: st, Vision: m.VisionEnabled(st), Meta: s.modelMeta(m), Fit: fits[m.ID], Measured: s.readMeasurement(m.ID)}
		if b, ok := s.readBenchmark(m.ID); ok {
			out[i].Benchmark = &b
		}
		if o, ok := s.readOptimize(m.ID); ok {
			out[i].Optimize = &o
		}
		if v, ok := s.drafters.get(m.ID); ok {
			n := len(v.Drafters)
			out[i].Drafters = &n
		}
	}
	s.warmDrafters(installed, settings)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) putModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var set models.Settings
	if err := readJSON(r, &set); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if code, err := s.setModel(id, set); err != nil {
		writeError(w, code, err)
		return
	}
	s.respondApply(w)
}

// setModel checks a model's settings and saves them. The caller holds s.mu.
// It returns the HTTP status for an error.
func (s *Server) setModel(id string, set models.Settings) (int, error) {
	m, err := s.findModel(id)
	if err != nil {
		return http.StatusNotFound, err
	}
	// An adapter loads inside the llama-server of the model that lists
	// it, so it has no settings of its own.
	if m.Adapter {
		return http.StatusUnprocessableEntity, errors.New("an adapter has no settings of its own; add it to the lora list of the model that loads it")
	}
	// The Edge0 and Strata engines have no embedding mode, and the
	// generator would leave the model out.
	if m.Engine != "" && set.Embedding {
		return http.StatusUnprocessableEntity, fmt.Errorf("embedding: a model of the %s engine cannot be an embedding model", m.Engine)
	}
	if m.Voice() && set.Embedding {
		return http.StatusUnprocessableEntity, fmt.Errorf("embedding: a %s model cannot be an embedding model", m.Kind)
	}
	if set.Vision != nil && *set.Vision && !m.VisionEnabled(set) {
		return http.StatusUnprocessableEntity, errors.New("vision: image input requires a chat model with a matching vision file")
	}
	// The MoE settings must suit the model file, or the model does not
	// load, or it loads and gives wrong output.
	meta := s.modelMeta(m)
	if meta != nil {
		if err := meta.CheckMoE(set.MoE); err != nil {
			return http.StatusUnprocessableEntity, err
		}
	}
	// The variable and the values differ by model family, so the setting
	// must match what this model's chat template reads.
	if set.Reasoning != nil && meta != nil {
		if err := set.Reasoning.CheckAgainst(meta.Reasoning); err != nil {
			return http.StatusUnprocessableEntity, err
		}
	}
	if d := set.Speculative.DraftModel; d != "" {
		if d == id {
			return http.StatusUnprocessableEntity, errors.New("speculative.draft_model: a model cannot be its own draft model")
		}
		dm, err := s.findModel(d)
		if err != nil {
			return http.StatusUnprocessableEntity, fmt.Errorf("speculative.draft_model: %w", err)
		}
		if dm.Adapter {
			return http.StatusUnprocessableEntity, fmt.Errorf("speculative.draft_model: %s is a LoRA adapter, not a model; add it under lora", d)
		}
	}
	hw, err := s.hardware()
	if err != nil {
		return http.StatusInternalServerError, err
	}
	if err := set.Validate(len(hw.GPUs)); err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if err := m.CheckStrataContext(set.CtxSize); err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if err := m.CheckStrataKV(set.StrataKV); err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if err := m.CheckStrataPrefill(set.StrataPrefill, set.StrataDynamicPrefill); err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if err := m.CheckSlots(set.Parallel); err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if err := m.CheckSampling(set.EffectiveSampling(meta)); err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if code, err := checkModelBackend(m, set, hw); err != nil {
		return code, err
	}
	if len(set.LoRA) > 0 {
		installed, err := s.scanModels()
		if err != nil {
			return http.StatusInternalServerError, err
		}
		byID := make(map[string]models.Model, len(installed))
		for _, o := range installed {
			byID[o.ID] = o
		}
		for _, l := range set.LoRA {
			if err := s.loraError(m, l.Adapter, byID); err != nil {
				return http.StatusUnprocessableEntity, fmt.Errorf("lora %s: %w", l.Adapter, err)
			}
		}
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		return http.StatusInternalServerError, err
	}
	settings[id] = set
	if err := models.SaveSettings(s.Paths.settingsFile(), settings); err != nil {
		return http.StatusInternalServerError, err
	}
	return http.StatusOK, nil
}

func (s *Server) deleteModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.findModel(id)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	if f, err := stacks.Load(s.Paths.stacksFile()); err == nil {
		if used := f.Uses(id); len(used) > 0 {
			writeError(w, http.StatusConflict, fmt.Errorf("stack %s uses this model: change or delete the stack first", strings.Join(used, ", ")))
			return
		}
	}
	if err := removeModelFiles(m.Root(s.Paths.Models, s.Paths.Pools), m); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err == nil {
		delete(settings, id)
		err = models.SaveSettings(s.Paths.settingsFile(), settings)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.respondApply(w)
}

func (s *Server) postApply(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.respondApply(w)
}

func (s *Server) getServices(w http.ResponseWriter, _ *http.Request) {
	st, err := s.Host.Status()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) restartService(w http.ResponseWriter, r *http.Request) {
	if err := s.Host.Request(hostctl.Restart, r.PathValue("name")); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
}

// ApplyResult reports what an apply changed.
type ApplyResult struct {
	Models         int               `json:"models"`
	Issues         []llamaswap.Issue `json:"issues,omitempty"`
	ConfigChanged  bool              `json:"config_changed"`
	BackendChanged bool              `json:"backend_changed"`
}

// Apply regenerates the llama-swap config and the backend drop-in. llama-swap
// reloads its config on its own. A changed drop-in needs a daemon-reload and a
// restart, which the host agent does. The caller must hold s.mu.
func (s *Server) Apply() (ApplyResult, error) {
	hw, err := s.hardware()
	if err != nil {
		return ApplyResult{}, err
	}
	installed, err := s.scanModels()
	if err != nil {
		return ApplyResult{}, err
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		return ApplyResult{}, err
	}

	gpus, _ := gpu.Detect(s.Paths.SysfsRoot)
	eff, _, loraIssues := s.effectiveAll(installed, settings, hw, gpus)
	// A broken stacks.yaml leaves the stacks out. The models still run.
	stackFile, err := stacks.Load(s.Paths.stacksFile())
	if err != nil {
		s.Log.Warn("read stacks.yaml", "err", err)
		stackFile = stacks.File{Stacks: map[string]stacks.Stack{}}
	}
	usable, _ := s.usableLoRA(installed, settings)
	_, resident := s.embeddingResident(installed, usable, hw, gpus)
	fits := s.fitStacks(stackFile, installed, usable, eff, hw, gpus, resident)
	plans, stackIssues := stackPlans(fits)
	cfg, issues := llamaswap.GenerateStacks(hw, installed, eff, plans)
	issues = append(append(loraIssues, stackIssues...), issues...)
	body, err := llamaswap.Marshal(cfg)
	if err != nil {
		return ApplyResult{}, err
	}
	served := map[string]bool{}
	for id := range cfg.Models {
		served[id] = true
	}
	// The router reads each model's context size from models.json. A
	// failure here does not stop llama-swap from getting its config.
	if err := s.writeRouterModels(installed, eff, served); err != nil {
		s.Log.Warn("write the router's model list", "err", err)
	}
	if err := s.writeRouterStacks(fits, served); err != nil {
		s.Log.Warn("write the router's stack list", "err", err)
	}

	// llama-swap reloads on any change to the file's size or modification
	// time, and a reload unloads the running models. Write only on a change.
	res := ApplyResult{Models: len(cfg.Models), Issues: issues}
	if cur, err := os.ReadFile(s.Paths.llamaSwapFile()); err != nil || !bytes.Equal(cur, body) {
		if err := hardware.WriteFileAtomic(s.Paths.llamaSwapFile(), body, 0o640); err != nil {
			return ApplyResult{}, err
		}
		res.ConfigChanged = true
	}

	dropIn := []byte(llamaswap.DropIn(s.Variant, hw, s.Registry, s.ImageTag))
	old, err := os.ReadFile(s.Paths.dropInFile())
	if errors.Is(err, os.ErrNotExist) {
		// No override yet, so the image default is in effect. It matches the
		// drop-in for the default hardware with no GPU known (see
		// TestImageDefaultDropIn), so a first boot with no hardware.yaml does
		// not restart llama-swap in the middle of its first image pull. On a
		// GPU that the HIP image does not support, the default is Vulkan, and
		// the drop-in changes once.
		old, err = []byte(llamaswap.DropIn(s.Variant, hardware.Default(s.Variant, nil), s.Registry, s.ImageTag)), nil
	}
	if err != nil {
		return res, err
	}
	if !bytes.Equal(old, dropIn) {
		if err := hardware.WriteFileAtomic(s.Paths.dropInFile(), dropIn, 0o644); err != nil {
			return res, err
		}
		res.BackendChanged = true
		if err := s.Host.Request(hostctl.Reload, ""); err != nil {
			return res, err
		}
		if err := s.Host.Request(hostctl.Restart, "llama-swap"); err != nil {
			return res, err
		}
	}
	for _, is := range issues {
		s.Log.Warn("model issue", "id", is.ID, "reason", is.Reason, "skipped", is.Skipped)
	}
	return res, nil
}

func (s *Server) respondApply(w http.ResponseWriter) {
	res, err := s.Apply()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("apply: %w", err))
		return
	}
	go s.SyncOpenWebUI()
	writeJSON(w, http.StatusOK, res)
}

// effectiveAll returns the settings that each model runs with: the
// automatic context fit and the preset's sampling, under the owner's own
// values. The result is not saved: models.yaml keeps only what the owner
// chose.
//
// Embedding models stay loaded next to every chat model, so their memory is
// reserved on their GPUs first, and a chat model fits in what is left.
//
// A voice model gets a small fixed context and no fit. It runs in place of
// the chat models on its GPU, as a pinned chat model does.
//
// An adapter that cannot load is left out of the effective settings, and
// the issues say why.
func (s *Server) effectiveAll(installed []models.Model, settings map[string]models.Settings, hw hardware.Config,
	gpus []gpu.GPU) (map[string]models.Settings, map[string]*models.Fit, []llamaswap.Issue) {
	settings, issues := s.usableLoRA(installed, settings)
	eff, resident := s.embeddingResident(installed, settings, hw, gpus)
	fits := map[string]*models.Fit{}
	byID := make(map[string]models.Model, len(installed))
	for _, m := range installed {
		byID[m.ID] = m
	}
	for _, m := range installed {
		if settings[m.ID].Embedding || m.Part() {
			continue
		}
		if m.Voice() {
			st := settings[m.ID]
			if st.CtxSize == 0 {
				st.CtxSize = models.VoiceContext(m.Kind)
			}
			eff[m.ID] = st
			continue
		}
		var draft int64
		if d, ok := byID[settings[m.ID].Speculative.DraftModel]; ok && d.ID != m.ID {
			draft = d.Size
			if meta := s.modelMeta(d); meta != nil {
				draft = meta.VRAMWeights(d.Size, models.MoE{})
			}
		}
		adapters := s.adapterWeights(settings[m.ID].LoRA, byID)
		st, fit := s.effective(m, settings[m.ID], hw, gpus, resident, draft, adapters)
		eff[m.ID] = st
		if fit != nil {
			fits[m.ID] = fit
		}
	}
	return eff, fits, issues
}

// embeddingResident returns the effective settings of the embedding
// models, and the memory that they keep on each GPU, by detected GPU
// index. Embedding models stay loaded next to every chat model and stack.
func (s *Server) embeddingResident(installed []models.Model, settings map[string]models.Settings, hw hardware.Config,
	gpus []gpu.GPU) (map[string]models.Settings, map[int]int64) {
	eff := make(map[string]models.Settings, len(installed))
	resident := map[int]int64{}
	for _, m := range installed {
		st := settings[m.ID]
		if !st.Embedding {
			continue
		}
		meta := s.modelMeta(m)
		weights := m.Size
		if meta != nil {
			weights = meta.VRAMWeights(m.Size, st.MoE)
			if st.CtxSize == 0 && meta.ContextLength > 0 {
				st.CtxSize = min(meta.ContextLength, models.EmbeddingContext)
			}
		}
		eff[m.ID] = st
		used := hardware.ModelGPUs(st.Layout, true, hw, gpus)
		if len(used) == 0 {
			continue
		}
		total := weights
		if meta != nil {
			total += meta.ContextBytes(st.CtxSize, st.KVCache.TypeK, st.KVCache.TypeV, st.UBatch)
		}
		for _, g := range used {
			resident[g.Index] += total / int64(len(used))
		}
	}
	return eff, resident
}

// effective returns the settings that a chat model runs with. resident is
// the memory that the embedding models keep on each GPU, draft the GPU
// weights of the model's draft model, and adapters the GPU weights of its
// LoRA adapters.
func (s *Server) effective(m models.Model, st models.Settings, hw hardware.Config, gpus []gpu.GPU,
	resident map[int]int64, draft, adapters int64) (models.Settings, *models.Fit) {
	meta := s.modelMeta(m)
	st.Sampling = st.EffectiveSampling(meta)
	if meta == nil {
		return st, nil
	}
	used := hardware.ModelGPUs(st.Layout, false, hw, gpus)
	var reserved int64
	sizes, held := make([]int64, len(used)), make([]int64, len(used))
	for i, g := range used {
		reserved += resident[g.Index]
		sizes[i], held[i] = int64(g.VRAMTotal), resident[g.Index]
	}
	vram := hardware.VRAM(used)
	vision := m.VisionWeights(st)
	// A fixed split puts each layer where the memory is, whatever loads
	// first. llama.cpp splits by the free memory at load time otherwise.
	// On the test host, the DFlash2 drafter put most of its weights on the
	// first GPU and most of its compute buffer on the last, so those GPUs
	// get fewer of the model's layers.
	if len(used) > 1 && len(st.TensorSplit) == 0 && vram > 0 {
		// llama.cpp loads the projector on the first selected device.
		held[0] += vision
		if draft > 0 {
			held[0] += draft
			held[len(held)-1] += models.DraftOverhead
		}
		st.TensorSplit = models.SplitFor(sizes, held)
	}
	fit := meta.FitContext(models.FitInput{
		Mode: st.Fit, Weights: meta.VRAMWeights(m.Size, st.MoE) + vision, VRAM: vram, Reserved: reserved,
		Ctx: st.CtxSize, TypeK: st.KVCache.TypeK, TypeV: st.KVCache.TypeV, Slots: st.Parallel,
		DraftWeights: draft, AdapterWeights: adapters, Rollback: st.Speculative.Rollback(), UBatch: st.UBatch,
	})
	fit.TensorSplit = st.TensorSplit
	if fit.Auto {
		st.CtxSize, st.KVCache.TypeK, st.KVCache.TypeV = fit.Ctx, fit.TypeK, fit.TypeV
	}
	return st, &fit
}

// hardware loads hardware.yaml. With no file, the default depends on the
// detected GPUs, so an AMD GPU that the HIP image does not support gets Vulkan.
func (s *Server) hardware() (hardware.Config, error) {
	gpus, _ := gpu.Detect(s.Paths.SysfsRoot)
	return hardware.Load(s.Paths.hardwareFile(), s.Variant, gpus)
}

func (s *Server) findModel(id string) (models.Model, error) {
	installed, err := s.scanModels()
	if err != nil {
		return models.Model{}, err
	}
	for _, m := range installed {
		if m.ID == id {
			return m, nil
		}
	}
	return models.Model{}, fmt.Errorf("model %q is not installed", id)
}

// removeModelFiles deletes a model and all of its shards. Every path is
// checked to be inside the models directory first.
func removeModelFiles(dir string, m models.Model) error {
	first := filepath.Join(dir, m.Path)
	if m.Engine == models.EngineEdge0 {
		return removeModelFolder(dir, first)
	}
	if m.Engine == models.EngineStrata {
		return removeStrataPack(dir, first)
	}
	paths := []string{first}
	if m.Shards > 1 {
		// <base>-00001-of-0000N.gguf -> <base>-*-of-0000N.gguf
		i := strings.LastIndex(first, "-00001-of-")
		if i < 0 {
			return fmt.Errorf("model %q: cannot find its shards", m.ID)
		}
		matches, err := filepath.Glob(first[:i] + "-[0-9][0-9][0-9][0-9][0-9]" + first[i+len("-00001"):])
		if err != nil {
			return err
		}
		paths = matches
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(abs, root+string(filepath.Separator)) {
			return fmt.Errorf("refusing to delete %s: outside %s", abs, root)
		}
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	return removeGGUFCompanion(dir, m)
}

// Keep shared projectors until the last quantization is gone. Removing the
// source manifest and the empty download folder lets the owner reinstall a
// model that was downloaded before image support.
func removeGGUFCompanion(dir string, m models.Model) error {
	folder := filepath.Dir(filepath.Join(dir, m.Path))
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	var source, other bool
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == ".sibyl-source.json" && entry.Type().IsRegular():
			source = true
		case name == filepath.Base(m.VisionPath):
			continue
		case strings.EqualFold(filepath.Ext(name), ".gguf") && !models.IsProjector(name):
			return nil
		default:
			other = true
		}
	}
	if m.VisionPath != "" {
		if err := os.Remove(filepath.Join(folder, filepath.Base(m.VisionPath))); err != nil {
			return err
		}
	}
	if source && !other && folder != filepath.Clean(dir) {
		if err := os.Remove(filepath.Join(folder, ".sibyl-source.json")); err != nil {
			return err
		}
		return os.Remove(folder)
	}
	return nil
}

// removeModelFolder deletes a model that is a whole folder. The folder must
// be inside the models directory, and it must not be that directory.
func removeModelFolder(dir, folder string) error {
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(folder)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return fmt.Errorf("refusing to delete %s: outside %s", abs, root)
	}
	return os.RemoveAll(abs)
}

// removeStrataPack deletes a .strata pack. A download puts each pack in a
// folder of its own, with its parts and tokenizer files, so the whole folder
// goes. A folder that holds other packs keeps them, and only the pack goes.
func removeStrataPack(dir, pack string) error {
	folder := filepath.Dir(pack)
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	base := filepath.Base(pack)
	for _, e := range entries {
		if e.Name() != base && models.StrataFamily(e.Name()) != "" {
			return removeModelFolder(dir, pack)
		}
	}
	return removeModelFolder(dir, folder)
}

const maxBody = 1 << 20

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// OllamaModels lists installed models for the Ollama-compatible API.
func (s *Server) OllamaModels(context.Context) ([]ollama.ModelInfo, error) {
	installed, err := s.scanModels()
	if err != nil {
		return nil, err
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		return nil, err
	}
	settings, _ = s.usableLoRA(installed, settings)
	sizes := make(map[string]int64, len(installed))
	for _, m := range installed {
		sizes[m.ID] = m.Size
	}
	out := make([]ollama.ModelInfo, 0, len(installed))
	for _, m := range installed {
		st := settings[m.ID]
		// The Ollama API has no audio routes.
		if st.Hidden || m.Part() || m.Voice() {
			continue
		}
		out = append(out, ollama.ModelInfo{ID: m.ID, Size: m.Size + m.VisionSize, Embedding: st.Embedding, Vision: m.VisionEnabled(st)})
		// The router turns the adapter on for <model>+<adapter>.
		for _, l := range st.LoRA {
			out = append(out, ollama.ModelInfo{ID: models.AdapterName(m.ID, l.Adapter), Size: m.Size + m.VisionSize + sizes[l.Adapter], Vision: m.VisionEnabled(st)})
		}
	}
	return out, nil
}

// checkModelBackend refuses a backend setting that the running image
// cannot give the model. The Edge0 and Strata engines run on HIP only.
func checkModelBackend(m models.Model, set models.Settings, hw hardware.Config) (int, error) {
	b := hardware.Backend(set.Backend)
	switch {
	case b == "" || b == hw.Backend:
		return 0, nil
	case m.Engine != "":
		return http.StatusUnprocessableEntity, fmt.Errorf("backend: the %s engine runs on %s only", m.Engine, hardware.BackendHIP)
	case !slices.Contains(hardware.ModelBackends(hw.Backend), b):
		return http.StatusUnprocessableEntity, fmt.Errorf("backend %s: the %s image has no %s build of llama-server", b, hw.Backend, b)
	}
	return 0, nil
}
