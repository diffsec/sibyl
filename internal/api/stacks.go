package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/diffsec/sibyl/internal/gpu"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/llamaswap"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/router"
	"github.com/diffsec/sibyl/internal/stacks"
)

func (p Paths) stacksFile() string { return filepath.Join(p.Config, stacks.FileName) }
func (p Paths) voicesDir() string  { return filepath.Join(p.Config, "voices") }

// stackHeadroom is the memory that the stack fit leaves free on each GPU,
// for the buffers that grow while a model runs.
const stackHeadroom = 512 << 20

// voiceEstimate is the memory of a voice model with no measurement: twice
// its files, and 1 GiB. The audio decoders allocate compute buffers that
// the files do not show. On the test host, VoxCPM2 used 2.1 times its
// files at a context of 4,096 tokens, Chatterbox Turbo 2.8 times, and
// Fish Audio S2 Pro 1.5 times (docs/design/model-stacks.md).
func voiceEstimate(m models.Model) int64 { return 2*(m.Size+m.VisionSize) + 1<<30 }

// StackFit is the fit of one stack: where each member runs, the memory
// that each one takes, and the context that the chat model gets.
type StackFit struct {
	Name    string           `json:"name"`
	Stack   stacks.Stack     `json:"stack"`
	Members []StackMemberFit `json:"members"`
	GPUs    []StackGPU       `json:"gpus,omitempty"`
	ChatCtx int              `json:"chat_ctx,omitempty"`
	Fits    bool             `json:"fits"`
	Error   string           `json:"error,omitempty"`
	Notes   []string         `json:"notes,omitempty"`
	plan    llamaswap.StackPlan
	preload []string // fixed entries that must be ready before elastic chat
}

// StackMemberFit is one member of a stack in its fit. GPUs are detected
// GPU indexes.
type StackMemberFit struct {
	stacks.Member
	// Slots includes an inherited model setting. Zero means engine default.
	Slots int   `json:"slots"`
	GPUs  []int `json:"gpus,omitempty"`
	// Bytes is the memory that the member takes over all its GPUs.
	Bytes    int64 `json:"bytes,omitempty"`
	Measured bool  `json:"measured,omitempty"`
}

// StackGPU is the memory of one GPU in a stack fit.
type StackGPU struct {
	Index     int   `json:"index"`
	Total     int64 `json:"total_bytes"`
	Embedding int64 `json:"embedding_bytes"`
	Voice     int64 `json:"voice_bytes"`
	Chat      int64 `json:"chat_bytes"`
}

// measuredBytes returns the memory that a measurement found on each GPU
// at its largest context, and that context. ok is false with no
// measurement.
func measuredBytes(m *Measurement) (map[int]int64, int, bool) {
	if m == nil || len(m.Contexts) == 0 || len(m.Bytes) != len(m.Contexts) {
		return nil, 0, false
	}
	last := len(m.Contexts) - 1
	out := map[int]int64{}
	for g, b := range m.Bytes[last] {
		if b > 0 {
			out[g] = b
		}
	}
	return out, m.Contexts[last], len(out) > 0
}

// A different slot count can change the fixed buffers as well as the cache.
// Keep the measured baseline, but mark the resulting reservation as estimated.
func slotEstimate(m models.Model, parallel int, meas *Measurement) string {
	if m.Slots(meas.Parallel) != m.Slots(parallel) {
		return fmt.Sprintf("%s was measured with a different number of parallel requests; measure it again with the stack setting", m.ID)
	}
	return ""
}

// fitStacks runs the fit of every stack in f. eff holds the effective
// settings of the installed models, and resident the memory that the
// embedding models keep on each GPU.
func (s *Server) fitStacks(f stacks.File, installed []models.Model, settings, eff map[string]models.Settings,
	hw hardware.Config, gpus []gpu.GPU, resident map[int]int64) []StackFit {
	out := make([]StackFit, 0, len(f.Stacks))
	for _, name := range f.Names() {
		out = append(out, s.fitStack(name, f.Stacks[name], installed, settings, eff, hw, gpus, resident))
	}
	return out
}

