package console

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/modelform"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/stacks"
)

func (c *Console) stackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Prefix+"stacks", c.signedIn(c.stacksPage))
	mux.HandleFunc("GET "+Prefix+"stacks/edit", c.signedIn(c.stackPage))
	mux.HandleFunc("POST "+Prefix+"stacks/fit", c.signedIn(c.fitStack))
	mux.HandleFunc("POST "+Prefix+"stacks/save", c.signedIn(c.saveStack))
	mux.HandleFunc("POST "+Prefix+"stacks/delete", c.signedIn(c.deleteStack))
	mux.HandleFunc("POST "+Prefix+"stacks/load", c.signedIn(c.loadStack))
	mux.HandleFunc("POST "+Prefix+"stacks/voice", c.signedIn(c.uploadVoice))
	mux.HandleFunc("POST "+Prefix+"stacks/voice/delete", c.signedIn(c.deleteVoice))
}

// bar is one segment of a GPU bar, in percent of the GPU's memory. The
// page draws it as an SVG rectangle, because the CSP forbids inline
// styles.
type bar struct {
	Class      string
	X, W       float64
	Label      string
	Bytes      int64
	BytesLabel string
}

// gpuRow is the memory of one GPU in a stack.
type gpuRow struct {
	Index      int
	Bars       []bar
	Used, Size string
}

func gpuRows(gs []client.StackGPU) []gpuRow {
	rows := make([]gpuRow, 0, len(gs))
	for _, g := range gs {
		if g.Total <= 0 {
			continue
		}
		row := gpuRow{Index: g.Index, Used: gib(g.Total - g.Free()), Size: gib(g.Total)}
		x := 0.0
		for _, s := range []struct {
			class, label string
			b            int64
		}{{"seg-e", "embedding", g.Embedding}, {"seg-v", "voice", g.Voice}, {"seg-c", "chat", g.Chat}} {
			if s.b <= 0 {
				continue
			}
			w := min(float64(s.b)*100/float64(g.Total), 100-x)
			row.Bars = append(row.Bars, bar{Class: s.class, X: x, W: w, Label: s.label, Bytes: s.b, BytesLabel: gib(s.b)})
			x += w
		}
		rows = append(rows, row)
	}
	return rows
}

// stackView is one stack on the page.
type stackView struct {
	client.StackFit
	GPURows []gpuRow
	Loaded  int
}

func viewOf(f client.StackFit, run client.Running) stackView {
	v := stackView{StackFit: f, GPURows: gpuRows(f.GPUs)}
	for _, m := range f.Members {
		if run.State(m.Entry) == "ready" {
			v.Loaded++
		}
	}
	return v
}

func (c *Console) stacksPage(w http.ResponseWriter, r *http.Request) {
	data := pageData(r)
	fits, err := c.client.Stacks(r.Context())
	if err != nil {
		data["Error"] = err.Error()
	}
	voices, err := c.client.Voices(r.Context())
	if err != nil {
		data["Error"] = err.Error()
	}
	run, _ := c.client.Running(r.Context())
	views := make([]stackView, len(fits))
	for i, f := range fits {
		views[i] = viewOf(f, run)
	}
	data["Stacks"], data["Voices"] = views, voices
	c.render(w, r, http.StatusOK, "stacks", data)
}

// voiceRow is one row of speech voices in the edit form.
type voiceRow struct {
	Index         int
	ParallelValue string
	stacks.Voice
}

