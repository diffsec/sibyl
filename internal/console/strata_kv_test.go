package console

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/models"
)

func TestStrataKVModelSettings(t *testing.T) {
	for _, tc := range []struct {
		engine, family string
		choices        []string
	}{
		{models.EngineStrata, models.StrataQwen4, []string{"", "int8", "fp16", "k8v4", "q4_0"}},
		{models.EngineStrata, models.StrataInkling, []string{"", "fp16", "fp8"}},
		{models.EngineStrata, models.StrataNemoChonk, []string{"", "int8"}},
		{"", models.StrataQwen4, nil},
		{models.EngineEdge0, "", nil},
	} {
		t.Run(tc.engine+"/"+tc.family, func(t *testing.T) {
			h := newHarness(t)
			m := client.Model{Model: models.Model{ID: "chat", Engine: tc.engine, Family: tc.family}}
			var saved models.Settings
			h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/models":
					_ = json.NewEncoder(w).Encode([]client.Model{m})
				case r.Method == http.MethodPut && r.URL.Path == "/models/chat":
					if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
						t.Error(err)
					}
					if saved.Parallel == 9 {
						http.Error(w, `{"error":"parallel requests: limit exceeded"}`, http.StatusUnprocessableEntity)
						return
					}
					m.Settings = saved
					_, _ = w.Write([]byte(`{}`))
				default:
					h.api.ServeHTTP(w, r)
				}
			})}
			h.login()
			page := h.do("GET", "/console/models/edit?id=chat", nil, false).Body.String()
			if len(tc.choices) == 0 {
				if strings.Contains(page, `name="stratakv"`) {
					t.Fatal("unsupported engine exposes Strata cache")
				}
				return
			}
			if tc.family == models.StrataNemoChonk && (!strings.Contains(page, "Default (bf16)") ||
				!strings.Contains(page, `max="2"`) || strings.Contains(page, "recommended int8")) {
				t.Fatalf("NCX cache default or slot limit is misleading: %s", page)
			}
			for _, value := range tc.choices {
				form := url.Values{"id": {"chat"}, "stratakv": {value}, "layout": {"gpu:0"}, "parallel": {"2"}, "ctxsize": {"32768"}, "vision": {"false"}, "temperature": {"0"}, "topk": {"8"}, "hidden": {"on"}}
				w := h.do("POST", "/console/models/edit", form, true)
				if w.Code != http.StatusSeeOther {
					t.Fatalf("save %q: %d %s", value, w.Code, w.Body)
				}
				if saved.StrataKV != value || saved.Layout != "gpu:0" || saved.Parallel != 2 || saved.CtxSize != 32768 ||
					!saved.Hidden || saved.Vision == nil || *saved.Vision ||
					saved.Sampling.Temperature == nil || *saved.Sampling.Temperature != 0 || saved.Sampling.TopK == nil || *saved.Sampling.TopK != 8 {
					t.Fatalf("save %q lost independent settings: %+v", value, saved)
				}
				page = h.do("GET", "/console/models/edit?id=chat", nil, false).Body.String()
				if !strings.Contains(page, `value="`+value+`" selected`) || !strings.Contains(page, "precision") {
					t.Fatalf("cache %q or precision help missing", value)
				}
				form.Set("parallel", "9")
				w = h.do("POST", "/console/models/edit", form, true)
				page = w.Body.String()
				if w.Code != 422 || !strings.Contains(page, "limit exceeded") || slotInput(t, page, "parallel") != "9" || !strings.Contains(page, `value="`+value+`" selected`) {
					t.Fatalf("rejected save lost edits: %d %s", w.Code, page)
				}
			}
		})
	}
}

