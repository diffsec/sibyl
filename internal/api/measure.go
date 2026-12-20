package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/diffsec/sibyl/internal/gpu"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
)

// Measurement is the VRAM that a model used on each GPU, with the image that
// ran it. The estimate cannot see the memory of a Strata pack or the compute
// buffers of a voice model's audio decoder, and a measurement gives both a
// figure (docs/design/model-stacks.md).
type Measurement struct {
	Model    string    `json:"model"`
	Kind     string    `json:"kind,omitempty"`
	ImageTag string    `json:"image_tag"`
	Measured time.Time `json:"measured"`
	Parallel int       `json:"parallel,omitempty"`
	// StrataKV is the measured native cache format. Empty is automatic for
	// Inkling, but unrecorded for engines with an explicit default.
	StrataKV string `json:"strata_kv,omitempty"`
	// StrataPrefill is the effective NCX token width reported by engine.chunk.
	// Keep the request separate: automatic must not assume a hardware default.
	StrataPrefill          int `json:"strata_prefill,omitempty"`
	StrataPrefillRequested int `json:"strata_prefill_requested,omitempty"`
	// StrataDynamicPrefill records the engine's validated dynamic mode.
	StrataDynamicPrefill bool `json:"strata_dynamic_prefill,omitempty"`
	// Qwen4 fills spare VRAM with experts. Keep the observed peak intact
	// and record the part that can shrink when companions load first.
	ExpertCacheMiB int64 `json:"expert_cache_mib,omitempty"`
	Vision         bool  `json:"vision,omitempty"`
	// Contexts are the context sizes that the model ran with. Bytes[i][g]
	// is the VRAM that it used on detected GPU g at Contexts[i]: the peak
	// while it answered one request, less the GPU's use before it loaded.
	Contexts []int     `json:"contexts"`
	Bytes    [][]int64 `json:"bytes"`
	// BytesPerToken is the growth over all GPUs for one more token of
	// context. Only a chat model, measured at two contexts, has it.
	BytesPerToken int64 `json:"bytes_per_token,omitempty"`
	// Stale tells that the running image differs from ImageTag, so the
	// engine that the figures came from is not the one that runs now.
	Stale bool `json:"stale,omitempty"`
}

// MeasureJob is the state of the last measurement of one model.
type MeasureJob struct {
	Status      string       `json:"status"` // running, done or failed
	Updated     time.Time    `json:"updated"`
	Step        string       `json:"step,omitempty"`
	Error       string       `json:"error,omitempty"`
	Measurement *Measurement `json:"measurement,omitempty"`
}

type measureJobs struct {
	mu    sync.Mutex
	state map[string]MeasureJob
	busy  bool
}

func (j *measureJobs) set(id string, m MeasureJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state == nil {
		j.state = map[string]MeasureJob{}
	}
	m.Updated = time.Now().UTC()
	j.state[id] = m
}

// The two contexts of a chat model. The difference gives the memory per
// token, and the smaller one is the smallest context that a fit chooses.
const (
	measureSmallContext = 4096
	measureLargeContext = 16384
)

// measureTimeout bounds one load and its request. A large model can take
// minutes to load from a hard disk.
const measureTimeout = 15 * time.Minute

// measureSpeech is the text of a speech model's request: about 7 s of audio,
// as in the measurements of docs/design/model-stacks.md.
const measureSpeech = "Hi, this is your agent on Sibyl. I can read your messages aloud and talk you through the day."

func (p Paths) measureFile(id string) string {
	return filepath.Join(p.Config, "measurements", id+".json")
}

// readMeasurement returns the stored measurement of a model, or nil.
func (s *Server) readMeasurement(id string) *Measurement {
	raw, err := os.ReadFile(s.Paths.measureFile(id))
	if err != nil {
		return nil
	}
	var m Measurement
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	m.Stale = m.ImageTag != s.ImageTag
	return &m
}

func strataKVFormat(m models.Model, st models.Settings) string {
	if m.Engine != models.EngineStrata {
		return ""
	}
	if st.StrataKV == "" {
		switch m.Family {
		case models.StrataQwen4:
			return "int8"
		case models.StrataNemoChonk:
			return "bf16"
		}
	}
	return st.StrataKV
}

func singleCardCache(m models.Model) bool {
	return m.Engine == models.EngineStrata && (m.Family == models.StrataQwen4 || m.Family == models.StrataNemoChonk)
}

