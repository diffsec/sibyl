package api

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/diffsec/sibyl/internal/gpu"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/models"
)

// Fit says how a model of a given size can run on this host.
type Fit string

const (
	// FitGPU means the weights that llama.cpp puts on the GPUs fit in the
	// selected GPUs' VRAM, with room for the KV cache.
	FitGPU Fit = "gpu"
	// FitSplit means some of those weights need system RAM as well.
	FitSplit Fit = "split"
	// FitNo means the model is larger than VRAM plus half of system RAM.
	FitNo Fit = "no"
	// FitUnknown means a selected GPU does not report its VRAM. amdgpu does
	// in sysfs; the NVIDIA and Intel drivers do not.
	FitUnknown Fit = "unknown"
)

// kvReserve is the VRAM per GPU left for the KV cache and compute buffers.
const kvReserve = 2 << 30

type variantView struct {
	hf.Variant
	Fit Fit `json:"fit"`
}

type repoView struct {
	Repo     string        `json:"repo"`
	Revision string        `json:"revision"`
	VRAM     int64         `json:"vram_bytes"`
	RAM      int64         `json:"ram_bytes"`
	Variants []variantView `json:"variants"`
}

func (s *Server) hfSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 200 {
		writeError(w, http.StatusBadRequest, errString("q: give a search term of 1 to 200 characters"))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	res, err := s.HF.Search(r.Context(), q, limit)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) hfRepo(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("owner") + "/" + r.PathValue("name")
	if !hf.ValidRepo(repo) {
		writeError(w, http.StatusBadRequest, errString("invalid repository name"))
		return
	}
	rev := r.URL.Query().Get("revision")
	if rev == "" {
		var err error
		if rev, err = s.HF.Revision(r.Context(), repo); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
	} else if !hf.ValidRevision(rev) {
		writeError(w, http.StatusBadRequest, errString("revision must be a 40-character commit SHA"))
		return
	}
	variants, err := s.HF.RepoVariants(r.Context(), repo, rev)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	vram, firstGPU, known := s.gpuMemory()
	ram := s.memInfo("MemTotal:")
	out := repoView{Repo: repo, Revision: rev, VRAM: vram, RAM: ram}
	tensorFit := s.tensorFits(r.Context(), repo, rev, variants, vram, ram, known)
	for i, v := range variants {
		f := FitUnknown
		switch {
		case v.Engine == models.EngineEdge0:
			// The engine keeps the expert file in system RAM and fills
			// the VRAM it finds, so RAM decides the fit.
			if ram > 0 {
				f = FitNo
				if v.RAM <= ram {
					f = FitSplit
				}
			}
		case v.Engine == models.EngineStrata && known:
			// Only Inkling can spread the pack across cards. NemoChonk
			// can split the experts between one card and system RAM.
			family := models.StrataFamily(v.Name + ".strata")
			if family == models.StrataNemoChonk {
				f = nemoChonkFit(v, firstGPU, ram)
				break
			}
			budget := vram
			if family == models.StrataQwen4 {
				budget = firstGPU
			}
			f = fit(v.Size-v.RAM-v.VisionSize+models.VisionBudget(family, v.VisionSize), budget, 0)
			if ram > 0 && models.StrataRAM(v.RAM, v.VisionSize) > ram/2 {
				f = FitNo
			} else if f == FitGPU && v.RAM > 0 {
				f = FitSplit
			}
		case tensorFit[i] != "":
			f = tensorFit[i]
		case known:
			f = fit(v.Size, vram, ram)
		}
		out.Variants = append(out.Variants, variantView{Variant: v, Fit: f})
	}
	writeJSON(w, http.StatusOK, out)
}

func nemoChonkFit(v hf.Variant, firstGPU, ram int64) Fit {
	// The model card's 10 GB minimum is for the whole card, before
	// gpuMemory holds back space for the cache and compute buffers.
	if firstGPU+kvReserve < 10_000_000_000 {
		return FitNo
	}
	if ram == 0 {
		return FitUnknown
	}
	host := models.StrataRAM(0, models.VisionBudget(models.StrataNemoChonk, v.VisionSize))
	if host > ram/2 {
		return FitNo
	}
	if v.Size-v.VisionSize <= firstGPU && host == 0 {
		return FitGPU
	}
	// The publisher recommends 32 GB for Compact and 48 GB for Ultra
	// on the minimum card. A larger card can keep more experts resident.
	recommended := int64(32_000_000_000)
	if strings.HasSuffix(v.Name, "-Ultra") {
		recommended = 48_000_000_000
	}
	if ram < recommended && v.Size-v.VisionSize-firstGPU+host > ram/2 {
		return FitNo
	}
	return FitSplit
}