// stackForm fills the data of the edit page: the stack, the choices of
// models and clips, and a preview fit if one ran.
func (c *Console) stackForm(r *http.Request, data map[string]any, name string, isNew bool, st stacks.Stack) {
	data["Name"], data["New"], data["Stack"] = name, isNew, st
	data["StackSampling"], data["Presets"] = true, models.Presets
	data["Form"] = modelform.FromSettings(models.Settings{Preset: st.Preset, Sampling: st.Sampling})
	if r.Method == http.MethodPost {
		data["Form"] = samplingFormFromPost(r)
	}
	value := func(field string, n int) string {
		if r.Method == http.MethodPost {
			return r.PostFormValue(field)
		}
		if n == 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	data["MinCtx"] = value("min_ctx", st.MinCtx)
	data["Parallel"] = value("parallel", st.Parallel)
	data["TranscriptionParallel"] = value("transcription_parallel", st.TranscriptionParallel)
	rows := make([]voiceRow, 0, max(len(st.Speech)+1, 3))
	if r.Method == http.MethodPost {
		count, _ := strconv.Atoi(r.PostFormValue("rows"))
		for i := range max(3, min(count, 16)) {
			rows = append(rows, voiceRow{Index: i,
				ParallelValue: value(fmt.Sprintf("voice_parallel_%d", i), 0),
				Voice: stacks.Voice{Name: r.PostFormValue(fmt.Sprintf("voice_name_%d", i)),
					Model:   r.PostFormValue(fmt.Sprintf("voice_model_%d", i)),
					Speaker: r.PostFormValue(fmt.Sprintf("voice_speaker_%d", i))}})
		}
	} else {
		for i, v := range st.Speech {
			rows = append(rows, voiceRow{Index: i, Voice: v, ParallelValue: value(fmt.Sprintf("voice_parallel_%d", i), v.Parallel)})
		}
	}
	for len(rows) < max(len(st.Speech)+1, 3) {
		rows = append(rows, voiceRow{Index: len(rows)})
	}
	data["Rows"] = rows
	list, err := c.client.Models(r.Context())
	if err != nil {
		data["Error"] = err.Error()
	}
	var chat, speech, transc []client.Model
	for _, m := range list {
		if m.Part() || m.Settings.Embedding {
			continue
		}
		switch m.Kind {
		case "":
			chat = append(chat, m)
		case models.KindSpeech:
			speech = append(speech, m)
		case models.KindTranscription:
			transc = append(transc, m)
		}
	}
	data["Chat"], data["Speech"], data["Transcription"] = chat, speech, transc
	voices, _ := c.client.Voices(r.Context())
	data["Clips"] = voices
}

func (c *Console) stackPage(w http.ResponseWriter, r *http.Request) {
	data := pageData(r)
	name := r.URL.Query().Get("name")
	var st stacks.Stack
	if name != "" {
		fits, err := c.client.Stacks(r.Context())
		if err != nil {
			data["Error"] = err.Error()
		}
		found := false
		for _, f := range fits {
			if f.Name == name {
				st, found = f.Stack, true
			}
		}
		if !found && err == nil {
			http.NotFound(w, r)
			return
		}
	}
	c.stackForm(r, data, name, name == "", st)
	c.render(w, r, http.StatusOK, "stack", data)
}

// readStackForm reads the name and the stack from the edit form.
func readStackForm(r *http.Request) (string, bool, stacks.Stack, error) {
	if err := r.ParseForm(); err != nil {
		return "", false, stacks.Stack{}, err
	}
	name, isNew := strings.TrimSpace(r.PostFormValue("name")), r.PostFormValue("new") == "1"
	st := stacks.Stack{Chat: r.PostFormValue("chat"), Transcription: r.PostFormValue("transcription"),
		VoiceCloning: r.PostFormValue("voice_cloning") == "on"}
	var formErr error
	number := func(field, label string) int {
		s := strings.TrimSpace(r.PostFormValue(field))
		if s == "" {
			return 0
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			if formErr == nil {
				formErr = fmt.Errorf("%s: write a non-negative whole number", label)
			}
			return 0
		}
		return n
	}
	st.MinCtx = number("min_ctx", "smallest chat context per request")
	st.Parallel = number("parallel", "chat parallel requests")
	st.TranscriptionParallel = number("transcription_parallel", "transcription parallel requests")
	rows, _ := strconv.Atoi(r.PostFormValue("rows"))
	for i := range min(rows, 16) {
		v := stacks.Voice{Name: strings.TrimSpace(r.PostFormValue(fmt.Sprintf("voice_name_%d", i))),
			Model:    r.PostFormValue(fmt.Sprintf("voice_model_%d", i)),
			Speaker:  r.PostFormValue(fmt.Sprintf("voice_speaker_%d", i)),
			Parallel: number(fmt.Sprintf("voice_parallel_%d", i), fmt.Sprintf("voice %d parallel requests", i+1))}
		if v.Name == "" && v.Model == "" && v.Speaker == "" && strings.TrimSpace(r.PostFormValue(fmt.Sprintf("voice_parallel_%d", i))) == "" {
			continue
		}
		st.Speech = append(st.Speech, v)
	}
	sampling, err := samplingFormFromPost(r).Settings()
	st.Preset, st.Sampling = sampling.Preset, sampling.Sampling
	if formErr == nil {
		formErr = err
	}
	return name, isNew, st, formErr
}

// fitStack shows the fit of the form's stack, and saves nothing.
func (c *Console) fitStack(w http.ResponseWriter, r *http.Request) {
	data := pageData(r)
	name, isNew, st, err := readStackForm(r)
	if err == nil {
		var f client.StackFit
		if f, err = c.client.FitStack(r.Context(), name, st); err == nil {
			run, _ := c.client.Running(r.Context())
			v := viewOf(f, run)
			data["Preview"] = &v
		}
	}
	if err != nil {
		data["FlashError"] = err.Error()
	}
	c.stackForm(r, data, name, isNew, st)
	c.render(w, r, http.StatusOK, "stack", data)
}

func (c *Console) saveStack(w http.ResponseWriter, r *http.Request) {
	name, isNew, st, err := readStackForm(r)
	if err == nil {
		_, err = c.client.SetStack(r.Context(), name, st)
	}
	if err != nil {
		data := pageData(r)
		data["FlashError"] = err.Error()
		c.stackForm(r, data, name, isNew, st)
		c.render(w, r, http.StatusUnprocessableEntity, "stack", data)
		return
	}
	c.back(w, r, "stacks", "stack "+name+" saved and applied", nil)
}

func (c *Console) deleteStack(w http.ResponseWriter, r *http.Request) {
	name := r.PostFormValue("name")
	_, err := c.client.DeleteStack(r.Context(), name)
	c.back(w, r, "stacks", "stack "+name+" deleted", err)
}

func (c *Console) loadStack(w http.ResponseWriter, r *http.Request) {
	name := r.PostFormValue("name")
	err := c.client.LoadStack(r.Context(), name)
	c.back(w, r, "stacks", "loading the members of "+name+"; the first load stops the models that cannot run with them", err)
}

// uploadVoice stores a reference clip from a file field.
func (c *Console) uploadVoice(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, stacks.MaxClipBytes+1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		c.back(w, r, "stacks", "", fmt.Errorf("read the upload: %w", err))
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	f, _, err := r.FormFile("clip")
	if err != nil {
		c.back(w, r, "stacks", "", fmt.Errorf("choose a WAV or MP3 file"))
		return
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err == nil {
		var clip client.VoiceClip
		if clip, err = c.client.SetVoice(r.Context(), name, b); err == nil {
			c.back(w, r, "stacks", fmt.Sprintf("clip %s saved: %s, %.1f s", clip.Name, clip.Format, clip.Seconds), nil)
			return
		}
	}
	c.back(w, r, "stacks", "", err)
}

func (c *Console) deleteVoice(w http.ResponseWriter, r *http.Request) {
	name := r.PostFormValue("name")
	err := c.client.DeleteVoice(r.Context(), name)
	c.back(w, r, "stacks", "clip "+name+" deleted", err)
}
