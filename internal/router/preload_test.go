package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// orderedLocal refuses inference unless every fixed member and chat are ready.
// Health can block or fail independently of /running, like a cold llama-swap.
type orderedLocal struct {
	mu            sync.Mutex
	states        map[string]string
	loads         []string
	inference     []string
	badOrder      bool
	block         string
	entered       chan struct{}
	release       chan struct{}
	checking      chan string
	deferReady    string
	fail          string
	status        int
	runningStatus int
}

func (f *orderedLocal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/running" {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.runningStatus != 0 {
			w.WriteHeader(f.runningStatus)
			return
		}
		var running []runningModel
		for model, state := range f.states {
			running = append(running, runningModel{Model: model, State: state})
		}
		if len(f.loads) > 0 {
			model := f.loads[len(f.loads)-1]
			if f.states[model] == stateStarting {
				select {
				case f.checking <- model:
				default:
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"running": running})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/upstream/") {
		model := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/upstream/"), "/health")
		f.mu.Lock()
		f.loads = append(f.loads, model)
		f.states[model] = stateStarting
		block, deferred, failed, status := f.block == model, f.deferReady == model, f.fail == model, f.status
		f.mu.Unlock()
		if block || deferred {
			select {
			case f.entered <- struct{}{}:
			default:
			}
		}
		if block {
			select {
			case <-f.release:
			case <-r.Context().Done():
				return
			}
		}
		if failed {
			w.Header().Set("Location", "/redirected-health")
			w.WriteHeader(status)
			return
		}
		if !deferred {
			f.mu.Lock()
			f.states[model] = stateReady
			f.mu.Unlock()
		}
		_, _ = io.WriteString(w, "{}")
		return
	}
	f.mu.Lock()
	f.inference = append(f.inference, r.URL.Path)
	if r.URL.Path != "/v1/embeddings" {
		for _, model := range []string{"embed", "voice", "transcribe", "elastic.chat"} {
			if f.states[model] != stateReady {
				f.badOrder = true
			}
		}
	}
	f.mu.Unlock()
	_, _ = io.WriteString(w, `{"id":"reply","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"text":"hi"}`)
}

