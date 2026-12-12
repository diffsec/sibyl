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

func TestVisionInstallAction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model client.Model
		offer bool
	}{
		{name: "missing GGUF", model: client.Model{Model: models.Model{ID: "manual", Path: "manual.gguf"}}, offer: true},
		{name: "missing Strata", model: client.Model{Model: models.Model{ID: "inkling", Engine: models.EngineStrata, Family: models.StrataInkling}}, offer: true},
		{name: "installed", model: client.Model{Model: models.Model{ID: "installed", VisionPath: "mmproj.gguf"}}},
		{name: "embedding", model: client.Model{Model: models.Model{ID: "embedding"}, Settings: models.Settings{Embedding: true}}},
		{name: "drafter", model: client.Model{Model: models.Model{ID: "draft", Drafter: true}}},
		{name: "Edge0", model: client.Model{Model: models.Model{ID: "edge", Engine: models.EngineEdge0}}},
		{name: "unsupported engine", model: client.Model{Model: models.Model{ID: "other", Engine: "other"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					_ = json.NewEncoder(w).Encode([]client.Model{tc.model})
					return
				}
				h.api.ServeHTTP(w, r)
			})}
			h.login()
			w := h.do("GET", "/console/models", nil, false)
			if w.Code != http.StatusOK {
				t.Fatalf("models page: %d %s", w.Code, w.Body)
			}
			page := w.Body.String()
			if got := strings.Contains(page, `action="/console/models/vision"`); got != tc.offer {
				t.Fatalf("install action = %v, want %v", got, tc.offer)
			}
			if tc.offer {
				for _, want := range []string{
					`aria-label="Install vision companion for ` + tc.model.ID + `"`,
					`name="id" value="` + tc.model.ID + `"`,
					`<label>Source repository (optional)`,
					`name="repo"`,
					"original Hugging Face owner/name",
					"only the matching companion",
					"progress and errors in Downloads",
				} {
					if !strings.Contains(page, want) {
						t.Errorf("install form lacks %q", want)
					}
				}
			}
		})
	}
}

func TestInstallVisionSubmission(t *testing.T) {
	for _, repo := range []string{"", "  owner/original-GGUF  "} {
		t.Run(repo, func(t *testing.T) {
			h := newHarness(t)
			h.login()
			w := h.do("POST", "/console/models/vision", url.Values{"id": {"manual"}, "repo": {repo}}, true)
			if w.Code != http.StatusSeeOther {
				t.Fatalf("install: %d %s", w.Code, w.Body)
			}
			to, err := url.Parse(w.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if to.Path != "/console/downloads" || !strings.Contains(to.Query().Get("done"), "vision companion for manual queued") {
				t.Fatalf("install redirect: %s", to)
			}
			body := h.api.body("POST /downloads")
			if body["model_id"] != "manual" || (body["repo"] != nil && body["repo"] != strings.TrimSpace(repo)) ||
				(repo != "" && body["repo"] != strings.TrimSpace(repo)) {
				t.Fatalf("companion request: %#v", body)
			}
			for _, call := range h.api.calls {
				if strings.HasPrefix(call, "PUT ") {
					t.Errorf("install must not change settings: %s", call)
				}
			}
			page := h.do("GET", to.String(), nil, false).Body.String()
			if !strings.Contains(page, "vision companion for manual queued") {
				t.Errorf("Downloads lacks queued model ID: %s", page)
			}
		})
	}
}

func TestInstallVisionError(t *testing.T) {
	h := newHarness(t)
	h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/downloads":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"No matching weights; use the original Hugging Face owner/name."}`))
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			_ = json.NewEncoder(w).Encode([]client.Model{{Model: models.Model{ID: "manual", Path: "manual.gguf"}}})
		default:
			h.api.ServeHTTP(w, r)
		}
	})}
	h.login()
	w := h.do("POST", "/console/models/vision", url.Values{"id": {"manual"}, "repo": {"owner/wrong-GGUF"}}, true)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("install error: %d %s", w.Code, w.Body)
	}
	to, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if to.Path != "/console/models" {
		t.Fatalf("error redirect: %s", to)
	}
	page := h.do("GET", to.String(), nil, false).Body.String()
	for _, want := range []string{
		`role="alert"`, "cannot install vision companion for manual", "use the original Hugging Face owner/name",
		`<details open>`, `name="repo" placeholder="owner/name" value="owner/wrong-GGUF"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("error page lacks %q: %s", want, page)
		}
	}
}

func TestInstallVisionRequiresSignedInSameOrigin(t *testing.T) {
	h := newHarness(t)
	form := url.Values{"id": {"manual"}, "repo": {"owner/model"}}
	w := h.do("POST", "/console/models/vision", form, true)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/console/login" {
		t.Fatalf("signed-out install: %d %s", w.Code, w.Header().Get("Location"))
	}
	h.login()
	w = h.do("POST", "/console/models/vision", form, false)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin install: %d %s", w.Code, w.Body)
	}
	for _, call := range h.api.calls {
		if call == "POST /downloads" {
			t.Fatal("unauthorized form started a download")
		}
	}
}
