package console

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/modelform"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/optimize"
)

func (c *Console) modelRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Prefix+"models", c.signedIn(c.modelsPage))
	mux.HandleFunc("GET "+Prefix+"models/edit", c.signedIn(c.modelPage))
	mux.HandleFunc("POST "+Prefix+"models/edit", c.signedIn(c.saveModel))
	mux.HandleFunc("POST "+Prefix+"models/delete", c.signedIn(c.deleteModel))
	mux.HandleFunc("POST "+Prefix+"models/vision", c.signedIn(c.installVision))
	mux.HandleFunc("POST "+Prefix+"models/bench", c.signedIn(c.benchModel))
	mux.HandleFunc("POST "+Prefix+"models/measure", c.signedIn(c.measureModel))
	mux.HandleFunc("POST "+Prefix+"models/optimize", c.signedIn(c.optimizeModel))
	mux.HandleFunc("POST "+Prefix+"models/optimize/cancel", c.signedIn(c.cancelOptimize))
	mux.HandleFunc("POST "+Prefix+"models/optimize/apply", c.signedIn(c.applyOptimize))
	mux.HandleFunc("GET "+Prefix+"downloads", c.signedIn(c.downloadsPage))
	mux.HandleFunc("GET "+Prefix+"downloads/live", c.signedIn(c.downloadsLive))
	mux.HandleFunc("GET "+Prefix+"downloads/repo", c.signedIn(c.repoPage))
	mux.HandleFunc("POST "+Prefix+"downloads", c.signedIn(c.startDownload))
	mux.HandleFunc("POST "+Prefix+"downloads/cancel", c.signedIn(c.cancelDownload))
	mux.HandleFunc("POST "+Prefix+"downloads/retry", c.signedIn(c.retryDownload))
	mux.HandleFunc("POST "+Prefix+"downloads/token", c.signedIn(c.setHFToken))
}

// back sends the browser to a page with the result of a change, so a
// reload does not repeat it.
func (c *Console) back(w http.ResponseWriter, r *http.Request, page, done string, err error) {
	q := url.Values{}
	if err != nil {
		q.Set("error", err.Error())
	} else {
		q.Set("done", done)
		c.Log.Info("console change", "user", userOf(r), "change", done)
	}
	sep := "?"
	if strings.Contains(page, "?") {
		sep = "&"
	}
	http.Redirect(w, r, Prefix+page+sep+q.Encode(), http.StatusSeeOther)
}

// pageData starts the data of a page with the error from a redirect. Only
// a signed-in user reaches the pages that use it.
func pageData(r *http.Request) map[string]any {
	return map[string]any{"FlashError": r.URL.Query().Get("error")}
}

func gib(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }

