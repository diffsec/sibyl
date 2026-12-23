// Package llamaswap generates the llama-swap configuration and the Quadlet
// drop-in that selects the inference image and its GPUs.
package llamaswap

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
)

// ServerBinary is the llama-server path inside the inference image.
const ServerBinary = "/opt/llama/bin/llama-server"

// VulkanServerBinary is the Vulkan build of llama-server in the HIP image,
// for a model whose backend setting is vulkan. VulkanLibDir holds its ggml
// libraries, which have the same names as the HIP build's.
const (
	VulkanServerBinary = "/opt/llama-vulkan/bin/llama-server"
	VulkanLibDir       = "/opt/llama-vulkan/lib"
)

// ModelsMount is where the models directory is mounted in the inference container.
const ModelsMount = "/models"

// PoolsMount is where the containers see the model pools.
const PoolsMount = "/pools"

// embeddingEvictCost keeps embedding models loaded when llama-swap must evict.
const embeddingEvictCost = 100

// Config is the subset of the llama-swap v266 configuration that Sibyl writes.
type Config struct {
	HealthCheckTimeout int                   `yaml:"healthCheckTimeout"`
	LogLevel           string                `yaml:"logLevel"`
	StartPort          int                   `yaml:"startPort"`
	SendLoadingState   bool                  `yaml:"sendLoadingState"`
	Routing            *Routing              `yaml:"routing,omitempty"`
	Models             map[string]ModelEntry `yaml:"models"`
}

type Routing struct {
	Router Router `yaml:"router"`
}

type Router struct {
	Use      string         `yaml:"use"`
	Settings RouterSettings `yaml:"settings"`
}

type RouterSettings struct {
	Matrix Matrix `yaml:"matrix"`
}

type Matrix struct {
	Vars       map[string]string `yaml:"vars"`
	EvictCosts map[string]int    `yaml:"evict_costs,omitempty"`
	Sets       map[string]string `yaml:"sets"`
}

type ModelEntry struct {
	Name     string   `yaml:"name"`
	Cmd      string   `yaml:"cmd"`
	Env      []string `yaml:"env,omitempty"`
	Unlisted bool     `yaml:"unlisted,omitempty"`
}

// Issue records a problem with one model. Skipped is true when the generator
// left the model out; otherwise the model runs without the faulty setting.
type Issue struct {
	ID      string `json:"id"`
	Reason  string `json:"reason"`
	Skipped bool   `json:"skipped"`
}

// placement is where one model runs: on every selected GPU, or on one.
type placement struct {
	span bool
	gpu  int // position in the selected GPU list, when span is false
}

// StackPlan is one stack: its members with the settings that the stack
// fit gave each one.
type StackPlan struct {
	Name    string
	Members []StackMember
}

// StackMember is one member of a stack. Entry is its llama-swap entry.
type StackMember struct {
	Entry    string
	Model    string
	Settings models.Settings
}

// Generate builds the llama-swap configuration for the installed models.
func Generate(hw hardware.Config, installed []models.Model, settings map[string]models.Settings) (Config, []Issue) {
	return GenerateStacks(hw, installed, settings, nil)
}