// fitStack reserves fixed placements before distributing voices. Chat
// models with adjustable memory budgets fit around the resulting placement.
func (s *Server) fitStack(name string, st stacks.Stack, installed []models.Model, settings, eff map[string]models.Settings,
	hw hardware.Config, gpus []gpu.GPU, resident map[int]int64) StackFit {
	fit := StackFit{Name: name, Stack: st, plan: llamaswap.StackPlan{Name: name}}
	fail := func(format string, args ...any) StackFit {
		fit.Fits, fit.Error = false, fmt.Sprintf(format, args...)
		return fit
	}
	byID := make(map[string]models.Model, len(installed))
	kinds := make([]stacks.Model, 0, len(installed))
	for _, m := range installed {
		byID[m.ID] = m
		kinds = append(kinds, stacks.Model{ID: m.ID, Kind: m.Kind, Part: m.Part(), Embedding: settings[m.ID].Embedding})
	}
	if err := st.Validate(name); err != nil {
		return fail("%v", err)
	}
	if err := st.CheckModels(name, kinds); err != nil {
		return fail("%v", err)
	}
	for _, v := range st.Speech {
		if v.Speaker != "" {
			if _, _, err := s.readVoice(v.Speaker); err != nil {
				return fail("stack %s: voice %s: speaker %q: %v", name, v.Name, v.Speaker, err)
			}
		}
	}

	// The selected GPUs by position, which is how a layout names them.
	sel := make([]gpu.GPU, 0, len(hw.GPUs))
	for i := range hw.GPUs {
		if g := hardware.ModelGPUs(fmt.Sprintf("gpu:%d", i), false, hw, gpus); len(g) == 1 {
			sel = append(sel, g[0])
		}
	}
	if len(sel) == 0 || hardware.VRAM(sel) == 0 {
		return fail("stack %s: the GPUs and their memory are not known", name)
	}
	held := map[int]int64{}
	for k, v := range resident {
		held[k] = v
	}
	gpuView := map[int]*StackGPU{}
	for _, g := range sel {
		gpuView[g.Index] = &StackGPU{Index: g.Index, Total: int64(g.VRAMTotal), Embedding: resident[g.Index]}
	}

	members := st.Members(name)
	chat := byID[st.Chat]
	own := settings[chat.ID]
	if st.Parallel != 0 {
		own.Parallel = st.Parallel
	}
	if err := chat.CheckStrataKV(own.StrataKV); err != nil {
		return fail("%s: %v", members[0].Entry, err)
	}
	if err := chat.CheckStrataPrefill(own.StrataPrefill, own.StrataDynamicPrefill); err != nil {
		return fail("%s: %v", members[0].Entry, err)
	}
	if err := chat.CheckSlots(own.Parallel); err != nil {
		return fail("%s: %v", members[0].Entry, err)
	}
	defaults := st.Sampling
	if st.Preset != "" {
		preset, err := models.PresetSampling(st.Preset, s.modelMeta(chat))
		if err != nil {
			return fail("%s: %v", members[0].Entry, err)
		}
		defaults = defaults.Merge(preset)
	}
	// The model's own preset is already resolved in eff. Do not change the
	// standalone entry or any other stack that uses this model.
	own.Sampling = defaults.Merge(eff[chat.ID].Sampling)
	own.Preset = ""
	if err := chat.CheckSampling(own.Sampling); err != nil {
		return fail("%s: %v", members[0].Entry, err)
	}
	// NCX cannot lend its measured peak to a voice. Reserve it on its
	// selected card now, even though the engine itself still loads last.
	fixed := chat.Family == models.StrataNemoChonk
	var cs models.Settings
	var cfit chatFit
	if fixed {
		cs, cfit = s.stackChat(chat, own, st.MinCtx, hw, gpus, held, byID)
		if cfit.err != nil {
			return fail("stack %s: %v", name, cfit.err)
		}
		for idx, b := range cfit.perGPU {
			held[idx] += b
		}
	}

	for _, mem := range members {
		if mem.Role == stacks.RoleChat {
			continue
		}
		m := byID[mem.Model]
		ms := eff[m.ID]
		if mem.Parallel != 0 {
			ms.Parallel = mem.Parallel
		}
		if err := m.CheckStrataKV(ms.StrataKV); err != nil {
			return fail("%s: %v", mem.Entry, err)
		}
		if err := m.CheckStrataPrefill(ms.StrataPrefill, ms.StrataDynamicPrefill); err != nil {
			return fail("%s: %v", mem.Entry, err)
		}
		if err := m.CheckSlots(ms.Parallel); err != nil {
			return fail("%s: %v", mem.Entry, err)
		}
		if ms.CtxSize == 0 {
			ms.CtxSize = models.VoiceContext(m.Kind)
		}
		need, measured := voiceEstimate(m), false
		meas := s.readMeasurement(m.ID)
		if b, _, ok := measuredBytes(meas); ok {
			need, measured = 0, true
			for _, v := range b {
				need = max(need, v)
			}
			if note := slotEstimate(m, ms.Parallel, meas); note != "" {
				measured = false
				fit.Notes = append(fit.Notes, note)
			}
			if meas.Stale {
				fit.Notes = append(fit.Notes, fmt.Sprintf("%s was measured with image %s; measure it again", m.ID, meas.ImageTag))
			}
		} else {
			fit.Notes = append(fit.Notes, fmt.Sprintf("%s has no measurement, so its memory is an estimate; measure it", m.ID))
		}
		// The GPU with the most free memory takes the member.
		best := -1
		var bestFree int64
		for pos, g := range sel {
			if free := int64(g.VRAMTotal) - held[g.Index]; best < 0 || free > bestFree {
				best, bestFree = pos, free
			}
		}
		if bestFree-need < stackHeadroom {
			return fail("stack %s: %s needs %.1f GiB, and no GPU has that much free", name, m.ID, gib(need))
		}
		g := sel[best]
		held[g.Index] += need
		gpuView[g.Index].Voice += need
		ms.Layout = fmt.Sprintf("gpu:%d", best)
		fit.Members = append(fit.Members, StackMemberFit{Member: mem, Slots: m.Slots(ms.Parallel),
			GPUs: []int{g.Index}, Bytes: need, Measured: measured})
		fit.plan.Members = append(fit.plan.Members, llamaswap.StackMember{Entry: mem.Entry, Model: m.ID, Settings: ms})
	}

	if !fixed {
		cs, cfit = s.stackChat(chat, own, st.MinCtx, hw, gpus, held, byID)
		if cfit.err != nil {
			return fail("stack %s: %v%s", name, cfit.err, biggest(fit.Members))
		}
	}
	fit.Notes = append(fit.Notes, cfit.notes...)
	if st.MinCtx > 0 && cfit.ctx < st.MinCtx {
		return fail("stack %s: the chat model %s gets %d tokens of context per request, and the stack needs %d%s",
			name, chat.ID, cfit.ctx, st.MinCtx, biggest(fit.Members))
	}
	for idx, b := range cfit.perGPU {
		if v, ok := gpuView[idx]; ok {
			v.Chat += b
		}
	}
	var chatBytes int64
	var chatGPUs []int
	for idx, b := range cfit.perGPU {
		chatBytes += b
		chatGPUs = append(chatGPUs, idx)
	}
	sort.Ints(chatGPUs)
	if singleCardCache(chat) {
		for _, m := range installed {
			if eff[m.ID].Embedding {
				fit.preload = append(fit.preload, m.ID)
			}
		}
		for _, member := range fit.Members {
			fit.preload = append(fit.preload, member.Entry)
		}
	}
	fit.Members = append([]StackMemberFit{{Member: members[0], Slots: chat.Slots(cs.Parallel),
		GPUs: chatGPUs, Bytes: chatBytes, Measured: cfit.measured}}, fit.Members...)
	fit.plan.Members = append([]llamaswap.StackMember{{Entry: members[0].Entry, Model: chat.ID, Settings: cs}}, fit.plan.Members...)
	fit.ChatCtx, fit.Fits = cfit.ctx, true
	for _, g := range sel {
		fit.GPUs = append(fit.GPUs, *gpuView[g.Index])
	}
	return fit
}

