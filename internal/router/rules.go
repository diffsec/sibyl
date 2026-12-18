package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/diffsec/sibyl/internal/models"
)

// MarshalJSON writes a route as its string form.
func (r Route) MarshalJSON() ([]byte, error) { return json.Marshal(r.String()) }

// RuleResult is the outcome of one rule, for explain.
type RuleResult struct {
	Name    string `json:"name"`
	Route   string `json:"route"`
	Matched bool   `json:"matched"`
	// Reason is the first condition that did not match.
	Reason string `json:"reason,omitempty"`
}

// Decision is where the router sends a request, and why.
type Decision struct {
	Requested string  `json:"requested"`
	Profile   string  `json:"profile,omitempty"`
	Rule      string  `json:"rule,omitempty"`
	Route     Route   `json:"route"`
	Fallback  []Route `json:"fallback,omitempty"`
	// Features and Rules are filled for a profile, for explain.
	Features *Features    `json:"features,omitempty"`
	Rules    []RuleResult `json:"rules,omitempty"`
	// Classification is the classifier's result, when a rule needed it.
	Classification *Classification `json:"classification,omitempty"`
	// Price is the price of a provider route. Only explain fills it.
	Price *Price `json:"price,omitempty"`
	// LocalWait limits the wait for a local route when a next route exists.
	LocalWait time.Duration `json:"-"`
	// LocalModel is the local model of the profile for this request, the
	// last resort of a client whose budget is spent.
	LocalModel string `json:"-"`
	// Preset is the sampling preset of <model>:<preset>, and Sampling its
	// values, which fill the fields that the request leaves out.
	Preset   string           `json:"preset,omitempty"`
	Sampling *models.Sampling `json:"-"`
	// Adapter is the LoRA adapter of <model>+<adapter>, and LoRA the
	// lora field that turns it on in llama-server.
	Adapter string    `json:"adapter,omitempty"`
	LoRA    []LoRAUse `json:"-"`
	// Stack is the stack that the request named. The route is its chat
	// model.
	Stack string `json:"stack,omitempty"`
}

// LoRAUse is one entry of llama-server's per-request lora field. An
// adapter that the field leaves out runs at scale 0.
type LoRAUse struct {
	ID    int     `json:"id"`
	Scale float64 `json:"scale"`
}

// Attempts returns the routes in the order that the router tries them.
func (d Decision) Attempts() []Route { return append([]Route{d.Route}, d.Fallback...) }

// statusError is a request that the router refuses.
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return e.msg }

func refuse(code int, format string, args ...any) error {
	return &statusError{code: code, msg: fmt.Sprintf(format, args...)}
}

// defaultLocalWait is the wait for a local model before the next route.
const defaultLocalWait = 30 * time.Second

// hint reads the X-Sibyl-Route request header. A client can always narrow
// a request to local. It can ask for cloud only when its policy allows hints.
func hint(h http.Header, c Client) string {
	switch v := strings.ToLower(strings.TrimSpace(h.Get("X-Sibyl-Route"))); v {
	case "local":
		return v
	case "cloud":
		if c.AllowHint {
			return v
		}
	}
	return "auto"
}

// staysLocal reports whether a request must not leave the host.
func staysLocal(c Client, hint string) bool { return c.Policy != Hybrid || hint == "local" }

// resolver holds what a decision needs besides the request.
type resolver struct {
	cfg    *Config
	client Client
	hint   string
	// ready reports whether llama-swap has the local model loaded. It is
	// called only when a rule tests local_ready.
	ready func(model string) bool
	// loaded lists the models that llama-swap has loaded or is loading,
	// the loaded ones first. It is called only for a profile that prefers
	// the loaded model.
	loaded func() []string
	// classify labels the text of a request. It is called only when a rule
	// tests task or difficulty.
	classify func(cc ClassifierConfig, text string) *Classification
	// vote sets the label needs_provider from the calibration outcomes. It
	// is called only when a rule tests needs_provider.
	vote func(localModel string, k int, cl *Classification)
}