// GenerateStacks builds the llama-swap configuration for the installed
// models and the stacks.
func GenerateStacks(hw hardware.Config, installed []models.Model, settings map[string]models.Settings, plans []StackPlan) (Config, []Issue) {
	cfg := Config{
		HealthCheckTimeout: 600,
		LogLevel:           "info",
		StartPort:          10001,
		SendLoadingState:   true,
		Models:             map[string]ModelEntry{},
	}
	selected := len(hw.GPUs)

	var issues []Issue
	byID := make(map[string]models.Model, len(installed))
	for _, m := range installed {
		byID[m.ID] = m
	}
	perGPU := make([][]string, selected) // chat models pinned to each GPU
	var spanning, embedding []string

	for _, m := range installed {
		// A drafter runs inside its target's llama-server, through
		// --spec-draft-model, and an adapter through --lora. Neither
		// can answer requests by itself.
		if m.Part() {
			continue
		}
		s := settings[m.ID]
		b, ok := build(hw, m, s, byID, selected)
		issues = append(issues, b.issues...)
		if !ok {
			continue
		}
		cfg.Models[m.ID] = b.entry
		switch {
		case s.Embedding:
			embedding = append(embedding, m.ID)
		case b.place.span && selected > 1:
			spanning = append(spanning, m.ID)
		default:
			perGPU[b.place.gpu] = append(perGPU[b.place.gpu], m.ID)
		}
	}

	// Each stack gets one entry for each member, and one set that runs
	// them all with the embedding models. A stack that loses a member
	// does not run at all, because its clients expect every member.
	stackSets := map[string][]string{}
	for _, plan := range plans {
		entries := map[string]ModelEntry{}
		var ids []string
		var lost []Issue
		for _, mem := range plan.Members {
			m, ok := byID[mem.Model]
			if !ok || m.Part() {
				lost = append(lost, Issue{ID: mem.Entry, Reason: fmt.Sprintf("model %q is not installed", mem.Model), Skipped: true})
				continue
			}
			if m.Engine == models.EngineStrata {
				// Each stack has its own Strata config, tokenizer and server alias.
				m.ID = mem.Entry
			}
			b, ok := build(hw, m, mem.Settings, byID, selected)
			for _, is := range b.issues {
				is.ID = mem.Entry
				lost = append(lost, is)
			}
			if !ok {
				continue
			}
			b.entry.Name, b.entry.Unlisted = mem.Entry, true
			entries[mem.Entry] = b.entry
			ids = append(ids, mem.Entry)
		}
		issues = append(issues, lost...)
		if len(ids) != len(plan.Members) {
			issues = append(issues, Issue{ID: plan.Name, Reason: "a member cannot run, so the stack does not run", Skipped: true})
			continue
		}
		for id, e := range entries {
			cfg.Models[id] = e
		}
		stackSets[plan.Name] = ids
	}

	cfg.Routing = matrix(perGPU, spanning, embedding, stackSets)
	return cfg, issues
}

// built is one generated llama-swap entry, where it runs, and the issues
// found on the way.
type built struct {
	entry  ModelEntry
	place  placement
	issues []Issue
}