// chatFit is the fit of the chat model of a stack.
type chatFit struct {
	ctx      int
	perGPU   map[int]int64 // detected GPU index -> bytes
	measured bool
	notes    []string
	err      error
}

// stackChat fits the chat model of a stack in the memory that held
// leaves. A GGUF model gets the context fit, as when it runs alone. A
// Strata or Edge0 model has no estimate, so its measurement decides.
func (s *Server) stackChat(m models.Model, own models.Settings, minCtx int, hw hardware.Config, gpus []gpu.GPU,
	held map[int]int64, byID map[string]models.Model) (models.Settings, chatFit) {
	var cf chatFit
	if meta := s.modelMeta(m); meta != nil {
		var draft int64
		if d, ok := byID[own.Speculative.DraftModel]; ok && d.ID != m.ID {
			draft = d.Size
			if dm := s.modelMeta(d); dm != nil {
				draft = dm.VRAMWeights(d.Size, models.MoE{})
			}
		}
		// The owner's settings, not the fit of the model alone: the fit
		// must run again with the voice members held.
		st, fit := s.effective(m, own, hw, gpus, held, draft, s.adapterWeights(own.LoRA, byID))
		if fit == nil {
			cf.err = fmt.Errorf("%s has no estimate", m.ID)
			return st, cf
		}
		if !fit.Fits {
			cf.err = fmt.Errorf("%s does not fit in the GPU memory that the voice members leave", m.ID)
			return st, cf
		}
		cf.ctx = fit.SlotCtx
		used := hardware.ModelGPUs(st.Layout, false, hw, gpus)
		cf.perGPU = map[int]int64{}
		for _, g := range used {
			cf.perGPU[g.Index] = int64(g.VRAMTotal) - held[g.Index] - stackHeadroom
		}
		return st, cf
	}

	meas := s.readMeasurement(m.ID)
	base, measCtx, ok := measuredBytes(meas)
	if !ok {
		cf.err = fmt.Errorf("%s is a %s model, so Sibyl cannot estimate its memory: measure it first (POST /models/%s/measure)",
			m.ID, m.Engine, m.ID)
		return own, cf
	}
	// A different cache format changes both the fixed reservation and
	// bytes_per_token, so an old measurement cannot bound this stack.
	if kv := strataKVFormat(m, own); meas.StrataKV != kv {
		measured := meas.StrataKV
		if measured == "" {
			measured = "automatic or unrecorded"
		}
		if kv == "" {
			kv = "automatic"
		}
		cf.err = fmt.Errorf("%s was measured with Strata KV cache %s, not %s; measure it again", m.ID, measured, kv)
		return own, cf
	}
	cf.measured = true
	if note := slotEstimate(m, own.Parallel, meas); note != "" {
		cf.measured = false
		cf.notes = append(cf.notes, note)
	}
	if m.Engine == models.EngineStrata && own.Parallel > 1 {
		cf.notes = append(cf.notes, "Strata context is per request. The memory measurement uses one request; concurrent requests can use more VRAM.")
	}
	if meas.Stale {
		cf.notes = append(cf.notes, fmt.Sprintf("%s was measured with image %s; measure it again", m.ID, meas.ImageTag))
	}
	st := own
	switch m.Engine {
	case models.EngineEdge0:
		cf.ctx = m.Edge0Context(own.CtxSize)
	default:
		cf.ctx = own.CtxSize
		if cf.ctx == 0 {
			cf.ctx = max(models.StrataContext(0), minCtx)
		}
	}
	st.CtxSize = cf.ctx
	if err := m.CheckStrataContext(cf.ctx); err != nil {
		cf.err = err
		return st, cf
	}
	if singleCardCache(m) {
		used := hardware.ModelGPUs(st.Layout, false, hw, gpus)
		// The HIP launcher maps a spanning layout to the first GPU.
		if len(used) == 0 {
			cf.err = fmt.Errorf("%s has no selected GPU", m.ID)
			return st, cf
		}
		g := used[0]
		peak := base[g.Index]
		if m.Family == models.StrataNemoChonk {
			// Prefill modes have different reservations, even at the same
			// base width. Never reuse a peak across mode changes.
			if meas.StrataPrefill <= 0 || meas.StrataPrefillRequested != st.StrataPrefill ||
				meas.StrataDynamicPrefill != st.StrataDynamicPrefill ||
				(st.StrataDynamicPrefill && meas.StrataPrefill != 2048) ||
				(st.StrataPrefill != 0 && meas.StrataPrefill != st.StrataPrefill) {
				cf.err = fmt.Errorf("%s needs a matching prefill chunk measurement (requested %d dynamic %t, measured %d with request %d dynamic %t); measure it again",
					m.ID, st.StrataPrefill, st.StrataDynamicPrefill, meas.StrataPrefill, meas.StrataPrefillRequested, meas.StrataDynamicPrefill)
				return st, cf
			}
			// NCX reports expert counts but zero cache bytes. Keep the
			// full peak; small changes on other GPUs are not placements.
			if meas.Stale || measCtx != cf.ctx || meas.Vision != m.VisionEnabled(st) ||
				m.Slots(meas.Parallel) != m.Slots(st.Parallel) ||
				peak == 0 || peak != slices.Max(meas.Bytes[len(meas.Bytes)-1]) {
				cf.err = fmt.Errorf("%s needs a measurement with the current image on GPU %d at %d tokens, %d slots and the same vision setting; measure it again",
					m.ID, g.Index, cf.ctx, m.Slots(st.Parallel))
			} else if free := int64(g.VRAMTotal) - held[g.Index]; free-peak < stackHeadroom {
				cf.err = fmt.Errorf("%s needs %.1f GiB on GPU %d, and %.1f GiB is free before headroom", m.ID, gib(peak), g.Index, gib(free))
			} else {
				cf.perGPU = map[int]int64{g.Index: peak}
				if st.StrataDynamicPrefill && st.Parallel == 2 && slices.Contains(st.Args, "--hip-peer") {
					sel := hardware.ModelGPUs("span", false, hw, gpus)
					if len(sel) == 2 && sel[0].Index == g.Index {
						peer := sel[1]
						const limit = 8 << 30
						if int64(peer.VRAMTotal)-held[peer.Index]-stackHeadroom < limit {
							cf.err = fmt.Errorf("%s needs 8 GiB free on GPU %d for --hip-peer", m.ID, peer.Index)
						} else {
							cf.perGPU[peer.Index] = limit
							cf.measured = false
						}
					}
				}
			}
			return st, cf
		}
		if measCtx != cf.ctx || m.Slots(meas.Parallel) != m.Slots(st.Parallel) ||
			meas.Vision != m.VisionEnabled(st) || meas.ExpertCacheMiB <= 0 || meas.ExpertCacheMiB >= peak>>20 {
			cf.err = fmt.Errorf("%s needs a matching expert cache measurement: set GPU %d, context %d, %d slots and the same vision setting on the model and measure it again",
				m.ID, g.Index, cf.ctx, m.Slots(st.Parallel))
			return st, cf
		}
		// Keep the runtime reserve (--vram-reserve-mib) in addition to
		// stack headroom and retain a working cache for prompt processing.
		const reserve = 1536 << 20
		const workingCache = 1 << 30
		cache := meas.ExpertCacheMiB << 20
		minimum := peak - cache + min(cache, workingCache)
		budget := int64(g.VRAMTotal) - held[g.Index] - stackHeadroom - reserve
		if minimum > budget {
			cf.err = fmt.Errorf("%s needs at least %.1f GiB on GPU %d at %d tokens, and %.1f GiB is free after reserves",
				m.ID, gib(minimum), g.Index, cf.ctx, gib(max(budget, 0)))
			return st, cf
		}
		cf.perGPU = map[int]int64{g.Index: min(peak, budget)}
		if peak > budget {
			cf.measured = false
			cf.notes = append(cf.notes, fmt.Sprintf("%s loads last so its %.1f GiB standalone expert cache can shrink to fit the stack", m.ID, gib(cache)))
		}
		return st, cf
	}
	// The context beyond the measured one adds bytes_per_token, shared by
	// the GPUs that the measurement used.
	extra := int64(0)
	if cf.ctx > measCtx && meas.BytesPerToken > 0 {
		extra = meas.BytesPerToken * int64(cf.ctx-measCtx) / int64(len(base))
	}
	cf.perGPU = map[int]int64{}
	total := map[int]int64{}
	for _, g := range gpus {
		total[g.Index] = int64(g.VRAMTotal)
	}
	for idx, b := range base {
		need := b + extra
		if free := total[idx] - held[idx]; free-need < stackHeadroom {
			cf.err = fmt.Errorf("%s needs %.1f GiB on GPU %d at %d tokens, and %.1f GiB is free", m.ID, gib(need), idx, cf.ctx, gib(free))
			return st, cf
		}
		cf.perGPU[idx] = need
	}
	return st, cf
}