// Qwen4 and NemoChonk trade expert slots for context, so two small peaks cannot give
// a KV slope. Measure the actual configured context, as for voice models.
func (s *Server) measureContexts(m models.Model, st models.Settings) []int {
	if singleCardCache(m) {
		return []int{models.StrataContext(st.CtxSize)}
	}
	if m.Voice() {
		ctx := st.CtxSize
		if ctx == 0 {
			ctx = models.VoiceContext(m.Kind)
		}
		return []int{ctx}
	}
	native := 0
	switch m.Engine {
	case models.EngineEdge0:
		native = m.Context
	case "":
		if meta := s.modelMeta(m); meta != nil {
			native = meta.ContextLength
		}
	}
	large := measureLargeContext
	if native > 0 {
		large = min(large, native)
	}
	if large <= measureSmallContext {
		return []int{large}
	}
	return []int{measureSmallContext, large}
}

// startMeasure loads a model alone at each of its measurement contexts, and
// stores the VRAM that it used on each GPU. Each context is a settings change
// that reloads llama-swap, which unloads the running models. The model's
// context setting comes back afterwards. One measurement or drafter test
// runs at a time.
func (s *Server) startMeasure(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.LlamaSwapURL == "" {
		writeError(w, http.StatusServiceUnavailable, errString("no llama-swap address"))
		return
	}
	s.mu.Lock()
	installed, err := s.scanModels()
	if err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	i := slices.IndexFunc(installed, func(m models.Model) bool { return m.ID == id })
	if i < 0 {
		writeError(w, http.StatusNotFound, errString("model is not installed"))
		return
	}
	m, st := installed[i], settings[id]
	switch {
	case m.Part():
		writeError(w, http.StatusUnprocessableEntity, errString("a drafter or an adapter runs inside another model; measure that model"))
		return
	case st.Embedding:
		writeError(w, http.StatusUnprocessableEntity, errString("an embedding model has a fixed context, and the estimate covers it"))
		return
	}
	if err := m.CheckStrataPrefill(st.StrataPrefill, st.StrataDynamicPrefill); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}

	s.drafterTests.mu.Lock()
	drafting := s.drafterTests.busy
	s.drafterTests.mu.Unlock()
	s.measures.mu.Lock()
	if s.measures.busy || drafting {
		s.measures.mu.Unlock()
		writeError(w, http.StatusConflict, errString("a measurement or a drafter test is running"))
		return
	}
	s.measures.busy = true
	s.measures.mu.Unlock()
	contexts := s.measureContexts(m, st)
	s.measures.set(id, MeasureJob{Status: "running"})
	go func() {
		defer func() {
			s.measures.mu.Lock()
			s.measures.busy = false
			s.measures.mu.Unlock()
		}()
		s.measures.set(id, s.runMeasure(m, contexts))
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "running", "contexts": contexts})
}

// getMeasure returns the running or failed measurement of a model, or the
// stored one.
func (s *Server) getMeasure(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.measures.mu.Lock()
	job, ok := s.measures.state[id]
	s.measures.mu.Unlock()
	if ok && job.Status != "done" {
		writeJSON(w, http.StatusOK, job)
		return
	}
	m := s.readMeasurement(id)
	if m == nil {
		writeError(w, http.StatusNotFound, errString("this model has no measurement"))
		return
	}
	writeJSON(w, http.StatusOK, MeasureJob{Status: "done", Updated: m.Measured, Measurement: m})
}

