package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxAudioBody bounds a speech or transcription request. A transcription
// carries the audio, and a speech request can carry a reference clip.
const maxAudioBody = 64 << 20

// stackLoadTimeout bounds the background load of a stack's members.
const stackLoadTimeout = 10 * time.Minute

// stack returns the stack called name.
func (c *Config) stack(name string) (LocalStack, bool) {
	for _, s := range c.Stacks {
		if s.Name == name {
			return s, true
		}
	}
	return LocalStack{}, false
}

// voice returns the speech member of a stack: the one that sel names, or
// else the one that voice names, or else the default. byVoice is true
// when the voice field chose it, so the field is a stack voice name that
// the model does not know.
func (st LocalStack) voice(sel, voice string) (v LocalVoice, byVoice bool, ok bool) {
	if len(st.Speech) == 0 {
		return LocalVoice{}, false, false
	}
	if sel != "" {
		i := slices.IndexFunc(st.Speech, func(v LocalVoice) bool { return v.Name == sel })
		if i < 0 {
			return LocalVoice{}, false, false
		}
		return st.Speech[i], false, true
	}
	if i := slices.IndexFunc(st.Speech, func(v LocalVoice) bool { return v.Name == voice }); i >= 0 {
		return st.Speech[i], true, true
	}
	return st.Speech[0], false, true
}

// stackLoads tracks the background loads of stacks, so that one stack
// loads once at a time.
type stackLoads struct {
	mu      sync.Mutex
	loading map[string]bool
	ordered map[string]chan struct{}
}

// warmStack loads the members of stack st that llama-swap does not run,
// one after another, except entry, which the request itself loads. The
// request does not wait for them.
func (s *Server) warmStack(st LocalStack, entry string) {
	running := s.running()
	var missing []string
	for _, m := range st.Members {
		if m == entry {
			continue
		}
		if !slices.ContainsFunc(running, func(r runningModel) bool {
			return r.Model == m && (r.State == stateReady || r.State == stateStarting)
		}) {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return
	}
	s.stackLoads.mu.Lock()
	if s.stackLoads.loading == nil {
		s.stackLoads.loading = map[string]bool{}
	}
	if s.stackLoads.loading[st.Name] {
		s.stackLoads.mu.Unlock()
		return
	}
	s.stackLoads.loading[st.Name] = true
	s.stackLoads.mu.Unlock()
	go func() {
		defer func() {
			s.stackLoads.mu.Lock()
			delete(s.stackLoads.loading, st.Name)
			s.stackLoads.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), stackLoadTimeout)
		defer cancel()
		for _, m := range missing {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.LocalURL+"/upstream/"+url.PathEscape(m)+"/health", nil)
			if err != nil {
				return
			}
			resp, err := s.HTTP.Do(req)
			if err != nil {
				s.logger().Warn("load stack member", "stack", st.Name, "entry", m, "err", err)
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
		}
	}()
}

// elasticStack finds an ordered stack by its public name or chat entry.
func (s *Server) elasticStack(model string) (LocalStack, bool) {
	for _, st := range s.config().Stacks {
		if len(st.Preload) > 0 && (st.Name == model || st.Chat == model) {
			return st, true
		}
	}
	return LocalStack{}, false
}

// audioStack also recognizes direct voice and transcription entries.
func (s *Server) audioStack(model string) (LocalStack, bool) {
	for _, st := range s.config().Stacks {
		if len(st.Preload) > 0 && (st.Transcription == model ||
			slices.ContainsFunc(st.Speech, func(v LocalVoice) bool { return v.Entry == model })) {
			return st, true
		}
	}
	return LocalStack{}, false
}