// biggest names the voice members that take the most memory, for an
// error.
func biggest(ms []StackMemberFit) string {
	if len(ms) == 0 {
		return ""
	}
	sorted := slices.Clone(ms)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Bytes > sorted[j].Bytes })
	parts := []string{}
	for _, m := range sorted[:min(2, len(sorted))] {
		parts = append(parts, fmt.Sprintf("%s %.1f GiB", m.Model, gib(m.Bytes)))
	}
	return "; the largest voice members are " + strings.Join(parts, ", ")
}

func gib(b int64) float64 { return float64(b) / (1 << 30) }

// stackState gathers what the stack fit needs, as Apply does.
func (s *Server) stackState() (stacks.File, []StackFit, error) {
	f, err := stacks.Load(s.Paths.stacksFile())
	if err != nil {
		return f, nil, err
	}
	fits, err := s.fitFile(f)
	return f, fits, err
}

// fitFile runs the stack fit of f against the installed models and the
// hardware, without a write.
func (s *Server) fitFile(f stacks.File) ([]StackFit, error) {
	hw, err := s.hardware()
	if err != nil {
		return nil, err
	}
	installed, err := s.scanModels()
	if err != nil {
		return nil, err
	}
	settings, err := models.LoadSettings(s.Paths.settingsFile())
	if err != nil {
		return nil, err
	}
	gpus, _ := gpu.Detect(s.Paths.SysfsRoot)
	eff, _, _ := s.effectiveAll(installed, settings, hw, gpus)
	usable, _ := s.usableLoRA(installed, settings)
	_, resident := s.embeddingResident(installed, usable, hw, gpus)
	return s.fitStacks(f, installed, usable, eff, hw, gpus, resident), nil
}