// decide picks the route for a request that names model. f is the profile
// of the request, used when model names a profile.
func (rs resolver) decide(model string, f Features) (Decision, error) {
	d := Decision{Requested: model}
	local := staysLocal(rs.client, rs.hint)
	name, isProfile := profileName(model)
	// A stack is local by nature: the rules and the providers do not
	// apply to it.
	if st, ok := rs.cfg.stack(model); ok && !isProfile {
		d.Stack, d.Rule = st.Name, "stack"
		d.Route = Route{Model: st.Chat}
		return d, nil
	}
	if !isProfile {
		if p, m, ok := strings.Cut(model, "/"); ok {
			if _, known := rs.cfg.Providers.Providers[p]; known {
				if local {
					return d, refuse(http.StatusForbidden, "client %q must stay on this host, so it cannot use %s", rs.client.Name, model)
				}
				d.Route = Route{Provider: p, Model: m}
				return d, nil
			}
			// Local model IDs have no slash, so the name must be a provider's.
			return d, refuse(http.StatusNotFound, "no provider %q: name a local model, <provider>/<model> or auto", p)
		}
		// <model>:<preset> runs a local model with a sampling preset, and
		// <model>+<adapter> with one of its LoRA adapters. A name can
		// have both, as <model>+<adapter>:<preset>.
		name, preset, hasPreset := strings.Cut(model, ":")
		base, adapter, hasAdapter := strings.Cut(name, models.AdapterSep)
		if hasPreset || hasAdapter {
			if lm, known := rs.cfg.localModel(base); known {
				if hasAdapter {
					a, ok := lm.adapter(adapter)
					if !ok {
						return d, refuse(http.StatusNotFound, "model %s loads no adapter %q", base, adapter)
					}
					d.Adapter, d.LoRA = adapter, []LoRAUse{{ID: a.Index, Scale: a.Scale}}
				}
				if hasPreset {
					ps, ok := lm.Presets[preset]
					if !ok {
						return d, refuse(http.StatusNotFound, "model %s has no preset %q", base, preset)
					}
					d.Preset, d.Sampling = preset, &ps
				}
				d.Route = Route{Model: base}
				return d, nil
			}
		}
		d.Route = Route{Model: model}
		return d, nil
	}

	p, ok := rs.cfg.Profiles.Profiles[name]
	if !ok {
		return d, refuse(http.StatusNotFound, "no routing profile %q", name)
	}
	// localModel is what the route local means for this request.
	localModel := p.LocalModel
	if p.PreferLoaded && rs.loaded != nil {
		localModel = rs.cfg.preferLoaded(rs.loaded(), p.LocalModel)
	}
	d.Profile, d.LocalModel = name, localModel
	f.Client, f.Policy, f.Hint = rs.client.Name, rs.client.Policy, rs.hint
	f.LocalModel = localModel
	if lm, ok := rs.cfg.localModel(localModel); ok {
		f.LocalContext = lm.Context
	}
	if rs.ready != nil && p.usesLocalReady() {
		f.LocalReady = rs.ready(localModel)
	}
	if rs.classify != nil && p.usesLabels() {
		d.Classification = rs.classify(rs.cfg.Profiles.Classifier, f.query)
		f.Task, f.Difficulty = d.Classification.Task, d.Classification.Difficulty
		if rs.vote != nil && p.usesOutcomes() {
			rs.vote(localModel, rs.cfg.Profiles.Classifier.k(), d.Classification)
			f.NeedsProvider = d.Classification.NeedsProvider
		}
	}
	d.Features = &f

	d.Route = Route{Model: localModel}
	d.Rule = "no rule matched"
	decided := false
	for _, r := range p.Rules {
		res := RuleResult{Name: r.Name, Route: r.Route}
		route, err := ParseRoute(r.Route, localModel, rs.cfg.Providers)
		switch {
		case err != nil:
			res.Reason = err.Error()
		case decided:
			res.Reason = "an earlier rule decided"
		default:
			res.Reason = r.When.match(f)
			if res.Reason == "" && local && !route.Local() {
				res.Reason = "the route leaves the host, and this request must stay on it"
			}
		}
		if res.Reason == "" {
			res.Matched, decided = true, true
			d.Route, d.Rule = route, r.Name
		}
		d.Rules = append(d.Rules, res)
	}

	for _, s := range p.Fallback {
		route, err := ParseRoute(s, localModel, rs.cfg.Providers)
		if err != nil || (local && !route.Local()) || route == d.Route || slices.Contains(d.Fallback, route) {
			continue
		}
		d.Fallback = append(d.Fallback, route)
	}
	d.LocalWait = defaultLocalWait
	if p.LocalWaitSeconds > 0 {
		d.LocalWait = time.Duration(p.LocalWaitSeconds) * time.Second
	}
	return d, nil
}