// build generates the llama-swap entry of model m with settings s. It
// returns false when the model cannot run.
func build(hw hardware.Config, m models.Model, s models.Settings, byID map[string]models.Model, selected int) (built, bool) {
	var b built
	if err := s.Validate(selected); err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error(), Skipped: true})
		return b, false
	}
	if err := m.CheckSlots(s.Parallel); err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error(), Skipped: true})
		return b, false
	}
	if err := m.CheckSampling(s.Sampling); err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error(), Skipped: true})
		return b, false
	}
	if err := m.CheckStrataContext(s.CtxSize); err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error(), Skipped: true})
		return b, false
	}
	if err := m.CheckStrataKV(s.StrataKV); err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error(), Skipped: true})
		return b, false
	}
	if err := m.CheckStrataPrefill(s.StrataPrefill, s.StrataDynamicPrefill); err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error(), Skipped: true})
		return b, false
	}
	loadsProjector := m.VisionEnabled(s) || m.Voice()
	if strings.ContainsAny(m.Path, " \t\r\n\"'\\") || (loadsProjector && strings.ContainsAny(m.VisionPath, " \t\r\n\"'\\")) {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: "file path contains spaces, quotes or backslashes", Skipped: true})
		return b, false
	}
	if m.Voice() {
		// A voice model answers the audio routes only, through its
		// projector, and the chat settings do not apply to it.
		if s.Embedding {
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: "a " + m.Kind + " model cannot be an embedding model", Skipped: true})
			return b, false
		}
		if s.Speculative.DraftModel != "" || len(s.LoRA) > 0 {
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: "a " + m.Kind + " model runs without a draft model or adapters"})
		}
		s.Speculative, s.LoRA, s.Reasoning = models.Speculative{}, nil, nil
	} else if s.Vision != nil && *s.Vision && !m.VisionEnabled(s) {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: "image input needs a matching vision file and a chat model; running text only"})
	}
	draftPath := ""
	if id := s.Speculative.DraftModel; id != "" {
		d, ok := byID[id]
		switch {
		case !ok:
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: fmt.Sprintf("draft model %q is not installed; speculative decoding is off", id)})
			s.Speculative = models.Speculative{}
		case id == m.ID:
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: "a model cannot be its own draft model; speculative decoding is off"})
			s.Speculative = models.Speculative{}
		default:
			draftPath = mountedPath(d.Pool, d.Path)
		}
	}
	loraPaths, err := adapterPaths(m, s, byID)
	if err != nil {
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: err.Error() + "; the model runs without its adapters"})
		s.LoRA, loraPaths = nil, nil
	}
	p := place(hw, s, selected, m.Voice())
	if m.Voice() && p.span {
		if s.Layout == string(hardware.LayoutSpan) && selected > 1 {
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: fmt.Sprintf("a %s model runs on one GPU; it runs on GPU %d", m.Kind, selected-1)})
		}
		p = placement{gpu: selected - 1}
	}
	if m.Engine == models.EngineStrata && m.Family != models.StrataInkling && p.span && selected > 1 {
		// Only strata-inkling splits a model across GPUs.
		b.issues = append(b.issues, Issue{ID: m.ID, Reason: "this Strata engine runs on one GPU; the model runs on GPU 0"})
		p = placement{gpu: 0}
	}
	backend := hw.Backend
	if want := hardware.Backend(s.Backend); want != "" && want != hw.Backend {
		switch {
		case m.Engine != "":
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: fmt.Sprintf("backend %s: the %s engine runs on hip only; the setting is ignored", want, m.Engine)})
		case !slices.Contains(hardware.ModelBackends(hw.Backend), want):
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: fmt.Sprintf("backend %s: the %s image has no %s build; the model runs on %s", want, hw.Backend, want, hw.Backend)})
		default:
			backend = want
		}
	}
	bin := ServerBinary
	var env []string
	if backend != hw.Backend {
		// The HIP image's LD_LIBRARY_PATH finds the HIP build's ggml
		// libraries first, so the Vulkan build needs its own path.
		bin = VulkanServerBinary
		env = []string{"LD_LIBRARY_PATH=" + VulkanLibDir}
	}
	var cmd string
	switch m.Engine {
	case models.EngineEdge0:
		// The engine is built for HIP only, and it has no embedding mode.
		if hw.Backend != hardware.BackendHIP || s.Embedding {
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: "an Edge0 model needs the hip backend, and it cannot be an embedding model", Skipped: true})
			return b, false
		}
		cmd = edge0Command(m, s, p, selected)
	case models.EngineStrata:
		// The engines are built for HIP only, and they have no embedding mode.
		if hw.Backend != hardware.BackendHIP || s.Embedding {
			b.issues = append(b.issues, Issue{ID: m.ID, Reason: "a Strata model needs the hip backend, and it cannot be an embedding model", Skipped: true})
			return b, false
		}
		cmd = strataCommand(m, s, p, selected)
	default:
		cmd = command(m, s, p, selected, bin, backend, draftPath, loraPaths)
	}
	b.entry = ModelEntry{
		Name:     m.ID,
		Cmd:      cmd,
		Env:      env,
		Unlisted: s.Hidden,
	}
	b.place = p
	return b, true
}

// place picks the placement for a model. Embedding and voice models default
// to the last selected GPU, so that they stay out of the way of chat models
// on GPU 0.
func place(hw hardware.Config, s models.Settings, selected int, voice bool) placement {
	switch {
	case s.Layout == string(hardware.LayoutSpan):
		return placement{span: true}
	case strings.HasPrefix(s.Layout, "gpu:"):
		n, _ := strconv.Atoi(strings.TrimPrefix(s.Layout, "gpu:"))
		return placement{gpu: n}
	case s.Embedding || voice:
		return placement{gpu: selected - 1}
	case hw.Layout == hardware.LayoutPin:
		return placement{gpu: 0}
	default:
		return placement{span: true}
	}
}

func mountedPath(pool, rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	if pool != "" {
		return path.Join(PoolsMount, pool, rel)
	}
	return path.Join(ModelsMount, rel)
}