// stackPlans returns the llama-swap plans of the stacks that fit, and an
// issue for each stack that does not.
func stackPlans(fits []StackFit) ([]llamaswap.StackPlan, []llamaswap.Issue) {
	var plans []llamaswap.StackPlan
	var issues []llamaswap.Issue
	for _, f := range fits {
		if !f.Fits {
			issues = append(issues, llamaswap.Issue{ID: f.Name, Reason: f.Error, Skipped: true})
			continue
		}
		plans = append(plans, f.plan)
	}
	return plans, issues
}

// writeRouterStacks writes stacks.json, the stacks that llama-swap runs,
// for the router. Each speech member carries its speaker clip.
func (s *Server) writeRouterStacks(fits []StackFit, served map[string]bool) error {
	out := []router.LocalStack{}
	for _, f := range fits {
		if !f.Fits || !served[f.Name+"."+stacks.RoleChat] {
			continue
		}
		ls := router.LocalStack{Name: f.Name, ChatModel: f.Stack.Chat, Context: f.ChatCtx, VoiceCloning: f.Stack.VoiceCloning}
		ls.Preload = f.preload
		for _, m := range f.Members {
			ls.Members = append(ls.Members, m.Entry)
			switch m.Role {
			case stacks.RoleChat:
				ls.Chat = m.Entry
			case stacks.RoleTranscription:
				ls.Transcription = m.Entry
			}
		}
		// The voices in the stack's order, not the fit's.
		for _, mem := range f.Stack.Members(f.Name) {
			if mem.Role != stacks.RoleSpeech {
				continue
			}
			lv := router.LocalVoice{Name: mem.Voice, Entry: mem.Entry}
			if mem.Speaker != "" {
				b, _, err := s.readVoice(mem.Speaker)
				if err != nil {
					return fmt.Errorf("stack %s: speaker %s: %w", f.Name, mem.Speaker, err)
				}
				lv.Speaker = base64.StdEncoding.EncodeToString(b)
			}
			ls.Speech = append(ls.Speech, lv)
		}
		out = append(out, ls)
	}
	return s.writeRouterJSON(router.StacksName, out)
}