func TestStrataPrefillModelSettings(t *testing.T) {
	for _, tc := range []struct {
		engine, family string
	}{
		{models.EngineStrata, models.StrataNemoChonk},
		{models.EngineStrata, models.StrataQwen4},
		{models.EngineStrata, models.StrataInkling},
		{models.EngineEdge0, models.StrataNemoChonk},
		{"", models.StrataNemoChonk},
	} {
		t.Run(tc.engine+"/"+tc.family, func(t *testing.T) {
			ncx := tc.engine == models.EngineStrata && tc.family == models.StrataNemoChonk
			h := newHarness(t)
			m := client.Model{Model: models.Model{ID: "chat", Engine: tc.engine, Family: tc.family}}
			if ncx {
				m.Settings = models.Settings{StrataDynamicPrefill: true, StrataKV: "int8"}
			}
			var saved models.Settings
			h.con.client.HTTP.Transport = inProcess{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/models":
					_ = json.NewEncoder(w).Encode([]client.Model{m})
				case r.Method == http.MethodPut && r.URL.Path == "/models/chat":
					saved = models.Settings{}
					if err := json.NewDecoder(r.Body).Decode(&saved); err != nil {
						t.Error(err)
					}
					if saved.Parallel == 9 {
						http.Error(w, `{"error":"parallel requests: limit exceeded"}`, http.StatusUnprocessableEntity)
						return
					}
					m.Settings = saved
					_, _ = w.Write([]byte(`{}`))
				default:
					h.api.ServeHTTP(w, r)
				}
			})}
			h.login()
			page := h.do("GET", "/console/models/edit?id=chat", nil, false).Body.String()
			if !ncx {
				if strings.Contains(page, `name="strataprefill"`) || strings.Contains(fitText(&m), "Prefill chunk") {
					t.Fatal("unsupported model exposes prefill chunks")
				}
				return
			}
			selector := func(page string) string {
				t.Helper()
				_, rest, ok := strings.Cut(page, `name="strataprefill"`)
				if !ok {
					t.Fatal("missing prefill selector")
				}
				selectHTML, _, ok := strings.Cut(rest, "</select>")
				if !ok {
					t.Fatal("unclosed prefill selector")
				}
				return selectHTML
			}
			selectHTML := selector(page)
			for _, text := range []string{`value=""`, `value="2048"`, `value="4096"`, `value="dynamic" selected`, "Automatic", "Dynamic (2048–4096)"} {
				if !strings.Contains(selectHTML, text) {
					t.Fatalf("prefill selector missing %q: %s", text, selectHTML)
				}
			}
			for _, choice := range []struct {
				form    string
				size    int
				dynamic bool
				label   string
			}{{"2048", 2048, false, "2048"}, {"dynamic", 0, true, "Dynamic (2048–4096)"}, {"4096", 4096, false, "4096"}, {"dynamic", 0, true, "Dynamic (2048–4096)"}, {"", 0, false, "Automatic"}} {
				form := url.Values{"id": {"chat"}, "strataprefill": {choice.form}, "stratakv": {"int8"}, "layout": {"gpu:0"}, "parallel": {"2"}, "ctxsize": {"32768"}, "hidden": {"on"}}
				w := h.do("POST", "/console/models/edit", form, true)
				if w.Code != http.StatusSeeOther || saved.StrataPrefill != choice.size || saved.StrataDynamicPrefill != choice.dynamic || saved.StrataKV != "int8" || saved.Layout != "gpu:0" || saved.Parallel != 2 || saved.CtxSize != 32768 || !saved.Hidden {
					t.Fatalf("save %q: %d %+v %s", choice.form, w.Code, saved, w.Body)
				}
				page = h.do("GET", "/console/models/edit?id=chat", nil, false).Body.String()
				if !strings.Contains(selector(page), `value="`+choice.form+`" selected`) {
					t.Fatalf("prefill %q did not roundtrip", choice.form)
				}
				if !strings.Contains(fitText(&m), "Prefill chunk "+choice.label) {
					t.Fatalf("prefill %q missing from model summary", choice.label)
				}
				form.Set("parallel", "9")
				w = h.do("POST", "/console/models/edit", form, true)
				if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "limit exceeded") || !strings.Contains(selector(w.Body.String()), `value="`+choice.form+`" selected`) {
					t.Fatalf("rejected save lost prefill %q: %d %s", choice.form, w.Code, w.Body)
				}
			}
		})
	}
}