// profileName returns the profile that a model name asks for.
func profileName(model string) (string, bool) {
	if model == "auto" {
		return "auto", true
	}
	if p, ok := strings.CutPrefix(model, "auto:"); ok {
		return p, true
	}
	return "", false
}

func (p Profile) usesLabels() bool {
	for _, r := range p.Rules {
		if len(r.When.Task) > 0 || len(r.When.Difficulty) > 0 || r.When.NeedsProvider != nil {
			return true
		}
	}
	return false
}

func (p Profile) usesOutcomes() bool {
	for _, r := range p.Rules {
		if r.When.NeedsProvider != nil {
			return true
		}
	}
	return false
}

func (p Profile) usesLocalReady() bool {
	for _, r := range p.Rules {
		if r.When.LocalReady != nil {
			return true
		}
	}
	return false
}

// match returns "" when every condition matches f, or a description of the
// first condition that does not.
func (w When) match(f Features) string {
	type boolCond struct {
		name string
		want *bool
		got  bool
	}
	for _, c := range []boolCond{
		{"sensitive", w.Sensitive, f.Sensitive},
		{"has_images", w.HasImages, f.HasImages},
		{"has_tools", w.HasTools, f.HasTools},
		{"json_schema", w.JSONSchema, f.JSONSchema},
		{"stream", w.Stream, f.Stream},
		{"local_ready", w.LocalReady, f.LocalReady},
	} {
		if c.want != nil && *c.want != c.got {
			return fmt.Sprintf("%s is %t", c.name, c.got)
		}
	}
	if w.NeedsProvider != nil {
		switch {
		case f.NeedsProvider == nil:
			return "needs_provider is unknown"
		case *f.NeedsProvider != *w.NeedsProvider:
			return fmt.Sprintf("needs_provider is %t", *f.NeedsProvider)
		}
	}
	if t := w.PromptTokensOver; t != nil {
		limit := t.N
		if t.LocalContext {
			limit = f.LocalContext
			if limit == 0 {
				return "the local model's context size is not known"
			}
		}
		if f.PromptTokens <= limit {
			return fmt.Sprintf("prompt_tokens %d is not over %d", f.PromptTokens, limit)
		}
	}
	if w.MaxTokensOver != nil && f.MaxTokens <= *w.MaxTokensOver {
		return fmt.Sprintf("max_tokens %d is not over %d", f.MaxTokens, *w.MaxTokensOver)
	}
	for _, c := range []struct {
		name string
		want []string
		got  string
	}{
		{"task", w.Task, f.Task},
		{"difficulty", w.Difficulty, f.Difficulty},
		{"hint", w.Hint, f.Hint},
		{"client", w.Clients, f.Client},
	} {
		if len(c.want) > 0 && !slices.Contains(c.want, c.got) {
			return fmt.Sprintf("%s is %s", c.name, c.got)
		}
	}
	return ""
}