func newOrderedHarness(t *testing.T) (*Server, *orderedLocal, LocalStack) {
	t.Helper()
	local := &orderedLocal{states: make(map[string]string), entered: make(chan struct{}, 1),
		release: make(chan struct{}), checking: make(chan string, 1)}
	upstream := httptest.NewServer(local)
	t.Cleanup(upstream.Close)
	t.Cleanup(func() {
		select {
		case <-local.release:
		default:
			close(local.release)
		}
	})
	dir := t.TempDir()
	st := LocalStack{Name: "elastic", Chat: "elastic.chat", ChatModel: "qwen4",
		Preload: []string{"embed", "voice", "transcribe"},
		Members: []string{"elastic.chat", "voice", "transcribe"},
		Speech:  []LocalVoice{{Name: "default", Entry: "voice"}}, Transcription: "transcribe"}
	s := &Server{LocalURL: upstream.URL, DefaultKey: defaultKey, HTTP: upstream.Client(),
		cfg: &Config{Stacks: []LocalStack{st}},
		Log: &Log{Path: filepath.Join(dir, "decisions.jsonl")}, Spend: &Spend{Path: filepath.Join(dir, "usage.json")},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return s, local, st
}

func orderedRequest(ctx context.Context, path, model string) *http.Request {
	var body []byte
	ctype := "application/json"
	if path == "/v1/audio/transcriptions" {
		var b bytes.Buffer
		form := multipart.NewWriter(&b)
		_ = form.WriteField("model", model)
		part, _ := form.CreateFormFile("file", "audio.wav")
		_, _ = io.WriteString(part, "audio")
		_ = form.Close()
		body, ctype = b.Bytes(), form.FormDataContentType()
	} else {
		body, _ = json.Marshal(map[string]any{"model": model, "input": "hello", "max_tokens": 8,
			"messages": []map[string]string{{"role": "user", "content": "hello"}}})
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", ctype)
	r.Header.Set("Authorization", "Bearer "+defaultKey)
	return r
}

func TestElasticStackColdRoutes(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/embeddings", "/v1/completions", "/v1/responses", "/v1/audio/speech", "/v1/audio/transcriptions"} {
		for _, direct := range []bool{false, true} {
			name := path + "/stack"
			if direct {
				name = path + "/member"
			}
			t.Run(name, func(t *testing.T) {
				s, local, _ := newOrderedHarness(t)
				model := "elastic"
				if direct {
					model = "elastic.chat"
					switch path {
					case "/v1/audio/speech":
						model = "voice"
					case "/v1/audio/transcriptions":
						model = "transcribe"
					}
				}
				h := s.Handler()
				for range 2 {
					w := httptest.NewRecorder()
					h.ServeHTTP(w, orderedRequest(context.Background(), path, model))
					if w.Code != http.StatusOK {
						t.Fatalf("request = %d %s", w.Code, w.Body)
					}
				}
				local.mu.Lock()
				defer local.mu.Unlock()
				if want := []string{"embed", "voice", "transcribe", "elastic.chat"}; !slices.Equal(local.loads, want) || local.badOrder || len(local.inference) != 2 {
					t.Fatalf("loads %v, bad order %v, inference %v", local.loads, local.badOrder, local.inference)
				}
			})
		}
	}
}

func TestElasticStackConcurrentAudioAndChat(t *testing.T) {
	s, local, _ := newOrderedHarness(t)
	local.block = "embed"
	h := s.Handler()
	done := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, orderedRequest(context.Background(), "/v1/audio/speech", "elastic"))
		done <- w
	}()
	select {
	case <-local.entered:
	case <-time.After(time.Second):
		t.Fatal("preload did not start")
	}
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, orderedRequest(context.Background(), "/v1/chat/completions", "elastic.chat"))
		done <- w
	}()
	close(local.release)
	for range 2 {
		select {
		case w := <-done:
			if w.Code != http.StatusOK {
				t.Fatalf("request = %d %s", w.Code, w.Body)
			}
		case <-time.After(time.Second):
			t.Fatal("request did not finish")
		}
	}
	local.mu.Lock()
	defer local.mu.Unlock()
	if !slices.Equal(local.loads, []string{"embed", "voice", "transcribe", "elastic.chat"}) || local.badOrder {
		t.Fatalf("loads %v, bad order %v", local.loads, local.badOrder)
	}
}

func TestElasticStackStartingIsNotReady(t *testing.T) {
	s, local, st := newOrderedHarness(t)
	local.states["embed"] = stateStarting
	local.deferReady = "embed"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.prepareStack(ctx, st, st.Chat) }()
	select {
	case <-local.checking:
	case <-time.After(time.Second):
		t.Fatal("starting member was not awaited")
	}
	local.mu.Lock()
	if !slices.Equal(local.loads, []string{"embed"}) {
		t.Errorf("loaded past starting member: %v", local.loads)
	}
	local.states["embed"] = stateReady
	local.mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("ready member was not observed")
	}
}

func TestElasticStackFailuresDoNotStartChat(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusBadRequest, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s, local, _ := newOrderedHarness(t)
			local.fail, local.status = "voice", status
			// Redirects must not follow another endpoint into a false success.
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, orderedRequest(context.Background(), "/v1/chat/completions", "elastic"))
			if w.Code != http.StatusBadGateway {
				t.Fatalf("failure = %d %s", w.Code, w.Body)
			}
			local.mu.Lock()
			if !slices.Equal(local.loads, []string{"embed", "voice"}) || len(local.inference) != 0 {
				t.Errorf("failure forwarded chat: loads %v, inference %v", local.loads, local.inference)
			}
			local.fail = ""
			local.mu.Unlock()
			w = httptest.NewRecorder()
			s.Handler().ServeHTTP(w, orderedRequest(context.Background(), "/v1/chat/completions", "elastic"))
			if w.Code != http.StatusOK {
				t.Fatalf("retry = %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestElasticStackCancellationReleasesGate(t *testing.T) {
	s, local, st := newOrderedHarness(t)
	local.block = "embed"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.prepareStack(ctx, st, st.Chat) }()
	select {
	case <-local.entered:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("preload did not start")
	}
	waiting, stopWaiting := context.WithCancel(context.Background())
	stopWaiting()
	if err := s.prepareStack(waiting, st, st.Chat); err == nil {
		t.Error("cancelled waiter succeeded")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("cancelled loader succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled loader kept gate")
	}
	local.mu.Lock()
	if slices.Contains(local.loads, st.Chat) {
		t.Error("cancelled load started chat")
	}
	local.mu.Unlock()
	close(local.release)
	if err := s.prepareStack(context.Background(), st, st.Chat); err != nil {
		t.Fatalf("retry after cancellation: %v", err)
	}
}

