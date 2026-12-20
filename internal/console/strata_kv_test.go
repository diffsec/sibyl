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
