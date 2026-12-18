package tui

import (
	"context"
	"fmt"
	"image/color"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/stacks"
)

type stacksLoaded struct {
	fits    []client.StackFit
	voices  []client.VoiceClip
	models  []client.Model
	running client.Running
	err     error
}

// stackPreviewed is the dry-run fit of an edited stack.
type stackPreviewed struct {
	name string
	st   stacks.Stack
	fit  client.StackFit
	err  error
}

type stackDone struct {
	what string
	err  error
}

// stacksView lists the model stacks, with the memory of each GPU, and
// edits them. An edit shows the new fit before it applies.
type stacksView struct {
	c       *client.Client
	fits    []client.StackFit
	voices  []client.VoiceClip
	models  []client.Model
	running client.Running
	loadErr error
	cursor  int

	form *huh.Form
	mode string // "edit" or "delete" while the form is open
	// The fields of the edit form. editing is the stack that the form
	// changes, or empty for a new stack.
	editing                                 string
	fName, fChat, fMinCtx, fVoices, fTransc string
	fParallel, fTranscParallel              string
	fCloning, fConfirm                      bool
	fSampling                               settingsForm

	// preview is the fit of the edited stack, which enter applies.
	preview *stackPreviewed
}

func newStacksView(c *client.Client) *stacksView { return &stacksView{c: c} }

func (v *stacksView) activate() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		fits, err := v.c.Stacks(ctx)
		if err != nil {
			return stacksLoaded{err: err}
		}
		voices, err := v.c.Voices(ctx)
		if err != nil {
			return stacksLoaded{err: err}
		}
		ms, err := v.c.Models(ctx)
		if err != nil {
			return stacksLoaded{err: err}
		}
		run, _ := v.c.Running(ctx)
		return stacksLoaded{fits: fits, voices: voices, models: ms, running: run}
	}
}

func (v *stacksView) capturing() bool { return v.form != nil }

func (v *stacksView) help() string {
	switch {
	case v.form != nil:
		return formHelp(false)
	case v.preview != nil && v.preview.fit.Fits:
		return "enter apply · e edit again · esc discard"
	case v.preview != nil:
		return "e edit again · esc discard"
	}
	h := "n new"
	if len(v.fits) > 0 {
		h = "↑/↓ select · e edit · l load · d delete · " + h
	}
	return h + " · r refresh"
}

func (v *stacksView) selected() (client.StackFit, bool) {
	if v.cursor < 0 || v.cursor >= len(v.fits) {
		return client.StackFit{}, false
	}
	return v.fits[v.cursor], true
}

func (v *stacksView) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case stacksLoaded:
		v.loadErr = msg.err
		if msg.err == nil {
			v.fits, v.voices, v.models, v.running = msg.fits, msg.voices, msg.models, msg.running
			v.cursor = min(v.cursor, max(len(v.fits)-1, 0))
		}
		return nil
	case stackPreviewed:
		if msg.err != nil {
			return tea.Batch(v.openForm(), note(false, "fit %s: %v", msg.name, msg.err))
		}
		v.preview = &msg
		return nil
	case stackDone:
		if msg.err != nil {
			return note(false, "%s: %v", msg.what, msg.err)
		}
		return tea.Batch(note(true, "%s", msg.what), v.activate())
	case tea.KeyPressMsg:
		if v.form != nil {
			if msg.String() == "esc" {
				v.form = nil
				return note(false, "changes discarded")
			}
			break
		}
		if v.preview != nil {
			return v.previewKey(msg.String())
		}
		return v.listKey(msg.String())
	}
	if v.form == nil {
		return nil
	}
	m, cmd := v.form.Update(msg)
	v.form = m.(*huh.Form)
	switch v.form.State {
	case huh.StateCompleted:
		v.form = nil
		if v.mode == "delete" {
			return tea.Batch(cmd, v.remove())
		}
		return tea.Batch(cmd, v.fit())
	case huh.StateAborted:
		v.form = nil
	}
	return cmd
}