// adapterPaths returns the paths of the LoRA adapters of a model, in the
// order of their IDs in llama-server. The router sends those IDs, so an
// adapter that cannot load drops them all rather than shift the others.
func adapterPaths(m models.Model, s models.Settings, byID map[string]models.Model) ([]string, error) {
	if len(s.LoRA) == 0 {
		return nil, nil
	}
	if m.Engine != "" {
		return nil, fmt.Errorf("lora: the %s engine cannot load adapters", m.Engine)
	}
	out := make([]string, 0, len(s.LoRA))
	for _, l := range s.LoRA {
		a, ok := byID[l.Adapter]
		switch {
		case !ok:
			return nil, fmt.Errorf("lora: adapter %q is not installed", l.Adapter)
		case !a.Adapter:
			return nil, fmt.Errorf("lora: %s is not an adapter", l.Adapter)
		case strings.ContainsAny(a.Path, " \t\n\"'\\,"):
			// llama-server splits the --lora value at commas.
			return nil, fmt.Errorf("lora: the path of %s contains spaces, quotes, backslashes or commas", l.Adapter)
		}
		out = append(out, mountedPath(a.Pool, a.Path))
	}
	return out, nil
}

func command(m models.Model, s models.Settings, p placement, selected int, bin string, backend hardware.Backend, draftPath string, loraPaths []string) string {
	devPrefix := DevicePrefix(backend)
	args := []string{
		bin,
		"--host", "127.0.0.1",
		"--port", "${PORT}",
		"--model", mountedPath(m.Pool, m.Path),
		"--n-gpu-layers", "all",
		"--flash-attn", "on",
		"--metrics",
	}
	switch {
	case s.Embedding:
		args = append(args, "--embedding")
	case m.Voice():
		// The projector holds the audio encoder or the audio generator,
		// and a voice model has no chat template.
		args = append(args, "--mmproj", mountedPath(m.Pool, m.VisionPath))
	default:
		args = append(args, "--jinja")
		if m.VisionEnabled(s) {
			args = append(args, "--mmproj", mountedPath(m.Pool, m.VisionPath))
		}
	}
	if s.CtxSize > 0 {
		args = append(args, "--ctx-size", strconv.Itoa(s.CtxSize))
	}
	if p.span && selected > 1 {
		devs := make([]string, selected)
		for i := range devs {
			devs[i] = devPrefix + strconv.Itoa(i)
		}
		mode := s.SplitMode
		if mode == "" {
			mode = "layer"
		}
		args = append(args, "--split-mode", mode, "--device", strings.Join(devs, ","))
		if len(s.TensorSplit) > 0 {
			parts := make([]string, len(s.TensorSplit))
			for i, v := range s.TensorSplit {
				parts[i] = strconv.FormatFloat(v, 'f', -1, 64)
			}
			args = append(args, "--tensor-split", strings.Join(parts, ","))
		}
	} else {
		args = append(args, "--split-mode", "none", "--device", devPrefix+strconv.Itoa(p.gpu))
	}
	if s.Parallel > 0 {
		args = append(args, "--parallel", strconv.Itoa(s.Parallel))
	}
	if s.Batch > 0 {
		args = append(args, "--batch-size", strconv.Itoa(s.Batch))
	}
	if s.UBatch > 0 {
		args = append(args, "--ubatch-size", strconv.Itoa(s.UBatch))
	}
	args = append(args, s.KVCache.Flags()...)
	args = append(args, s.MoE.Flags()...)
	if !s.Embedding {
		args = append(args, s.Sampling.Flags()...)
		args = append(args, s.Reasoning.Flags()...)
		args = append(args, s.Speculative.Flags(draftPath)...)
		// The adapters start at scale 0. A request turns one on with the
		// lora field, which the router sets for <model>+<adapter>.
		for _, p := range loraPaths {
			args = append(args, "--lora", p)
		}
		if len(loraPaths) > 0 {
			args = append(args, "--lora-init-without-apply")
		}
	}
	args = append(args, s.Args...)
	return strings.Join(args, " ")
}

// Edge0Launcher starts edge0-strata's server for one model folder. It is in
// the HIP llama-swap image.
const Edge0Launcher = "/opt/venv/bin/python /opt/edge0/launch.py"