func (s *Server) getStacks(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, fits, err := s.stackState()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, fits)
}

// fitStackPreview runs the fit of a stack as PUT /stacks/{name} would,
// and saves nothing. A stack that fails a check comes back with fits
// false and the reason, so a form can show it.
func (s *Server) fitStackPreview(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var st stacks.Stack
	if err := readJSON(r, &st); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The other stacks do not change the fit of this one, because only
	// one stack runs at a time.
	fits, err := s.fitFile(stacks.File{Stacks: map[string]stacks.Stack{name: st}})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	fit := fits[0]
	if p, err := s.loadRouter(); err == nil {
		if _, ok := p.Profiles.Profiles[name]; ok {
			fit.Fits, fit.Error = false, fmt.Sprintf("stack %s: a routing profile has this name", name)
		}
	}
	writeJSON(w, http.StatusOK, fit)
}

// putStack checks a stack and its fit, saves it, and applies.
func (s *Server) putStack(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var st stacks.Stack
	if err := readJSON(r, &st); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := st.Validate(name); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := stacks.Load(s.Paths.stacksFile())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if p, err := s.loadRouter(); err == nil {
		if _, ok := p.Profiles.Profiles[name]; ok {
			writeError(w, http.StatusUnprocessableEntity, fmt.Errorf("stack %s: a routing profile has this name", name))
			return
		}
	}
	old, had := f.Stacks[name]
	f.Stacks[name] = st
	if err := s.saveStacks(f); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	_, fits, err := s.stackState()
	if err == nil {
		for _, fit := range fits {
			if fit.Name == name && !fit.Fits {
				err = errors.New(fit.Error)
			}
		}
	}
	if err != nil {
		// Put the file back as it was.
		if had {
			f.Stacks[name] = old
		} else {
			delete(f.Stacks, name)
		}
		if rerr := s.saveStacks(f); rerr != nil {
			s.Log.Error("restore stacks.yaml", "err", rerr)
		}
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	s.Log.Info("stack saved", "stack", name)
	s.respondApply(w)
}

func (s *Server) deleteStack(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := stacks.Load(s.Paths.stacksFile())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if _, ok := f.Stacks[name]; !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no stack %q", name))
		return
	}
	delete(f.Stacks, name)
	if err := s.saveStacks(f); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.respondApply(w)
}