func (v *stacksView) listKey(k string) tea.Cmd {
	switch k {
	case "up", "k":
		v.cursor = max(v.cursor-1, 0)
	case "down", "j":
		v.cursor = min(v.cursor+1, max(len(v.fits)-1, 0))
	case "r":
		return v.activate()
	case "n":
		return v.editForm(nil)
	case "e", "enter":
		if f, ok := v.selected(); ok {
			return v.editForm(&f)
		}
	case "l":
		if f, ok := v.selected(); ok {
			name := f.Name
			return call(func(ctx context.Context) (struct{}, error) { return struct{}{}, v.c.LoadStack(ctx, name) },
				func(_ struct{}, err error) tea.Msg {
					return stackDone{"loading the members of " + name + "; the first load stops the models that cannot run with them", err}
				})
		}
	case "d":
		if f, ok := v.selected(); ok {
			v.mode, v.editing, v.fConfirm = "delete", f.Name, false
			v.form = huh.NewForm(huh.NewGroup(huh.NewConfirm().Title("Delete the stack " + f.Name + "?").
				Description("The models stay installed. A client that names the stack gets an error.").
				Affirmative("Delete").Negative("Keep").Value(&v.fConfirm))).WithShowHelp(false)
			return v.form.Init()
		}
	}
	return nil
}

func (v *stacksView) previewKey(k string) tea.Cmd {
	p := v.preview
	switch k {
	case "esc":
		v.preview = nil
		return note(false, "changes discarded")
	case "e":
		v.preview = nil
		return v.openForm()
	case "enter":
		if !p.fit.Fits {
			return nil
		}
		v.preview = nil
		name, st := p.name, p.st
		return call(func(ctx context.Context) (client.ApplyResult, error) { return v.c.SetStack(ctx, name, st) },
			func(_ client.ApplyResult, err error) tea.Msg { return stackDone{"stack " + name + " saved", err} })
	}
	return nil
}

func (v *stacksView) remove() tea.Cmd {
	if !v.fConfirm {
		return note(false, "the stack stays")
	}
	name := v.editing
	return call(func(ctx context.Context) (client.ApplyResult, error) { return v.c.DeleteStack(ctx, name) },
		func(_ client.ApplyResult, err error) tea.Msg { return stackDone{"stack " + name + " deleted", err} })
}

// editForm fills the form from a stack, or empties it for a new one.
func (v *stacksView) editForm(f *client.StackFit) tea.Cmd {
	v.editing, v.fName, v.fChat, v.fMinCtx, v.fVoices, v.fTransc, v.fCloning = "", "", "", "", "", "", false
	v.fParallel, v.fTranscParallel = "", ""
	v.fSampling = settingsForm{}
	if f != nil {
		st := f.Stack
		v.editing, v.fName, v.fChat, v.fTransc, v.fCloning = f.Name, f.Name, st.Chat, st.Transcription, st.VoiceCloning
		v.fVoices = client.FormatVoices(st.Speech)
		v.fSampling = formFromSettings(models.Settings{Preset: st.Preset, Sampling: st.Sampling})
		if st.MinCtx > 0 {
			v.fMinCtx = strconv.Itoa(st.MinCtx)
		}
		if st.Parallel > 0 {
			v.fParallel = strconv.Itoa(st.Parallel)
		}
		if st.TranscriptionParallel > 0 {
			v.fTranscParallel = strconv.Itoa(st.TranscriptionParallel)
		}
	}
	return v.openForm()
}

// modelOptions are the installed models of one kind that a stack can use.
func (v *stacksView) modelOptions(kind string, none bool) []huh.Option[string] {
	var opts []huh.Option[string]
	if none {
		opts = append(opts, huh.NewOption("none", ""))
	}
	for _, m := range v.models {
		if m.Kind != kind || m.Part() || m.Settings.Embedding {
			continue
		}
		label := m.ID
		if line := m.Measured.Line(); line != "" {
			label += "  " + mutedSty.Render(line)
		}
		opts = append(opts, huh.NewOption(label, m.ID))
	}
	return opts
}