// runMeasure measures each context, puts the model's context setting back,
// and stores the result.
func (s *Server) runMeasure(m models.Model, contexts []int) MeasureJob {
	fail := func(err error) MeasureJob { return MeasureJob{Status: "failed", Error: err.Error()} }
	res := Measurement{Model: m.ID, Kind: m.Kind, ImageTag: s.ImageTag, Contexts: contexts}
	orig, err := s.swapContext(m.ID, contexts[0])
	if err != nil {
		return fail(fmt.Errorf("set the context: %w", err))
	}
	res.Parallel = orig.Parallel
	res.StrataKV = strataKVFormat(m, orig)
	if m.Family == models.StrataNemoChonk {
		res.Vision = m.VisionEnabled(orig)
		res.StrataPrefillRequested = orig.StrataPrefill
	}
	var merr error
	for i, c := range contexts {
		s.measures.set(m.ID, MeasureJob{Status: "running", Step: fmt.Sprintf("context %d (%d of %d)", c, i+1, len(contexts))})
		if i > 0 {
			if _, merr = s.swapContext(m.ID, c); merr != nil {
				break
			}
		}
		var used []int64
		if used, merr = s.measureOnce(m); merr != nil {
			merr = fmt.Errorf("context %d: %w", c, merr)
			break
		}
		res.Bytes = append(res.Bytes, used)
		if singleCardCache(m) {
			merr = s.measureExperts(m, orig, &res)
		}
	}
	if _, err := s.swapContext(m.ID, orig.CtxSize); err != nil {
		s.Log.Error("restore the context after a measurement", "model", m.ID, "err", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = s.llamaSwapGet(ctx, "/unload")
	if merr != nil {
		return fail(merr)
	}
	if len(contexts) == 2 {
		growth := sum(res.Bytes[1]) - sum(res.Bytes[0])
		res.BytesPerToken = max(growth, 0) / int64(contexts[1]-contexts[0])
	}
	res.Measured = time.Now().UTC()
	body, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fail(err)
	}
	if err := os.MkdirAll(filepath.Dir(s.Paths.measureFile(m.ID)), 0o750); err != nil {
		return fail(err)
	}
	if err := hardware.WriteFileAtomic(s.Paths.measureFile(m.ID), append(body, '\n'), 0o640); err != nil {
		return fail(err)
	}
	// A stack disabled by an incompatible old measurement can run again
	// only after this result is saved. Keep the standalone model measurable.
	s.mu.Lock()
	_, err = s.Apply()
	s.mu.Unlock()
	if err != nil {
		return fail(fmt.Errorf("apply the memory measurement: %w", err))
	}
	return MeasureJob{Status: "done", Measurement: &res}
}

func sum(xs []int64) int64 {
	var n int64
	for _, x := range xs {
		n += x
	}
	return n
}

// swapContext returns the settings that the measurement started with.
// Only the context changes, so other edits during a measurement stay.
func (s *Server) swapContext(id string, ctxSize int) (models.Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		return models.Settings{}, err
	}
	st := settings[id]
	old := st
	st.CtxSize = ctxSize
	settings[id] = st
	if err := models.SaveSettings(s.Paths.settingsFile(), settings); err != nil {
		return old, err
	}
	_, err = s.Apply()
	return old, err
}

func (s *Server) measureExperts(m models.Model, st models.Settings, res *Measurement) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := s.llamaSwapDo(ctx, http.MethodGet, "/upstream/"+url.PathEscape(m.ID)+"/metrics")
	if err != nil {
		return fmt.Errorf("read Strata engine metrics: %w", err)
	}
	var metrics struct {
		Engine struct {
			Cache          int64  `json:"expert_cache_mib"`
			Context        int    `json:"max_context"`
			Slots          int    `json:"batch_slots"`
			KV             string `json:"kv"`
			Images         bool   `json:"images"`
			Chunk          int    `json:"chunk"`
			DynamicPrefill int    `json:"dynamic_prefill"`
		} `json:"engine"`
	}
	if err := json.Unmarshal(raw, &metrics); err != nil {
		return fmt.Errorf("read Strata metrics: %w", err)
	}
	e := metrics.Engine
	if e.Slots == 0 {
		e.Slots = 1 // INFO batch_slots=0 is the native single-request mode.
	}
	if e.Context != res.Contexts[0] || e.Slots != m.Slots(st.Parallel) || e.KV != res.StrataKV || e.Images != m.VisionEnabled(st) {
		return fmt.Errorf("%s: running Strata context, slots, KV or vision differ from the measurement settings", m.ID)
	}
	if m.Family == models.StrataNemoChonk {
		dynamic := 0
		if st.StrataDynamicPrefill {
			dynamic = 1
		}
		if e.DynamicPrefill != dynamic || (st.StrataDynamicPrefill && e.Chunk != 2048) {
			return fmt.Errorf("%s: running Strata dynamic prefill mode %d with base %d differ from the measurement settings", m.ID, e.DynamicPrefill, e.Chunk)
		}
		if e.Chunk <= 0 || (st.StrataPrefill != 0 && e.Chunk != st.StrataPrefill) {
			return fmt.Errorf("%s: running Strata prefill chunk %d and requested %d differ from the measurement settings", m.ID, e.Chunk, st.StrataPrefill)
		}
		res.StrataPrefill = e.Chunk
		res.StrataDynamicPrefill = st.StrataDynamicPrefill
		res.Vision = e.Images
		return nil // NCX reports no expert-cache bytes; reserve its full peak.
	}
	if e.Cache <= 0 || e.Cache >= slices.Max(res.Bytes[0])>>20 {
		return fmt.Errorf("%s: missing or inconsistent Strata expert cache size", m.ID)
	}
	res.ExpertCacheMiB, res.Vision = e.Cache, e.Images
	return nil
}