// tensorFits rates the GGUF variants that do not fit in VRAM by file size
// from their tensor index. llama.cpp keeps the input layer in system RAM,
// so a model with a large embedding table, such as the per-layer table of
// Qwen4 or Gemma, can still run fully on the GPUs. An empty Fit means the
// file size decides: the variant fits by size, or the index cannot be read.
func (s *Server) tensorFits(ctx context.Context, repo, rev string, variants []hf.Variant, vram, ram int64, known bool) []Fit {
	out := make([]Fit, len(variants))
	if !known {
		return out
	}
	var wg sync.WaitGroup
	for i, v := range variants {
		if v.Engine != "" || fit(v.Size, vram, ram) == FitGPU {
			continue
		}
		wg.Go(func() {
			gpu, host, err := s.HF.Weights(ctx, repo, rev, v)
			if err != nil {
				s.Log.Debug("read the tensor index", "repo", repo, "variant", v.Name, "err", err)
				return
			}
			out[i] = weightsFit(gpu+v.VisionSize, host, vram, ram)
		})
	}
	wg.Wait()
	return out
}

// weightsFit rates a model from the bytes that llama.cpp puts on the GPUs
// and the bytes that it keeps in system RAM.
func weightsFit(gpu, host, vram, ram int64) Fit {
	if f := fit(gpu, vram, ram); f != FitGPU {
		return fit(gpu+host, vram, ram)
	}
	if ram > 0 && host > ram/2 {
		return FitNo
	}
	return FitGPU
}

func fit(size, vram, ram int64) Fit {
	switch {
	case vram > 0 && size <= vram:
		return FitGPU
	case size <= vram+ram/2:
		return FitSplit
	default:
		return FitNo
	}
}

// gpuMemory returns the usable VRAM of all selected GPUs and of the first
// one alone. known is false when a selected GPU does not report its VRAM.
func (s *Server) gpuMemory() (vram, firstGPU int64, known bool) {
	gpus, _ := gpu.Detect(s.Paths.SysfsRoot)
	hw, err := hardware.Load(s.Paths.hardwareFile(), s.Variant, gpus)
	known = err == nil
	if err == nil {
		for pos, i := range hw.GPUs {
			if i < 0 || i >= len(gpus) || gpus[i].VRAMTotal == 0 {
				known = false
				continue
			}
			if gpus[i].VRAMTotal > kvReserve {
				vram += int64(gpus[i].VRAMTotal) - kvReserve
				if pos == 0 {
					firstGPU = vram
				}
			}
		}
	}
	return vram, firstGPU, known
}

// memInfo returns one value of /proc/meminfo in bytes, or 0 when the file
// or the field cannot be read. field includes the colon, as in "MemTotal:".
func (s *Server) memInfo(field string) int64 {
	f, err := os.Open(s.Paths.MemInfo)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == field {
			kb, _ := strconv.ParseInt(fields[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}

type downloadRequest struct {
	ModelID  string `json:"model_id,omitempty"`
	Repo     string `json:"repo"`
	Revision string `json:"revision,omitempty"`
	Variant  string `json:"variant"`
	Pool     string `json:"pool,omitempty"`
}

func (s *Server) addDownload(w http.ResponseWriter, r *http.Request) {
	var req downloadRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.ModelID != "" {
		s.installVision(w, r, req)
		return
	}
	j, err := s.Downloads.Add(r.Context(), req.Repo, req.Revision, req.Variant, req.Pool)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	writeJSON(w, http.StatusAccepted, j)
}

func (s *Server) installVision(w http.ResponseWriter, r *http.Request, req downloadRequest) {
	if req.Variant != "" || req.Pool != "" {
		writeError(w, http.StatusBadRequest, errString("model_id determines the installed variant and pool; omit variant and pool"))
		return
	}
	m, err := s.findModel(req.ModelID)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !m.CanInstallVision(settings[m.ID]) {
		writeError(w, http.StatusUnprocessableEntity, errString("choose a llama.cpp or Strata chat model without an installed vision companion"))
		return
	}
	if req.Repo == "" {
		req.Repo = s.sourceRepo(m)
	}
	j, err := s.Downloads.AddVision(r.Context(), m, req.Repo, req.Revision)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	writeJSON(w, http.StatusAccepted, j)
}

func (s *Server) listDownloads(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Downloads.List())
}

func (s *Server) getDownload(w http.ResponseWriter, r *http.Request) {
	j, ok := s.Downloads.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, errString("no such download"))
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) cancelDownload(w http.ResponseWriter, r *http.Request) {
	if err := s.Downloads.Cancel(r.PathValue("id")); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "canceled"})
}

func (s *Server) retryDownload(w http.ResponseWriter, r *http.Request) {
	if err := s.Downloads.Retry(r.PathValue("id")); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
}

// OnDownloadDone regenerates the configuration after a model lands on disk.
func (s *Server) OnDownloadDone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.Apply(); err != nil {
		s.Log.Error("apply after download", "err", err)
	}
	go s.SyncOpenWebUI()
}

type errString string

func (e errString) Error() string { return string(e) }