func (v *stacksView) openForm() tea.Cmd {
	v.mode = "edit"
	var speech, clips []string
	for _, m := range v.models {
		if m.Kind == models.KindSpeech {
			speech = append(speech, m.ID+" ("+m.SlotHint()+")")
		}
	}
	for _, c := range v.voices {
		clips = append(clips, c.Name)
	}
	voiceHelp := "name=model@speaker:slots, with a comma between voices. The first voice is the default. Speaker and :slots are optional; omitted or 0 slots inherit the model setting. Examples: default=vox@bob:2, second=vox:2."
	voiceHelp += "\nSpeech models: " + listOrNone(speech) + "\nReference clips: " + listOrNone(clips)
	var fields []huh.Field
	if v.editing == "" {
		fields = append(fields, huh.NewInput().Title("Stack name").
			Description("Clients send it as the model. Lowercase letters, digits and dashes.").
			Value(&v.fName).Validate(func(s string) error {
			if err := stacks.ValidName(strings.TrimSpace(s)); err != nil {
				return err
			}
			if slices.ContainsFunc(v.fits, func(f client.StackFit) bool { return f.Name == strings.TrimSpace(s) }) {
				return fmt.Errorf("a stack has this name: edit it instead")
			}
			return nil
		}))
	}
	fields = append(fields,
		huh.NewSelect[string]().Title("Chat model").Options(v.modelOptions("", false)...).Value(&v.fChat),
		v.parallelField("Parallel requests · chat", &v.fChat, &v.fParallel),
		huh.NewInput().Title("Smallest chat context per request").
			Description("llama.cpp splits the context across slots. Strata uses the full context per slot. Empty for no minimum.").
			Value(&v.fMinCtx).Validate(numberCheck(true)),
		huh.NewInput().Title("Speech voices").Description(voiceHelp).Value(&v.fVoices).
			Validate(func(s string) error { _, err := v.parseVoices(s); return err }),
		huh.NewSelect[string]().Title("Transcription model").Options(v.modelOptions(models.KindTranscription, true)...).Value(&v.fTransc),
		v.parallelField("Parallel requests · transcription", &v.fTransc, &v.fTranscParallel),
		huh.NewConfirm().Title("Take a client's own reference clip?").
			Description("A client also needs voice_cloning. The owner's speaker clips work without it.").
			Affirmative("Yes").Negative("No").Value(&v.fCloning),
	)
	fields = append(fields, samplingFields(func() client.Model { return v.stackModel(v.fChat) }, &v.fSampling, true, &v.fChat)...)
	v.form = huh.NewForm(huh.NewGroup(fields...)).WithShowHelp(false)
	return v.form.Init()
}

func (v *stacksView) parallelField(title string, model, value *string) *huh.Input {
	return huh.NewInput().Title(title).Placeholder("inherit model setting").Value(value).
		DescriptionFunc(func() string {
			if *model == "" {
				return "Empty or 0 inherits the individual model setting. Select a model to see its limits."
			}
			return "Empty or 0 inherits the individual model setting. " + v.stackModel(*model).SlotHint()
		}, model).
		Validate(func(s string) error { return slotsCheck(v.stackModel(*model), s) })
}

func listOrNone(list []string) string {
	if len(list) == 0 {
		return "none installed"
	}
	return strings.Join(list, ", ")
}

// fit sends the form to the dry-run fit.
func (v *stacksView) fit() tea.Cmd {
	name := strings.TrimSpace(v.fName)
	reject := func(err error) tea.Cmd {
		return func() tea.Msg { return stackPreviewed{name: name, err: err} }
	}
	voices, err := v.parseVoices(v.fVoices)
	if err != nil {
		return reject(err)
	}
	st := stacks.Stack{Chat: v.fChat, Speech: voices, Transcription: v.fTransc, VoiceCloning: v.fCloning}
	if s := strings.TrimSpace(v.fMinCtx); s != "" {
		st.MinCtx, _ = strconv.Atoi(s)
	}
	if err := slotsCheck(v.stackModel(v.fChat), v.fParallel); err != nil {
		return reject(fmt.Errorf("chat: %w", err))
	}
	if err := slotsCheck(v.stackModel(v.fTransc), v.fTranscParallel); err != nil {
		return reject(fmt.Errorf("transcription: %w", err))
	}
	st.Parallel, _ = strconv.Atoi(strings.TrimSpace(v.fParallel))
	st.TranscriptionParallel, _ = strconv.Atoi(strings.TrimSpace(v.fTranscParallel))
	sampling, err := v.fSampling.Settings()
	if err != nil {
		return reject(err)
	}
	if sampling.Preset != "" && v.stackModel(v.fChat).Engine == models.EngineEdge0 {
		return reject(fmt.Errorf("Edge0 does not support sampling presets"))
	}
	if err := v.stackModel(v.fChat).CheckSampling(sampling.Sampling); err != nil {
		return reject(err)
	}
	st.Preset, st.Sampling = sampling.Preset, sampling.Sampling
	return call(func(ctx context.Context) (client.StackFit, error) { return v.c.FitStack(ctx, name, st) },
		func(f client.StackFit, err error) tea.Msg {
			return stackPreviewed{name: name, st: st, fit: f, err: err}
		})
}

func (v *stacksView) stackModel(id string) client.Model {
	for _, m := range v.models {
		if m.ID == id {
			return m
		}
	}
	return client.Model{}
}

func (v *stacksView) parseVoices(value string) ([]stacks.Voice, error) {
	voices, err := client.ParseVoices(value)
	if err != nil {
		return nil, err
	}
	for _, voice := range voices {
		if err := v.stackModel(voice.Model).CheckSlots(voice.Parallel); err != nil {
			return nil, fmt.Errorf("voice %s: %w", voice.Name, err)
		}
	}
	return voices, nil
}