func (s *Server) saveStacks(f stacks.File) error {
	b, err := stacks.Marshal(f)
	if err != nil {
		return err
	}
	return hardware.WriteFileAtomic(s.Paths.stacksFile(), b, 0o640)
}

// loadStack loads every member of a stack, one after another, through
// llama-swap's upstream health route. The first load stops the models
// that cannot run with the stack. The loads run in the background.
func (s *Server) loadStack(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	_, fits, err := s.stackState()
	s.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	i := slices.IndexFunc(fits, func(f StackFit) bool { return f.Name == name })
	if i < 0 {
		writeError(w, http.StatusNotFound, fmt.Errorf("no stack %q", name))
		return
	}
	fit := fits[i]
	if !fit.Fits {
		writeError(w, http.StatusUnprocessableEntity, errors.New(fit.Error))
		return
	}
	entries := fit.preload
	if len(entries) != 0 {
		entries = append(entries, fit.Members[0].Entry)
	} else {
		for _, member := range fit.Members {
			entries = append(entries, member.Entry)
		}
	}
	key := "stack:" + name
	if !s.loads.start(key) {
		writeError(w, http.StatusConflict, errString("the stack is already loading"))
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
		defer cancel()
		var err error
		for _, entry := range entries {
			if _, err = s.llamaSwapDo(ctx, http.MethodGet, "/upstream/"+url.PathEscape(entry)+"/health"); err != nil {
				s.Log.Warn("load stack member", "stack", name, "entry", entry, "err", err)
				break
			}
		}
		s.loads.finish(key, err)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "loading", "members": len(fit.Members)})
}