// measureOnce unloads llama-swap's models, reads the VRAM in use on each GPU,
// and loads the model with one request of its kind while it samples the VRAM.
// It returns the peak less the first reading, for each detected GPU.
func (s *Server) measureOnce(m models.Model) ([]int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), measureTimeout)
	defer cancel()
	wait := s.reloadWait
	if wait == 0 {
		wait = 3 * time.Second
	}
	time.Sleep(wait)
	if err := s.llamaSwapGet(ctx, "/unload"); err != nil {
		return nil, err
	}
	base, err := s.settledVRAM(ctx, wait)
	if err != nil {
		return nil, err
	}
	peak := slices.Clone(base)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(s.sampleEvery())
		defer tick.Stop()
		for {
			if used, err := s.vramUsed(); err == nil && len(used) == len(peak) {
				for g := range used {
					peak[g] = max(peak[g], used[g])
				}
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	err = s.measureRequest(ctx, m)
	// The last sample, after the answer, is part of the peak too.
	time.Sleep(2 * s.sampleEvery())
	close(stop)
	<-done
	if err != nil {
		return nil, fmt.Errorf("load the model: %w", err)
	}
	out := make([]int64, len(base))
	for g := range base {
		out[g] = max(peak[g]-base[g], 0)
	}
	return out, nil
}

func (s *Server) sampleEvery() time.Duration {
	if s.reloadWait > 0 && s.reloadWait < 100*time.Millisecond {
		return s.reloadWait
	}
	return 100 * time.Millisecond
}

// vramUsed reads mem_info_vram_used of each detected GPU.
func (s *Server) vramUsed() ([]int64, error) {
	gpus, err := gpu.Detect(s.Paths.SysfsRoot)
	if err != nil {
		return nil, err
	}
	if len(gpus) == 0 {
		return nil, errors.New("no GPU reports its VRAM")
	}
	out := make([]int64, len(gpus))
	for i, g := range gpus {
		out[i] = int64(g.VRAMUsed)
	}
	return out, nil
}

// settledVRAM waits until the VRAM in use stops falling after an unload, for
// at most 20 intervals, and returns the last reading.
func (s *Server) settledVRAM(ctx context.Context, interval time.Duration) ([]int64, error) {
	prev, err := s.vramUsed()
	if err != nil {
		return nil, err
	}
	for range 20 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval / 3):
		}
		cur, err := s.vramUsed()
		if err != nil {
			return nil, err
		}
		if slices.Equal(cur, prev) {
			return cur, nil
		}
		prev = cur
	}
	return prev, nil
}

// measureRequest sends one request that the model's kind answers: a short
// chat completion, a speech request, or a transcription of a 2 s tone.
func (s *Server) measureRequest(ctx context.Context, m models.Model) error {
	switch m.Kind {
	case models.KindSpeech:
		body, _ := json.Marshal(map[string]any{"model": m.ID, "input": measureSpeech, "seed": 7})
		return s.llamaSwapPost(ctx, "/v1/audio/speech", "application/json", bytes.NewReader(body))
	case models.KindTranscription:
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", m.ID)
		fw, err := mw.CreateFormFile("file", "tone.wav")
		if err != nil {
			return err
		}
		if _, err := fw.Write(toneWAV(2*time.Second, 16000, 440)); err != nil {
			return err
		}
		if err := mw.Close(); err != nil {
			return err
		}
		return s.llamaSwapPost(ctx, "/v1/audio/transcriptions", mw.FormDataContentType(), &buf)
	default:
		_, err := s.complete(ctx, m.ID, "Say hello.", 8)
		return err
	}
}

func (s *Server) llamaSwapPost(ctx context.Context, path, contentType string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.LlamaSwapURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("llama-swap: %s: %s", resp.Status, bytes.TrimSpace(raw[:min(len(raw), 300)]))
	}
	return nil
}

// toneWAV returns a mono 16-bit PCM WAV file of a sine tone.
func toneWAV(d time.Duration, rate, hz int) []byte {
	n := int(d.Seconds() * float64(rate))
	var b bytes.Buffer
	le := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + 2*n))
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1)) // PCM
	le(uint16(1)) // mono
	le(uint32(rate))
	le(uint32(2 * rate))
	le(uint16(2))
	le(uint16(16))
	b.WriteString("data")
	le(uint32(2 * n))
	for i := range n {
		le(int16(8000 * math.Sin(2*math.Pi*float64(hz)*float64(i)/float64(rate))))
	}
	return b.Bytes()
}