// prepareStack reserves the fixed members before loading elastic chat.
// The gate covers chat readiness too: releasing it before the first chat
// request reached llama-swap would let an audio request race that load.
func (s *Server) prepareStack(ctx context.Context, st LocalStack, entry string) error {
	if len(st.Preload) == 0 {
		s.warmStack(st, entry)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, stackLoadTimeout)
	defer cancel()
	s.stackLoads.mu.Lock()
	if s.stackLoads.ordered == nil {
		s.stackLoads.ordered = make(map[string]chan struct{})
	}
	gate := s.stackLoads.ordered[st.Name]
	if gate == nil {
		gate = make(chan struct{}, 1)
		s.stackLoads.ordered[st.Name] = gate
	}
	s.stackLoads.mu.Unlock()
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return refuse(http.StatusBadGateway, "load stack %s: %v", st.Name, ctx.Err())
	}
	running, err := s.stackRunning(ctx)
	if err != nil {
		return refuse(http.StatusBadGateway, "load stack %s: %v", st.Name, err)
	}
	for i := 0; i <= len(st.Preload); i++ {
		model := st.Chat
		if i < len(st.Preload) {
			model = st.Preload[i]
		}
		if slices.Contains(running, runningModel{Model: model, State: stateReady}) {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.LocalURL+"/upstream/"+url.PathEscape(model)+"/health", nil)
		if err == nil {
			var resp *http.Response
			resp, err = s.stackRequest(req)
			if err == nil {
				_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					err = fmt.Errorf("health returned HTTP %d", resp.StatusCode)
				}
			}
		}
		if err != nil {
			return refuse(http.StatusBadGateway, "load stack %s member %s: %v", st.Name, model, err)
		}
		for {
			running, err = s.stackRunning(ctx)
			if err != nil {
				return refuse(http.StatusBadGateway, "load stack %s member %s: %v", st.Name, model, err)
			}
			if slices.Contains(running, runningModel{Model: model, State: stateReady}) {
				break
			}
			if !slices.Contains(running, runningModel{Model: model, State: stateStarting}) {
				return refuse(http.StatusBadGateway, "stack %s member %s did not become ready", st.Name, model)
			}
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return refuse(http.StatusBadGateway, "load stack %s member %s: %v", st.Name, model, ctx.Err())
			}
		}
	}
	return nil
}