func TestElasticStackRunningFailureIsClosed(t *testing.T) {
	s, local, _ := newOrderedHarness(t)
	local.runningStatus = http.StatusServiceUnavailable
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, orderedRequest(context.Background(), "/v1/chat/completions", "elastic"))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("request = %d %s", w.Code, w.Body)
	}
	local.mu.Lock()
	defer local.mu.Unlock()
	if len(local.loads) != 0 || len(local.inference) != 0 {
		t.Fatalf("unverified state started loads %v or inference %v", local.loads, local.inference)
	}
}

func TestElasticStackStandaloneEmbeddingDoesNotWarmChat(t *testing.T) {
	s, local, _ := newOrderedHarness(t)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, orderedRequest(context.Background(), "/v1/embeddings", "embed"))
	if w.Code != http.StatusOK {
		t.Fatalf("embedding = %d %s", w.Code, w.Body)
	}
	local.mu.Lock()
	defer local.mu.Unlock()
	if len(local.loads) != 0 || !slices.Equal(local.inference, []string{"/v1/embeddings"}) {
		t.Fatalf("standalone embedding warmed stack: loads %v, inference %v", local.loads, local.inference)
	}
}

func TestElasticStackFirstChatLoadBlocksOtherRequests(t *testing.T) {
	s, local, _ := newOrderedHarness(t)
	local.block = "elastic.chat"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := s.Handler()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, orderedRequest(ctx, "/v1/audio/speech", "elastic"))
		done <- w
	}()
	select {
	case <-local.entered:
	case <-time.After(time.Second):
		t.Fatal("chat load did not start")
	}
	waiting, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, orderedRequest(waiting, "/v1/chat/completions", "elastic.chat"))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("waiting request = %d %s", w.Code, w.Body)
	}
	local.mu.Lock()
	if len(local.inference) != 0 || !slices.Equal(local.loads, []string{"embed", "voice", "transcribe", "elastic.chat"}) {
		t.Errorf("inference bypassed first load: loads %v, inference %v", local.loads, local.inference)
	}
	local.mu.Unlock()
	close(local.release)
	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("audio = %d %s", w.Code, w.Body)
		}
	case <-time.After(time.Second):
		t.Fatal("audio did not finish")
	}
}

func TestElasticStackHealthSuccessStillWaitsForChatReady(t *testing.T) {
	s, local, st := newOrderedHarness(t)
	for _, model := range st.Preload {
		local.states[model] = stateReady
	}
	local.states[st.Chat] = stateStarting
	local.deferReady = st.Chat
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.prepareStack(ctx, st, st.Chat) }()
	select {
	case <-local.checking:
	case <-time.After(time.Second):
		t.Fatal("starting chat was not awaited")
	}
	// A successful upstream health response alone must not release the
	// gate while llama-swap still reports that it is starting.
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("starting chat treated as ready")
		}
	case <-time.After(time.Second):
		t.Fatal("chat readiness ignored cancellation")
	}
	local.mu.Lock()
	if !slices.Equal(local.loads, []string{st.Chat}) || len(local.inference) != 0 {
		t.Errorf("unexpected loads %v or inference %v", local.loads, local.inference)
	}
	local.states[st.Chat] = stateReady
	local.mu.Unlock()
	if err := s.prepareStack(context.Background(), st, st.Chat); err != nil {
		t.Fatalf("ready chat: %v", err)
	}
}
