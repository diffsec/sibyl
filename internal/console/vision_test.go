package console

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
)

func TestVisionModelSettings(t *testing.T) {
	off, on := false, true
	for _, engine := range []string{"", models.EngineStrata} {
		for _, preference := range []*bool{nil, &off, &on} {
			name := engine + "/auto"
			if preference != nil {
				name = engine + "/" + strconv.FormatBool(*preference)
			}
			t.Run(name, func(t *testing.T) {
				h := newHarness(t)
				m := client.Model{Model: models.Model{ID: "vl", Engine: engine, Family: models.StrataInkling, Size: 8 << 30,
					VisionPath: "vision.gguf", VisionSize: 1 << 30}, Settings: models.Settings{Vision: preference}}
				h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/models" {
						_ = json.NewEncoder(w).Encode([]client.Model{m})
						return
					}
					if r.Method == http.MethodPut && r.URL.Path == "/models/vl" {
						if err := json.NewDecoder(r.Body).Decode(&m.Settings); err != nil {
							t.Error(err)
						}
						_, _ = w.Write([]byte(`{}`))
						return
					}
					h.api.ServeHTTP(w, r)
				})}
				h.login()
				page := h.do("GET", "/console/models/edit?id=vl", nil, false).Body.String()
				value := ""
				if preference != nil {
					value = strconv.FormatBool(*preference)
				}
				for _, want := range []string{`<select name="vision">`, `value="` + value + `" selected`, "installed total 9.0 GiB", "extra GPU memory"} {
					if !strings.Contains(page, want) {
						t.Errorf("form lacks %q", want)
					}
				}
				w := h.do("POST", "/console/models/edit", url.Values{"id": {"vl"}, "vision": {value}, "layout": {"gpu:0"}}, true)
				if !strings.Contains(w.Header().Get("Location"), "done=saved+vl") {
					t.Fatalf("save: %s", w.Header().Get("Location"))
				}
				if (m.Settings.Vision == nil) != (preference == nil) || (preference != nil && *m.Settings.Vision != *preference) {
					t.Fatalf("saved preference changed: %+v", m.Settings)
				}
				page = h.do("GET", "/console/models", nil, false).Body.String()
				if !strings.Contains(page, "9.0 GiB") || !strings.Contains(page, "includes 1.0 GiB vision") {
					t.Errorf("installed size does not include companion: %s", page)
				}
				for _, role := range []string{"text", "embedding", "drafter"} {
					t.Run(role, func(t *testing.T) {
						other := m
						defer func() { m = other }()
						switch role {
						case "text":
							m.VisionPath = ""
						case "embedding":
							m.Settings.Embedding = true
						case "drafter":
							m.Drafter = true
						}
						page := h.do("GET", "/console/models/edit?id=vl", nil, false).Body.String()
						if strings.Contains(page, `<select name="vision">`) || !strings.Contains(page, `name="vision" value="`+value+`"`) {
							t.Errorf("unavailable vision must be hidden without losing preference: %s", page)
						}
					})
				}
			})
		}
	}
}

func TestVisionDownloadSize(t *testing.T) {
	h := newHarness(t)
	h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hf/repos/org/vl" {
			_, _ = w.Write([]byte(`{"repo":"org/vl","revision":"abc","variants":[{"name":"Q8_0","size_bytes":9663676416,"vision_bytes":1073741824,"shards":1,"fit":"gpu"}]}`))
			return
		}
		h.api.ServeHTTP(w, r)
	})}
	h.login()
	page := h.do("GET", "/console/downloads/repo?id=org/vl", nil, false).Body.String()
	if !strings.Contains(page, "9.0 GiB") || strings.Contains(page, "10.0 GiB") || !strings.Contains(page, "includes 1.0 GiB vision companion") {
		t.Errorf("download must include companion exactly once: %s", page)
	}
}