// edge0Command is the launcher command for an Edge0 model folder. The engine
// takes GPU numbers as HIP numbers them inside the container, which is the
// position in the selected GPU list. A spanning model is a layer split across
// every selected GPU. The llama.cpp settings do not apply to this engine.
func edge0Command(m models.Model, s models.Settings, p placement, selected int) string {
	args := []string{
		Edge0Launcher,
		"--model-dir", mountedPath(m.Pool, m.Path),
		"--alias", m.ID,
		"--gpus", gpuList(p, selected),
		"--context", strconv.Itoa(m.Edge0Context(s.CtxSize)),
		"--port", "${PORT}",
	}
	return strings.Join(args, " ")
}

// StrataLauncher starts Strata's server for one .strata pack. It is in the
// HIP llama-swap image.
const StrataLauncher = "/opt/strata/venv/bin/python /opt/strata/launch.py"

// strataCommand is the launcher command for a .strata pack. The launcher
// picks the engine from the family. GPU numbers are as HIP numbers them
// inside the container. A spanning Inkling model splits its experts across
// every selected GPU. The llama.cpp settings do not apply to these engines.
func strataCommand(m models.Model, s models.Settings, p placement, selected int) string {
	args := []string{
		StrataLauncher,
		"--pack", mountedPath(m.Pool, m.Path),
		"--family", m.Family,
		"--alias", m.ID,
		"--gpus", gpuList(p, selected),
		"--context", strconv.Itoa(models.StrataContext(s.CtxSize)),
		"--port", "${PORT}",
	}
	if s.Parallel > 0 {
		args = append(args, "--parallel", strconv.Itoa(s.Parallel))
	}
	if s.StrataKV != "" {
		args = append(args, "--kv", s.StrataKV)
	}
	if s.StrataPrefill != 0 {
		args = append(args, "--prefill", strconv.Itoa(s.StrataPrefill))
	}
	if s.StrataDynamicPrefill {
		args = append(args, "--dynamic-prefill")
		// Never forward arbitrary llama-server arguments to Strata.
		if s.Parallel == 2 {
			for _, flag := range []string{"--no-weighted-prefill", "--no-tail-cache", "--batch-moe", "--persistent-cache"} {
				if slices.Contains(s.Args, flag) {
					args = append(args, flag)
				}
			}
			if m.Family == models.StrataNemoChonk && selected == 2 && p.gpu == 0 && slices.Contains(s.Args, "--hip-peer") {
				args = append(args, "--hip-peer")
			}
		}
	}
	args = append(args, s.Sampling.Flags()...)
	if m.VisionEnabled(s) {
		args = append(args, "--vision", mountedPath(m.Pool, m.VisionPath))
	}
	return strings.Join(args, " ")
}

// gpuList returns the GPU numbers of a placement for a launcher: one GPU,
// or every selected GPU for a spanning model.
func gpuList(p placement, selected int) string {
	if !p.span || selected < 2 {
		return strconv.Itoa(p.gpu)
	}
	parts := make([]string, selected)
	for i := range parts {
		parts[i] = strconv.Itoa(i)
	}
	return strings.Join(parts, ",")
}