// The reference clips. Each is voices/<name>.wav or voices/<name>.mp3.

// VoiceClip is one reference clip.
type VoiceClip struct {
	Name    string   `json:"name"`
	Format  string   `json:"format"`
	Bytes   int64    `json:"bytes"`
	Seconds float64  `json:"seconds"`
	UsedBy  []string `json:"used_by,omitempty"`
}

// readVoice returns the clip called name and its format.
func (s *Server) readVoice(name string) ([]byte, string, error) {
	if err := stacks.ValidName(name); err != nil {
		return nil, "", err
	}
	for _, ext := range []string{stacks.FormatWAV, stacks.FormatMP3} {
		b, err := os.ReadFile(filepath.Join(s.Paths.voicesDir(), name+"."+ext))
		if err == nil {
			return b, ext, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", err
		}
	}
	return nil, "", errString("no such clip: add it with PUT /voices/" + name)
}

func (s *Server) getVoices(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := stacks.Load(s.Paths.stacksFile())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	out := []VoiceClip{}
	entries, err := os.ReadDir(s.Paths.voicesDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for _, e := range entries {
		name, ext, ok := strings.Cut(e.Name(), ".")
		if !ok || (ext != stacks.FormatWAV && ext != stacks.FormatMP3) || stacks.ValidName(name) != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.Paths.voicesDir(), e.Name()))
		if err != nil {
			continue
		}
		_, secs, _ := stacks.ClipInfo(b)
		out = append(out, VoiceClip{Name: name, Format: ext, Bytes: int64(len(b)), Seconds: secs, UsedBy: f.UsesSpeaker(name)})
	}
	writeJSON(w, http.StatusOK, out)
}

// putVoice stores a reference clip. The body is the WAV or MP3 file.
func (s *Server) putVoice(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := stacks.ValidName(name); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, stacks.MaxClipBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Errorf("a clip is at most %d MiB: %w", stacks.MaxClipBytes>>20, err))
		return
	}
	format, secs, err := stacks.ClipInfo(b)
	switch {
	case err != nil:
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	case secs < 1:
		writeError(w, http.StatusUnprocessableEntity, errString("the clip is shorter than 1 second"))
		return
	case secs > stacks.MaxClipSeconds:
		writeError(w, http.StatusUnprocessableEntity, fmt.Errorf("the clip is %.0f seconds long, and the limit is %d", secs, stacks.MaxClipSeconds))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.Paths.voicesDir(), 0o750); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := hardware.WriteFileAtomic(filepath.Join(s.Paths.voicesDir(), name+"."+format), b, 0o640); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// One clip per name: a clip in the other format goes.
	for _, ext := range []string{stacks.FormatWAV, stacks.FormatMP3} {
		if ext != format {
			_ = os.Remove(filepath.Join(s.Paths.voicesDir(), name+"."+ext))
		}
	}
	s.Log.Info("voice clip saved", "name", name, "format", format, "seconds", secs)
	// The router holds the clips of the stacks that speak with them.
	if f, err := stacks.Load(s.Paths.stacksFile()); err == nil && len(f.UsesSpeaker(name)) > 0 {
		if _, err := s.Apply(); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("apply: %w", err))
			return
		}
	}
	writeJSON(w, http.StatusOK, VoiceClip{Name: name, Format: format, Bytes: int64(len(b)), Seconds: secs})
}

func (s *Server) deleteVoice(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := stacks.ValidName(name); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := stacks.Load(s.Paths.stacksFile())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if used := f.UsesSpeaker(name); len(used) > 0 {
		writeError(w, http.StatusConflict, fmt.Errorf("stack %s speaks with this clip: change the stack first", strings.Join(used, ", ")))
		return
	}
	found := false
	for _, ext := range []string{stacks.FormatWAV, stacks.FormatMP3} {
		if err := os.Remove(filepath.Join(s.Paths.voicesDir(), name+"."+ext)); err == nil {
			found = true
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, fmt.Errorf("no clip %q", name))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