// stackRunning is fail-closed and follows the waiting request's lifetime.
func (s *Server) stackRunning(ctx context.Context) ([]runningModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.LocalURL+"/running", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.stackRequest(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("running returned HTTP %d", resp.StatusCode)
	}
	var body struct {
		Running []runningModel `json:"running"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	return body.Running, err
}

// Redirects are failed readiness checks, not permission to load another
// endpoint. Keep the configured transport and timeout for these requests.
func (s *Server) stackRequest(req *http.Request) (*http.Response, error) {
	client := *s.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}

// stackOf returns the stack that a decision routes to, if any.
func (s *Server) stackOf(d Decision) (LocalStack, bool) {
	if d.Stack == "" {
		return LocalStack{}, false
	}
	return s.config().stack(d.Stack)
}

// readAudioBody reads a speech or transcription request.
func readAudioBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAudioBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return nil, refuse(http.StatusRequestEntityTooLarge, "the request body is over %d MB", maxAudioBody>>20)
	}
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "read the request body: %v", err)
	}
	return b, nil
}

// formInfo reads the model field of a multipart form, and whether the
// form has a part called file.
func formInfo(body []byte, boundary, file string) (model string, hasFile bool, err error) {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return model, hasFile, nil
		}
		if err != nil {
			return "", false, err
		}
		switch p.FormName() {
		case "model":
			b, err := io.ReadAll(io.LimitReader(p, 1024))
			if err != nil {
				return "", false, err
			}
			model = strings.TrimSpace(string(b))
		case file:
			hasFile = true
		}
		_ = p.Close()
	}
}

// withFormModel returns a multipart form with its model field set to
// model, and every other part as it was.
func withFormModel(body []byte, boundary, model string) ([]byte, string, error) {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		if p.FormName() == "model" {
			if err := mw.WriteField("model", model); err != nil {
				return nil, "", err
			}
			continue
		}
		pw, err := mw.CreatePart(p.Header)
		if err != nil {
			return nil, "", err
		}
		if _, err := io.Copy(pw, p); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return out.Bytes(), mw.FormDataContentType(), nil
}

// speech handles POST /v1/audio/speech. A stack name goes to the stack's
// speech member, which speaks with the owner's clip when it has one. A
// request with its own reference clip needs voice cloning on the client,
// and on the stack when it names one.
func (s *Server) speech(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	c := clientOf(r)
	e := Entry{Client: c.Name, Endpoint: "audio/speech", Route: "local"}
	fail := func(err error) {
		e.Status, e.Error = errCode(err), err.Error()
		s.record(e, start)
		writeOpenAIError(w, e.Status, err.Error())
	}
	body, err := readAudioBody(w, r)
	if err != nil {
		fail(err)
		return
	}
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	cfg := s.config()
	ctype := r.Header.Get("Content-Type")
	var entry string
	var st LocalStack
	isStack := false
	if mediaType == "multipart/form-data" {
		model, hasRef, err := formInfo(body, params["boundary"], "speaker_ref")
		if err != nil {
			fail(refuse(http.StatusBadRequest, "read the form: %v", err))
			return
		}
		e.Requested = model
		base, _, _ := strings.Cut(model, ":")
		if st, isStack = cfg.stack(base); isStack {
			fail(refuse(http.StatusUnsupportedMediaType, "a speech request for stack %s must be JSON", base))
			return
		}
		if hasRef && !c.VoiceCloning {
			fail(refuse(http.StatusForbidden, "client %q cannot send a reference clip: voice cloning is off", c.Name))
			return
		}
		entry = model
	} else {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(body, &m); err != nil {
			fail(refuse(http.StatusBadRequest, "the body must be a JSON object: %v", err))
			return
		}
		var model, voice, ref string
		_ = json.Unmarshal(m["model"], &model)
		_ = json.Unmarshal(m["voice"], &voice)
		_ = json.Unmarshal(m["speaker_ref_b64"], &ref)
		e.Requested = model
		base, sel, _ := strings.Cut(model, ":")
		st, isStack = cfg.stack(base)
		switch {
		case isStack:
			v, byVoice, ok := st.voice(sel, voice)
			if !ok {
				fail(refuse(http.StatusNotFound, "stack %s has no voice %q", base, sel))
				return
			}
			if ref != "" && (!st.VoiceCloning || !c.VoiceCloning) {
				fail(refuse(http.StatusForbidden, "stack %s does not take a reference clip from client %q: voice cloning is off", base, c.Name))
				return
			}
			// The owner's clip comes after the check, so a client
			// cannot replace it. llama-server refuses a voice name
			// next to a clip.
			if v.Speaker != "" {
				m["speaker_ref_b64"], _ = json.Marshal(v.Speaker)
				delete(m, "voice")
			} else if byVoice {
				delete(m, "voice")
			}
			entry = v.Entry
			m["model"], _ = json.Marshal(entry)
		case ref != "" && !c.VoiceCloning:
			fail(refuse(http.StatusForbidden, "client %q cannot send a reference clip: voice cloning is off", c.Name))
			return
		default:
			entry = model
		}
		// llama-server makes wav and pcm only, and refuses any other
		// format. A request for another format gets wav, as from a
		// server that ignores the field. Hermes asks for opus, and it
		// converts wav bytes into Ogg Opus itself.
		var format string
		_ = json.Unmarshal(m["response_format"], &format)
		if format != "" && format != "wav" && format != "pcm" {
			m["response_format"], _ = json.Marshal("wav")
		}
		if body, err = json.Marshal(m); err != nil {
			fail(err)
			return
		}
	}
	if isStack {
		e.Rule = "stack"
		if err := s.prepareStack(r.Context(), st, entry); err != nil {
			fail(err)
			return
		}
	} else if st, ok := s.audioStack(entry); ok {
		if err := s.prepareStack(r.Context(), st, entry); err != nil {
			fail(err)
			return
		}
	}
	e.Status = s.forwardLocal(w, r, "/v1/audio/speech", body, ctype)
	s.record(e, start)
}

// transcription handles POST /v1/audio/transcriptions. A stack name goes
// to the stack's transcription model.
func (s *Server) transcription(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	c := clientOf(r)
	e := Entry{Client: c.Name, Endpoint: "audio/transcriptions", Route: "local"}
	fail := func(err error) {
		e.Status, e.Error = errCode(err), err.Error()
		s.record(e, start)
		writeOpenAIError(w, e.Status, err.Error())
	}
	body, err := readAudioBody(w, r)
	if err != nil {
		fail(err)
		return
	}
	ctype := r.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(ctype)
	if mediaType != "multipart/form-data" {
		fail(refuse(http.StatusUnsupportedMediaType, "a transcription request is a multipart form"))
		return
	}
	model, _, err := formInfo(body, params["boundary"], "")
	if err != nil {
		fail(refuse(http.StatusBadRequest, "read the form: %v", err))
		return
	}
	e.Requested = model
	if st, ok := s.config().stack(model); ok {
		if st.Transcription == "" {
			fail(refuse(http.StatusNotFound, "stack %s has no transcription model", model))
			return
		}
		if body, ctype, err = withFormModel(body, params["boundary"], st.Transcription); err != nil {
			fail(refuse(http.StatusBadRequest, "rewrite the form: %v", err))
			return
		}
		e.Rule = "stack"
		if err := s.prepareStack(r.Context(), st, st.Transcription); err != nil {
			fail(err)
			return
		}
	} else if st, ok := s.audioStack(model); ok {
		if err := s.prepareStack(r.Context(), st, model); err != nil {
			fail(err)
			return
		}
	}
	e.Status = s.forwardLocal(w, r, "/v1/audio/transcriptions", body, ctype)
	s.record(e, start)
}

// audioVoices handles GET /v1/audio/voices. For a stack, it lists the
// stack's voice names. Any other model goes to llama-swap.
func (s *Server) audioVoices(w http.ResponseWriter, r *http.Request) {
	model := r.URL.Query().Get("model")
	if st, ok := s.config().stack(model); ok {
		data := []map[string]string{}
		for _, v := range st.Speech {
			data = append(data, map[string]string{"id": v.Name, "object": "voice"})
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return
	}
	s.passthrough(w, r)
}

// forwardLocal sends a request with body to llama-swap at path, and
// relays the answer as it streams. It returns the status.
func (s *Server) forwardLocal(w http.ResponseWriter, r *http.Request, path string, body []byte, ctype string) int {
	u, err := url.Parse(s.LocalURL)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, err.Error())
		return http.StatusInternalServerError
	}
	status := http.StatusOK
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			pr.Out.URL.Path = path
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Set("Content-Type", ctype)
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
			pr.Out.ContentLength = int64(len(body))
			pr.Out.Header.Del("Content-Length")
		},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			status = resp.StatusCode
			resp.Header.Set("X-Sibyl-Route", "local")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			status = http.StatusBadGateway
			writeOpenAIError(w, status, err.Error())
		},
	}
	s.localInflight.Add(1)
	p.ServeHTTP(w, r)
	s.localInflight.Add(-1)
	return status
}

// canPrepare asks only a resident stack member, and only on explicit opt-in.
// This is a hint: Strata must still claim a spare slot at admission.
func (s *Server) canPrepare(ctx context.Context, model string, toolPrefill bool) bool {
	if !s.localReady(model) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.LocalURL+"/upstream/"+url.PathEscape(model)+"/metrics", nil)
	if err != nil {
		return false
	}
	resp, err := s.stackRequest(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	var metrics struct {
		Engine struct {
			Prepare     int `json:"sibyl_prepare"`
			ToolPrefill int `json:"sibyl_tool_prefill"`
		} `json:"engine"`
	}
	return resp.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&metrics) == nil &&
		((toolPrefill && metrics.Engine.ToolPrefill == 1) || (!toolPrefill && metrics.Engine.Prepare == 1))
}

// stackModels lists each stack for GET /v1/models, with its voice names.
func stackModels(cfg *Config, prepare, key string) []json.RawMessage {
	var out []json.RawMessage
	for _, st := range cfg.Stacks {
		voices := make([]string, len(st.Speech))
		for i, v := range st.Speech {
			voices[i] = v.Name
		}
		m := map[string]any{"id": st.Name, "object": "model", "owned_by": "sibyl-stack", "created": 0,
			"voices": voices, "transcription": st.Transcription != ""}
		if st.Name == prepare {
			m[key] = map[string]int{"version": 1}
		}
		// A client such as Hermes reads the context from the list, and
		// image input from the capabilities, as for a model.
		if st.Context > 0 {
			m["context_length"] = st.Context
		}
		for _, lm := range cfg.Models {
			if lm.ID == st.ChatModel && lm.Vision {
				caps := map[string]any{"vision": true}
				m["capabilities"] = caps
				m["info"] = map[string]any{"meta": map[string]any{"capabilities": caps}}
			}
		}
		b, _ := json.Marshal(m)
		out = append(out, b)
	}
	return out
}