// benchText sums up a model's latest benchmark.
func benchText(b *client.Benchmark) string {
	if b == nil {
		return ""
	}
	if b.Status != "done" {
		return "benchmark " + b.Status
	}
	var parts []string
	for _, backend := range slices.Sorted(maps.Keys(b.Results)) {
		r := b.Results[backend]
		if r.Error != "" {
			parts = append(parts, backend+" failed")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %.1f tok/s generation, %.0f tok/s prompt", backend, r.GenTPS, r.PromptTPS))
	}
	s := "benchmark: " + strings.Join(parts, " · ")
	if b.Recommended != "" {
		s += " · faster: " + b.Recommended
	}
	return s
}

// fitText describes the configured concurrency and context for one model.
func fitText(m *client.Model) string {
	if m.Engine == models.EngineStrata {
		s := fmt.Sprintf("parallel requests %d · %d tokens per request", m.Slots(m.Settings.Parallel), models.StrataContext(m.Settings.CtxSize))
		if m.Family == models.StrataNemoChonk {
			chunk := "Automatic"
			if m.Settings.StrataDynamicPrefill {
				chunk = "Dynamic (2048–4096)"
			} else if m.Settings.StrataPrefill != 0 {
				chunk = strconv.Itoa(m.Settings.StrataPrefill)
			}
			s += " · Prefill chunk " + chunk
		}
		return s
	}
	f := m.Fit
	if f == nil {
		if m.Settings.Parallel > 0 {
			return fmt.Sprintf("parallel requests %d", m.Settings.Parallel)
		}
		return ""
	}
	s := fmt.Sprintf("context %d tokens", f.Ctx)
	if m.Settings.Parallel > 0 || f.Slots > 1 {
		s += fmt.Sprintf(" · parallel requests %d · %d tokens per request", f.Slots, f.SlotCtx)
	}
	if f.TypeK != "" {
		s += " · cache " + f.TypeK + "/" + f.TypeV
	}
	if !f.Fits {
		s += " · part in system RAM"
	}
	if f.Note != "" {
		s += " · " + f.Note
	}
	return s
}

func (c *Console) modelsPage(w http.ResponseWriter, r *http.Request) {
	data := pageData(r)
	data["VisionID"], data["VisionRepo"] = r.URL.Query().Get("vision_id"), r.URL.Query().Get("vision_repo")
	list, err := c.client.Models(r.Context())
	if err != nil {
		data["Error"] = err.Error()
	}
	type row struct {
		client.Model
		SizeText, Fit, Bench string
		// User is the model that uses this drafter or adapter, and
		// DrafterCount the drafters on Hugging Face from the last search.
		User         string
		DrafterCount int
		// State is "loading", llama-swap's state, or "" when not loaded.
		State string
	}
	run := c.loadedData(r, data)
	var rows []row
	for _, m := range client.OrderWithParts(list) {
		n := 0
		if m.Drafters != nil {
			n = *m.Drafters
		}
		size := gib(m.InstalledBytes())
		if m.Adapter {
			size = sizeText(m.Size)
		}
		rows = append(rows, row{m, size, fitText(&m), benchText(m.Benchmark), client.PartUser(m, list), n, run.State(m.ID)})
	}
	data["Models"] = rows
	c.render(w, r, http.StatusOK, "models", data)
}

func (c *Console) modelPage(w http.ResponseWriter, r *http.Request) {
	c.modelForm(w, r, r.URL.Query().Get("id"), nil, nil)
}

func (c *Console) modelForm(w http.ResponseWriter, r *http.Request, id string, posted *modelform.Form, saveErr error) {
	list, err := c.client.Models(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	i := slices.IndexFunc(list, func(m client.Model) bool { return m.ID == id })
	if i < 0 {
		http.Error(w, "no model "+id, http.StatusNotFound)
		return
	}
	m := list[i]
	hw, err := c.client.Hardware(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	layouts := [][2]string{{"", "Hardware default (" + string(hw.Layout) + ")"}, {"span", "Span all selected GPUs"}}
	backends := [][2]string{{"", "Hardware default (" + string(hw.Backend) + ")"}}
	for _, b := range hardware.ModelBackends(hw.Backend)[1:] {
		backends = append(backends, [2]string{string(b), string(b)})
	}
	for g := range hw.GPUs {
		layouts = append(layouts, [2]string{"gpu:" + strconv.Itoa(g), fmt.Sprintf("Pin to selected GPU %d", g)})
	}
	// The drafters come first. A plain model can draft only with
	// draft-simple, so the template puts them in a group of their own.
	var drafts, simple [][2]string
	for _, o := range list {
		if o.ID == m.ID || o.Settings.Embedding || o.Adapter {
			continue
		}
		if o.Drafter {
			label := o.ID
			if o.Meta != nil {
				if t := models.DrafterSpecType(o.Meta.Architecture); t != "" {
					label += " (" + t + ")"
				}
			}
			drafts = append(drafts, [2]string{o.ID, label})
		} else {
			simple = append(simple, [2]string{o.ID, o.ID})
		}
	}
	head := fmt.Sprintf("%s · %d file(s)", gib(m.Size), m.Shards)
	engineNote, engineCtx := "", m.Edge0Context(0)
	switch m.Engine {
	case models.EngineEdge0:
		head = fmt.Sprintf("%s · Edge0 model folder · native context %d tokens", gib(m.Size), m.Context)
		engineNote = "The Edge0 engine runs this model, not llama.cpp. A model that spans the GPUs runs as a layer split, and no other chat model runs beside it. A model pinned to one GPU leaves the other GPUs to other models."
	case models.EngineStrata:
		head = fmt.Sprintf("%s · Strata pack (%s)", gib(m.Size), m.Family)
		engineCtx = models.StrataContext(0)
		engineNote = "The Strata engine runs this model, not llama.cpp. A model that spans the GPUs splits its experts across them, and no other chat model runs beside it. A model pinned to one GPU leaves the other GPUs to other models."
		if m.Family != models.StrataInkling {
			engineNote = "The Strata engine runs this model, not llama.cpp. This engine runs on one GPU, so a spanning layout runs it on GPU 0."
		}
	}
	moe := false
	if m.Meta != nil {
		head += fmt.Sprintf(" · %s · native context %d tokens", m.Meta.Architecture, m.Meta.ContextLength)
		moe = m.Meta.ExpertCount > 0
	}
	switch {
	case m.Voice():
		head += fmt.Sprintf(" · %s model · audio projector %s · installed total %s", m.Kind, gib(m.VisionSize), gib(m.InstalledBytes()))
	case m.VisionPath != "":
		head += fmt.Sprintf(" · vision companion %s · installed total %s", gib(m.VisionSize), gib(m.InstalledBytes()))
	}
	if line := m.Measured.Line(); line != "" {
		head += " · measured " + line
	}
	spec := slices.DeleteFunc(slices.Clone(models.SpecTypes), func(s string) bool { return s == "none" })
	form := modelform.FromSettings(m.Settings)
	if posted != nil {
		form = *posted
	}
	type adapterRow struct {
		ID, Size, Scale string
		On              bool
	}
	var adapters []adapterRow
	for _, a := range client.AdapterChoices(list, m) {
		adapters = append(adapters, adapterRow{a.ID, sizeText(a.Size), form.AdapterScales[a.ID], slices.Contains(form.Adapters, a.ID)})
	}
	var advisors []string
	if rc, err := c.client.Router(r.Context()); err == nil {
		advisors = client.AdvisorChoices(rc)
	}
	data := pageData(r)
	if saveErr != nil {
		data["FlashError"] = saveErr.Error()
	}
	for k, v := range map[string]any{
		"Model": m, "Head": head, "Fit": fitText(&m), "Form": form, "Adapters": adapters,
		"AdapterExample": models.AdapterName(m.ID, "<adapter>"),
		"Layouts":        layouts, "Backends": backends, "Drafts": drafts, "SimpleDrafts": simple, "CacheTypes": models.CacheTypes, "Presets": models.Presets,
		"SpecTypes": spec, "MoE": moe, "Reasoning": reasoningControl(m), "Advisors": advisors,
		"VisionMemory":  gib(m.VisionWeights(models.Settings{})),
		"EngineContext": engineCtx, "EngineNote": engineNote,
		"StrataKVTypes": m.StrataKVTypes(), "StrataKVHelp": modelform.StrataKVHelp(m.Model), "StrataKVDefault": modelform.StrataKVDefault(m.Model),
		"StrataPrefill": m.Engine == models.EngineStrata && m.Family == models.StrataNemoChonk, "StrataPrefillHelp": modelform.StrataPrefillHelp,
	} {
		data[k] = v
	}
	status := http.StatusOK
	if saveErr != nil {
		status = http.StatusUnprocessableEntity
	}
	c.render(w, r, status, "model", data)
}

// formFromPost reads the settings form. The field names are the
// modelform.Form field names in lower case.
func formFromPost(r *http.Request) modelform.Form {
	v := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	sampling := samplingFormFromPost(r)
	return modelform.Form{
		Layout: v("layout"), CtxSize: v("ctxsize"), Parallel: v("parallel"), TensorSplit: v("tensorsplit"),
		Batch: v("batch"), UBatch: v("ubatch"), SplitMode: v("splitmode"), Backend: v("backend"),
		Embedding: r.PostFormValue("embedding") == "on", Hidden: r.PostFormValue("hidden") == "on",
		Vision:      v("vision"),
		Temperature: sampling.Temperature, TopK: sampling.TopK, TopP: sampling.TopP, MinP: sampling.MinP,
		RepeatPenalty: sampling.RepeatPenalty, PresencePenalty: sampling.PresencePenalty,
		SpecTypes: r.PostForm["spectypes"], DraftModel: v("draftmodel"), DraftMax: v("draftmax"), DraftMin: v("draftmin"),
		NgramModMin: v("ngrammodmin"), NgramModMax: v("ngrammodmax"), KVTypeK: v("kvtypek"), KVTypeV: v("kvtypev"),
		StrataKV: v("stratakv"), StrataPrefill: v("strataprefill"),
		MoELayers: v("moelayers"), MoECacheMiB: v("moecachemib"), Fit: v("fit"), Preset: sampling.Preset, Args: v("args"),
		ReasoningVar: v("reasoningvar"), Reasoning: v("reasoning"),
		Adapters: r.PostForm["adapters"], AdapterScales: adapterScales(r, r.PostForm["adapters"]),
	}
}

func samplingFormFromPost(r *http.Request) modelform.Form {
	v := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	return modelform.Form{
		Preset: v("preset"), Temperature: v("temperature"), TopK: v("topk"),
		TopP: v("topp"), MinP: v("minp"), RepeatPenalty: v("repeatpenalty"),
		PresencePenalty: v("presencepenalty"),
	}
}

// adapterScales reads the scale field of each ticked adapter.
func adapterScales(r *http.Request, ids []string) map[string]string {
	out := map[string]string{}
	for _, id := range ids {
		if s := strings.TrimSpace(r.PostFormValue("scale-" + id)); s != "" {
			out[id] = s
		}
	}
	return out
}

func reasoningControl(m client.Model) *models.ReasoningControl {
	if m.Meta == nil {
		return nil
	}
	return m.Meta.Reasoning
}

func (c *Console) saveModel(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := r.PostFormValue("id")
	form := formFromPost(r)
	s, err := form.Settings()
	if err != nil {
		c.modelForm(w, r, id, &form, err)
		return
	}
	res, err := c.client.SetModel(r.Context(), id, s)
	if err != nil {
		c.modelForm(w, r, id, &form, err)
		return
	}
	done := "saved " + id
	for _, is := range res.Issues {
		done += "; " + is.ID + ": " + is.Reason
	}
	c.back(w, r, "models", done, err)
}

func (c *Console) deleteModel(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	_, err := c.client.DeleteModel(r.Context(), id)
	c.back(w, r, "models", "deleted "+id, err)
}

func (c *Console) installVision(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id, repo := strings.TrimSpace(r.PostFormValue("id")), strings.TrimSpace(r.PostFormValue("repo"))
	_, err := c.client.InstallVision(r.Context(), id, repo)
	if err != nil {
		page := "models?" + url.Values{"vision_id": {id}, "vision_repo": {repo}}.Encode()
		c.back(w, r, page, "", fmt.Errorf("cannot install vision companion for %s: %w", id, err))
		return
	}
	c.back(w, r, "downloads", "vision companion for "+id+" queued; follow verification, progress and errors here", nil)
}

func (c *Console) measureModel(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	err := c.client.StartMeasure(r.Context(), id)
	c.back(w, r, "models", "measuring "+id+"; it unloads the running models, and the model's settings page shows the result", err)
}

func (c *Console) benchModel(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	err := c.client.StartBenchmark(r.Context(), id)
	c.back(w, r, "models", "benchmark of "+id+" queued; it unloads the running models and takes a few minutes", err)
}

// The optimizer. Each action goes back to the model's page.

func (c *Console) optimizeModel(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	err := c.client.StartOptimize(r.Context(), id, optimize.Profile(r.PostFormValue("profile")), r.PostFormValue("advisor"))
	c.back(w, r, "models/edit?id="+url.QueryEscape(id), "the optimizer for "+id+" started", err)
}

func (c *Console) cancelOptimize(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	err := c.client.CancelOptimize(r.Context(), id)
	c.back(w, r, "models/edit?id="+url.QueryEscape(id), "the optimizer for "+id+" stops after its current tool", err)
}

func (c *Console) applyOptimize(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	_, err := c.client.ApplyOptimize(r.Context(), id, r.PostFormValue("backend") == "on")
	c.back(w, r, "models/edit?id="+url.QueryEscape(id), "applied the optimizer's settings to "+id, err)
}

// Downloads.

func (c *Console) downloadsData(r *http.Request) map[string]any {
	data := pageData(r)
	jobs, err := c.client.Downloads(r.Context())
	if err != nil {
		data["Error"] = err.Error()
	}
	type row struct {
		ID, Repo, Variant, Status, Error, Progress string
		Done                                       bool
	}
	var rows []row
	for _, j := range jobs {
		p := ""
		if j.BytesTotal > 0 {
			p = fmt.Sprintf("%s of %s (%.0f%%)", gib(j.BytesDone), gib(j.BytesTotal), 100*float64(j.BytesDone)/float64(j.BytesTotal))
		}
		st := string(j.Status)
		rows = append(rows, row{ID: j.ID, Repo: j.Repo, Variant: j.Variant, Status: st, Error: j.Error, Progress: p,
			Done: st == "done" || st == "failed" || st == "canceled"})
	}
	data["Jobs"] = rows
	return data
}

func (c *Console) downloadsPage(w http.ResponseWriter, r *http.Request) {
	data := c.downloadsData(r)
	if tok, err := c.client.HuggingFace(r.Context()); err == nil {
		data["HF"] = tok
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		data["Query"] = q
		if hf.ValidRepo(q) {
			http.Redirect(w, r, Prefix+"downloads/repo?"+url.Values{"id": {q}}.Encode(), http.StatusSeeOther)
			return
		}
		res, err := c.client.Search(r.Context(), q)
		if err != nil {
			data["FlashError"] = err.Error()
		}
		data["Results"] = res
	}
	c.render(w, r, http.StatusOK, "downloads", data)
}

func (c *Console) downloadsLive(w http.ResponseWriter, r *http.Request) {
	c.renderBlock(w, r, http.StatusOK, "downloads", "jobs", c.downloadsData(r))
}

func (c *Console) repoPage(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	data := pageData(r)
	repo, err := c.client.Repo(r.Context(), id)
	if err != nil {
		data["FlashError"] = err.Error()
	}
	pools, _ := c.client.Pools(r.Context())
	type row struct {
		Name, Size, Fit string
		Shards          int
		// RAM is set for an Edge0 model folder: the system RAM it keeps.
		RAM string
		// Engine is the engine of a variant that llama.cpp does not run.
		Engine string
		Vision string
	}
	var rows []row
	for _, v := range repo.Variants {
		rw := row{Name: v.Name, Size: gib(v.Size), Fit: v.Fit, Shards: v.Shards, Engine: v.Engine}
		if v.VisionSize > 0 {
			rw.Vision = gib(v.VisionSize)
		}
		if v.Engine == models.EngineEdge0 {
			rw.RAM = gib(v.RAM)
		}
		rows = append(rows, rw)
	}
	data["ID"], data["Repo"], data["Variants"], data["Pools"] = id, repo, rows, pools.Pools
	data["VRAM"], data["RAM"] = gib(repo.VRAM), gib(repo.RAM)
	c.render(w, r, http.StatusOK, "repo", data)
}

func (c *Console) startDownload(w http.ResponseWriter, r *http.Request) {
	repo, variant := r.PostFormValue("repo"), r.PostFormValue("variant")
	_, err := c.client.Download(r.Context(), repo, r.PostFormValue("revision"), variant, r.PostFormValue("pool"))
	c.back(w, r, "downloads", "download of "+repo+" "+variant+" started", err)
}

func (c *Console) cancelDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	c.back(w, r, "downloads", "download cancelled", c.client.CancelDownload(r.Context(), id))
}

func (c *Console) retryDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("id")
	c.back(w, r, "downloads", "download restarted", c.client.RetryDownload(r.Context(), id))
}

func (c *Console) setHFToken(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(r.PostFormValue("token"))
	var err error
	if r.PostFormValue("clear") == "1" {
		_, err = c.client.ClearHuggingFaceToken(r.Context())
		c.back(w, r, "downloads", "Hugging Face token removed", err)
		return
	}
	_, err = c.client.SetHuggingFaceToken(r.Context(), tok)
	c.back(w, r, "downloads", "Hugging Face token saved", err)
}