// matrix lists which models can run together:
//   - one chat model per GPU, plus every embedding model;
//   - or one spanning model, plus every embedding model;
//   - or every member of one stack, plus every embedding model.
//
// The stack members get the evict cost of the embedding models, so that
// llama-swap evicts one only when another set needs its GPU.
func matrix(perGPU [][]string, spanning, embedding []string, stackSets map[string][]string) *Routing {
	vars := map[string]string{}
	varOf := map[string]string{}
	name := func(id string) string {
		if v, ok := varOf[id]; ok {
			return v
		}
		v := "m" + strconv.Itoa(len(vars))
		vars[v] = id
		varOf[id] = v
		return v
	}
	var embedTerms []string
	for _, id := range embedding {
		embedTerms = append(embedTerms, name(id))
	}
	withEmbed := func(expr string) string {
		if len(embedTerms) == 0 {
			return expr
		}
		if expr == "" {
			return strings.Join(embedTerms, " & ")
		}
		return expr + " & " + strings.Join(embedTerms, " & ")
	}

	sets := map[string]string{}
	var perGPUTerms []string
	for _, ids := range perGPU {
		if len(ids) == 0 {
			continue
		}
		alts := make([]string, len(ids))
		for i, id := range ids {
			alts[i] = name(id)
		}
		perGPUTerms = append(perGPUTerms, "("+strings.Join(alts, " | ")+")")
	}
	if len(perGPUTerms) > 0 || len(embedTerms) > 0 {
		sets["pinned"] = withEmbed(strings.Join(perGPUTerms, " & "))
	}
	for i, id := range spanning {
		sets["span-"+strconv.Itoa(i)] = withEmbed(name(id))
	}
	costs := map[string]int{}
	stackNames := make([]string, 0, len(stackSets))
	for n := range stackSets {
		stackNames = append(stackNames, n)
	}
	sort.Strings(stackNames)
	for _, n := range stackNames {
		terms := make([]string, len(stackSets[n]))
		for i, id := range stackSets[n] {
			terms[i] = name(id)
			costs[terms[i]] = embeddingEvictCost
		}
		sets["stack-"+n] = withEmbed(strings.Join(terms, " & "))
	}
	if len(sets) == 0 {
		return nil
	}
	for _, v := range embedTerms {
		costs[v] = embeddingEvictCost
	}
	return &Routing{Router: Router{
		Use:      "matrix",
		Settings: RouterSettings{Matrix: Matrix{Vars: vars, EvictCosts: costs, Sets: sets}},
	}}
}

// DevicePrefix is the llama.cpp device name prefix for a backend.
func DevicePrefix(b hardware.Backend) string {
	switch b {
	case hardware.BackendVulkan:
		return "Vulkan"
	case hardware.BackendCUDA:
		return "CUDA"
	default:
		return "ROCm"
	}
}

// visibleEnv is the variable that limits a backend to the selected GPUs.
func visibleEnv(b hardware.Backend) string {
	switch b {
	case hardware.BackendVulkan:
		return "GGML_VK_VISIBLE_DEVICES"
	case hardware.BackendCUDA:
		return "CUDA_VISIBLE_DEVICES"
	default:
		return "HIP_VISIBLE_DEVICES"
	}
}

// devices returns the Quadlet AddDevice values for a backend. NVIDIA GPUs
// come through CDI (nvidia-container-toolkit), which also brings the driver
// libraries. AMD and Intel GPUs are device nodes.
func devices(v hardware.Variant, b hardware.Backend) []string {
	switch {
	case v == hardware.VariantNVIDIA:
		return []string{"nvidia.com/gpu=all"}
	case b == hardware.BackendHIP:
		return []string{"/dev/kfd", "/dev/dri"}
	default:
		return []string{"/dev/dri"}
	}
}

// Marshal renders the configuration as YAML with a header comment.
func Marshal(cfg Config) ([]byte, error) {
	body, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	header := "# Generated by sibyl-api. Edits are overwritten on the next apply.\n" +
		"# Change hardware.yaml or models.yaml instead.\n"
	return append([]byte(header), body...), nil
}

// DropIn renders the Quadlet drop-in for llama-swap.container. It selects the
// image and the GPU devices for the backend, and limits the container to the
// selected GPUs.
//
// The GPU indexes follow PCI order (see gpu.Detect). ROCm, CUDA and Vulkan
// renumber the visible devices from 0, which is why command() uses positions.
func DropIn(v hardware.Variant, hw hardware.Config, registry, imageTag string) string {
	idx := make([]string, len(hw.GPUs))
	sorted := append([]int(nil), hw.GPUs...)
	sort.Ints(sorted)
	for i, g := range sorted {
		idx[i] = strconv.Itoa(g)
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# llama-swap backend: image, devices and visible GPUs. sibyl-api writes this from hardware.yaml.
[Container]
Image=%s/sibyl-llama-swap:%s-%s
`, registry, imageTag, hw.Backend)
	for _, d := range devices(v, hw.Backend) {
		fmt.Fprintf(&b, "AddDevice=%s\n", d)
	}
	for _, mb := range hardware.ModelBackends(hw.Backend) {
		fmt.Fprintf(&b, "Environment=%s=%s\n", visibleEnv(mb), strings.Join(idx, ","))
	}
	return b.String()
}