const barWidth = 40

// gpuBar draws the memory of one GPU in a stack: the embedding models,
// the voice members, the chat model and the free memory.
func gpuBar(g client.StackGPU) string {
	if g.Total <= 0 {
		return ""
	}
	cells := func(b int64) int { return int((b*barWidth + g.Total/2) / g.Total) }
	e, vo, c := cells(g.Embedding), cells(g.Voice), cells(g.Chat)
	if over := e + vo + c - barWidth; over > 0 {
		c = max(c-over, 0)
	}
	free := barWidth - e - vo - c
	seg := func(n int, r string, col color.Color) string {
		return lipgloss.NewStyle().Foreground(col).Render(strings.Repeat(r, n))
	}
	return fmt.Sprintf("GPU %d %s%s%s%s %4.1f/%.1f GiB", g.Index,
		seg(e, "E", lipgloss.Color("#7aa2f7")), seg(vo, "V", lipgloss.Color("#bb9af7")), seg(c, "C", accent), mutedSty.Render(strings.Repeat("·", free)),
		float64(g.Total-g.Free())/(1<<30), float64(g.Total)/(1<<30))
}

// fitText draws one stack fit: its state, its bars and its members.
func (v *stacksView) fitText(f client.StackFit, sel bool) string {
	var b strings.Builder
	name := f.Name
	if sel {
		name = selSty.Render("> " + name)
	} else {
		name = "  " + name
	}
	state := goodSty.Render("fits")
	if !f.Fits {
		state = badSty.Render("does not fit")
	}
	loaded := 0
	for _, m := range f.Members {
		if v.running.State(m.Entry) == "ready" {
			loaded++
		}
	}
	fmt.Fprintf(&b, "%s  %s", name, state)
	if loaded > 0 {
		fmt.Fprintf(&b, "  %s", goodSty.Render(fmt.Sprintf("%d of %d members loaded", loaded, len(f.Members))))
	}
	b.WriteString("\n")
	if f.Error != "" {
		b.WriteString("    " + badSty.Render(f.Error) + "\n")
	}
	if sampling := summary(models.Settings{Preset: f.Stack.Preset, Sampling: f.Stack.Sampling}); sampling != "" {
		b.WriteString("    Chat sampling overrides: " + sampling + "\n")
	}
	if line := f.CtxLine(); line != "" {
		b.WriteString("    " + line + "\n")
	}
	for _, g := range f.GPUs {
		b.WriteString("    " + gpuBar(g) + "\n")
	}
	for _, m := range f.Members {
		b.WriteString("    " + m.Line() + "\n")
	}
	for _, n := range f.Notes {
		b.WriteString("    " + mutedSty.Render(n) + "\n")
	}
	return b.String()
}

func (v *stacksView) render(int) string {
	if v.form != nil {
		return v.form.View()
	}
	var b strings.Builder
	if v.loadErr != nil {
		b.WriteString(badSty.Render("API error: "+v.loadErr.Error()) + "\n")
	}
	if p := v.preview; p != nil {
		b.WriteString(titleSty.Render("New fit of "+p.name) + "\n\n")
		b.WriteString(v.fitText(p.fit, false) + "\n")
		if p.fit.Fits {
			b.WriteString(mutedSty.Render("  Press enter to save and apply. Nothing changed yet.") + "\n")
		} else {
			b.WriteString(badSty.Render("  This stack cannot apply. Press e to change it.") + "\n")
		}
		return b.String()
	}
	b.WriteString(titleSty.Render("Model stacks") + "\n")
	b.WriteString(mutedSty.Render("  A stack runs a chat model and its voice models together under one name. E embedding · V voice · C chat · free") + "\n\n")
	if len(v.fits) == 0 {
		b.WriteString(mutedSty.Render("  No stacks yet. Press n to make one.") + "\n")
	}
	for i, f := range v.fits {
		b.WriteString(v.fitText(f, i == v.cursor) + "\n")
	}
	if len(v.voices) > 0 {
		b.WriteString(titleSty.Render("Reference clips") + "\n")
		for _, c := range v.voices {
			used := mutedSty.Render("not used")
			if len(c.UsedBy) > 0 {
				used = "used by " + strings.Join(c.UsedBy, ", ")
			}
			fmt.Fprintf(&b, "  %-16s %s %.1f s  %s\n", c.Name, c.Format, c.Seconds, used)
		}
		b.WriteString(mutedSty.Render("  Add a clip in the web console, or with PUT /system/voices/{name}.") + "\n")
	}
	return b.String()
}

func (v *stacksView) clickForm(line, x int) tea.Cmd { return formClick(v.form, line, x) }
