package console

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
)

func (c *Console) adapterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Prefix+"models/adapters", c.signedIn(c.adaptersPage))
	mux.HandleFunc("POST "+Prefix+"models/adapters/add", c.signedIn(c.addAdapter))
}

// sizeText is a size in MiB below 1 GiB, as most adapters are.
func sizeText(b int64) string {
	if b >= 1<<30 {
		return gib(b)
	}
	return fmt.Sprintf("%.0f MiB", float64(b)/(1<<20))
}

func (c *Console) adaptersPage(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	data := pageData(r)
	a, err := c.client.FindAdapters(r.Context(), id, r.URL.Query().Get("refresh") == "1")
	if err != nil {
		data["Error"] = err.Error()
	}
	var loaded []string
	if list, err := c.client.Models(r.Context()); err == nil {
		if i := slices.IndexFunc(list, func(m client.Model) bool { return m.ID == id }); i >= 0 {
			for _, l := range list[i].Settings.LoRA {
				loaded = append(loaded, l.Adapter)
			}
		}
	}
	data["ID"], data["Adapters"], data["Source"], data["Loaded"] = id, a.Adapters, a.Source, loaded
	data["Base"] = slices.ContainsFunc(a.Adapters, func(ad client.Adapter) bool { return ad.Match == "base" })
	data["Example"] = models.AdapterName(id, "<adapter>")
	c.render(w, r, http.StatusOK, "adapters", data)
}

// addAdapter adds an installed adapter to the model's adapters.
func (c *Console) addAdapter(w http.ResponseWriter, r *http.Request) {
	id, adapter := r.PostFormValue("id"), r.PostFormValue("adapter")
	page := "models/adapters?" + url.Values{"id": {id}}.Encode()
	list, err := c.client.Models(r.Context())
	if err != nil {
		c.back(w, r, page, "", err)
		return
	}
	i := slices.IndexFunc(list, func(m client.Model) bool { return m.ID == id })
	if i < 0 {
		c.back(w, r, page, "", fmt.Errorf("no model %s", id))
		return
	}
	s := list[i].Settings
	if slices.ContainsFunc(s.LoRA, func(l models.LoRA) bool { return l.Adapter == adapter }) {
		c.back(w, r, "models", id+" already loads "+adapter, nil)
		return
	}
	s.LoRA = append(slices.Clone(s.LoRA), models.LoRA{Adapter: adapter})
	res, err := c.client.SetModel(r.Context(), id, s)
	done := id + " loads " + adapter + "; clients call " + models.AdapterName(id, adapter)
	for _, is := range res.Issues {
		done += "; " + is.ID + ": " + is.Reason
	}
	if err != nil {
		c.back(w, r, page, "", err)
		return
	}
	c.back(w, r, "models", done, nil)
}
