package tui

import (
	"context"
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
)

// The steps of the adapter finder, after "A" on a model.
const (
	adapterPick    = "pick"    // choose an adapter from the search
	adapterVariant = "variant" // choose the file to download
	adapterAdd     = "add"     // confirm that the model loads an installed adapter
)

type adaptersFound struct {
	id  string
	a   client.Adapters
	err error
}

type adapterRepo struct {
	pick client.Adapter
	repo client.Repo
	err  error
}

// adapterFlow is the state of the adapter finder for one model.
type adapterFlow struct {
	step    string
	target  client.Model
	found   []client.Adapter
	choice  int
	pick    client.Adapter
	repo    client.Repo
	variant string
	confirm bool
}

func mib(b int64) string {
	if b >= 1<<30 {
		return gib(b)
	}
	return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
}

func (v *modelsView) findAdapters(m client.Model, refresh bool) tea.Cmd {
	switch {
	case m.Part():
		return note(false, "%s is a drafter or an adapter; select the model that loads it", m.ID)
	case m.Engine != "":
		return note(false, "the %s engine cannot load adapters; only llama.cpp models can", m.Engine)
	}
	id := m.ID
	return tea.Batch(note(true, "searching Hugging Face for LoRA adapters of %s", id), func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		a, err := v.c.FindAdapters(ctx, id, refresh)
		return adaptersFound{id, a, err}
	})
}

// adapterPickForm lists the adapters of the search.
func (v *modelsView) adapterPickForm(m client.Model, a client.Adapters) tea.Cmd {
	v.aflow = &adapterFlow{step: adapterPick, target: m, found: a.Adapters}
	opts := make([]huh.Option[int], len(a.Adapters))
	for i, ad := range a.Adapters {
		label := fmt.Sprintf("%s · %d downloads", ad.Repo, ad.Downloads)
		if ad.Harness {
			label += " · agent harness"
		}
		if ad.Match == "base" {
			label += " · for the base model " + ad.Base
		}
		if ad.Installed != "" {
			label += " · installed"
		}
		opts[i] = huh.NewOption(label, i)
	}
	desc := "An adapter changes how the model answers, such as for one agent harness. It loads with the model,\n" +
		"and a client turns it on with the model name " + models.AdapterName(m.ID, "<adapter>") + "."
	if slices.ContainsFunc(a.Adapters, func(ad client.Adapter) bool { return ad.Match == "base" }) {
		desc += "\nAn adapter for the base model loads only when the shapes match, and Sibyl checks them."
	}
	v.form = huh.NewForm(huh.NewGroup(
		huh.NewSelect[int]().Title("LoRA adapters for " + m.ID).Description(desc).Options(opts...).
			Value(&v.aflow.choice).Height(min(len(opts), 12) + 4),
	)).WithShowHelp(false)
	return v.form.Init()
}

// adapterVariantForm lists the files of the chosen repository. The
// smallest file is the first choice: a repository often holds the adapter
// and copies of the model with the adapter merged in.
func (v *modelsView) adapterVariantForm(r client.Repo) tea.Cmd {
	v.aflow.step, v.aflow.repo = adapterVariant, r
	opts := make([]huh.Option[string], len(r.Variants))
	var smallest int64
	for i, vr := range r.Variants {
		opts[i] = huh.NewOption(fmt.Sprintf("%s · %s", vr.Name, mib(vr.Size)), vr.Name)
		if i == 0 || vr.Size < smallest {
			smallest, v.aflow.variant = vr.Size, vr.Name
		}
	}
	v.form = huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().Title("Download a file of " + r.Repo).
			Description("The adapter is the small file. A file the size of a model has the adapter merged in,\n" +
				"and Sibyl lists it as a model of its own. After the download, press A on " + v.aflow.target.ID + " again.").
			Options(opts...).Value(&v.aflow.variant),
	)).WithShowHelp(false)
	return v.form.Init()
}

// adapterAddForm asks to add an installed adapter to the model.
func (v *modelsView) adapterAddForm(ad client.Adapter) tea.Cmd {
	v.aflow.step, v.aflow.confirm = adapterAdd, true
	v.form = huh.NewForm(huh.NewGroup(
		huh.NewConfirm().Title("Load " + ad.Installed + " with " + v.aflow.target.ID + "?").
			Description("Clients then call " + models.AdapterName(v.aflow.target.ID, ad.Installed) + ". " +
				"The model reloads at its next request.").
			Affirmative("Add").Negative("Cancel").Value(&v.aflow.confirm),
	)).WithShowHelp(false)
	return v.form.Init()
}

// submitAdapterFlow acts on the answer of the current finder step.
func (v *modelsView) submitAdapterFlow() tea.Cmd {
	fl := v.aflow
	id := fl.target.ID
	switch fl.step {
	case adapterPick:
		if fl.choice < 0 || fl.choice >= len(fl.found) {
			v.aflow = nil
			return nil
		}
		fl.pick = fl.found[fl.choice]
		if fl.pick.Installed != "" {
			return v.adapterAddForm(fl.pick)
		}
		pick := fl.pick
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			r, err := v.c.Repo(ctx, pick.Repo)
			return adapterRepo{pick, r, err}
		}
	case adapterVariant:
		repo, rev, variant := fl.repo.Repo, fl.repo.Revision, fl.variant
		v.aflow = nil
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := v.c.Download(ctx, repo, rev, variant, ""); err != nil {
				return noteMsg{"download " + repo + ": " + err.Error(), false}
			}
			return noteMsg{"downloading " + variant + "; when it finishes, press A on " + id + " to add it", true}
		}
	case adapterAdd:
		v.aflow = nil
		if !fl.confirm {
			return note(false, "%s does not load %s", id, fl.pick.Installed)
		}
		s := fl.target.Settings
		if slices.ContainsFunc(s.LoRA, func(l models.LoRA) bool { return l.Adapter == fl.pick.Installed }) {
			return note(true, "%s already loads %s", id, fl.pick.Installed)
		}
		s.LoRA = append(slices.Clone(s.LoRA), models.LoRA{Adapter: fl.pick.Installed})
		return call(func(ctx context.Context) (client.ApplyResult, error) { return v.c.SetModel(ctx, id, s) },
			func(r client.ApplyResult, err error) tea.Msg { return modelSaved{id, r, err} })
	}
	v.aflow = nil
	return nil
}

// updateAdapterFlow handles the messages of the adapter finder. ok is
// false for any other message.
func (v *modelsView) updateAdapterFlow(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case adaptersFound:
		if msg.err != nil {
			return note(false, "adapters of %s: %v", msg.id, msg.err), true
		}
		i := slices.IndexFunc(v.list, func(m client.Model) bool { return m.ID == msg.id })
		if i < 0 {
			return nil, true
		}
		if len(msg.a.Adapters) == 0 {
			return note(false, "Hugging Face has no GGUF LoRA adapter for %s or its base models", msg.id), true
		}
		return v.adapterPickForm(v.list[i], msg.a), true
	case adapterRepo:
		if msg.err != nil {
			v.aflow = nil
			return note(false, "%s: %v", msg.pick.Repo, msg.err), true
		}
		if v.aflow == nil || len(msg.repo.Variants) == 0 {
			v.aflow = nil
			return note(false, "%s has no complete GGUF file", msg.pick.Repo), true
		}
		return v.adapterVariantForm(msg.repo), true
	}
	return nil, false
}
