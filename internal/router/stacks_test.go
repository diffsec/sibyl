package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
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

// fakeAudio is llama-swap for the stack tests. It records each request
// and answers audio with fixed bytes.
type fakeAudio struct {
	mu      sync.Mutex
	paths   []string
	bodies  [][]byte
	ctypes  []string
	loads   []string
	running string
}

func (f *fakeAudio) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/running":
		_, _ = io.WriteString(w, f.running)
		return
	case r.URL.Path == "/upstream/hermes.chat/metrics":
		_, _ = io.WriteString(w, `{"engine":{"sibyl_prepare":1,"sibyl_tool_prefill":1}}`)
		return
	case strings.HasPrefix(r.URL.Path, "/upstream/"):
		f.loads = append(f.loads, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/upstream/"), "/health"))
		_, _ = io.WriteString(w, "{}")
		return
	case r.URL.Path == "/v1/models":
		_, _ = io.WriteString(w, `{"data":[]}`)
		return
	}
	f.paths = append(f.paths, r.URL.Path)
	f.bodies = append(f.bodies, body)
	f.ctypes = append(f.ctypes, r.Header.Get("Content-Type"))
	switch r.URL.Path {
	case "/v1/audio/speech":
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = io.WriteString(w, "RIFF-audio")
	case "/v1/audio/transcriptions":
		_, _ = io.WriteString(w, `{"text":"hello"}`)
	default:
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}]}`)
	}
}

func (f *fakeAudio) lastBody(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var m map[string]any
	if err := json.Unmarshal(f.bodies[len(f.bodies)-1], &m); err != nil {
		t.Fatalf("body %s: %v", f.bodies[len(f.bodies)-1], err)
	}
	return m
}

const (
	cloneKey = "sib-clone"
	plainKey = "sib-plain"
)

func newStackHarness(t *testing.T, cloning bool) (*httptest.Server, *fakeAudio) {
	t.Helper()
	dir := t.TempDir()
	local := &fakeAudio{running: `{"running":[{"model":"hermes.chat","state":"ready"}]}`}
	localSrv := httptest.NewServer(local)
	t.Cleanup(localSrv.Close)
	write(t, filepath.Join(dir, ClientsName), fmt.Sprintf(`clients:
  - name: hermes
    key_sha256: %s
    policy: local-only
    voice_cloning: true
  - name: plain
    key_sha256: %s
    policy: local-only
`, hash(cloneKey), hash(plainKey)))
	write(t, filepath.Join(dir, ModelsName), `[{"id":"inkling","context":65536,"vision":true},{"id":"vox","kind":"speech"}]`)
	st := []LocalStack{{Name: "hermes", Chat: "hermes.chat", ChatModel: "inkling", Context: 65536,
		Speech: []LocalVoice{
			{Name: "default", Entry: "hermes.speech.default", Speaker: "U0hBRE9X"},
			{Name: "expressive", Entry: "hermes.speech.expressive"},
		},
		Transcription: "hermes.transcription", VoiceCloning: cloning,
		Members: []string{"hermes.chat", "hermes.speech.default", "hermes.speech.expressive", "hermes.transcription"}}}
	b, _ := json.Marshal(st)
	write(t, filepath.Join(dir, StacksName), string(b))
	r := &Server{ConfigDir: dir, LocalURL: localSrv.URL, AdminKey: adminKey, DefaultKey: defaultKey, OpenWebUIKey: owuiKey,
		HTTP: http.DefaultClient, Log: &Log{Path: filepath.Join(dir, "decisions.jsonl")},
		Spend: &Spend{Path: filepath.Join(dir, "usage.json")}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := r.Reload(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(r.Handler())
	t.Cleanup(srv.Close)
	return srv, local
}

func postJSON(t *testing.T, srv *httptest.Server, path, key string, body any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// TestStackSpeech checks that a stack name reaches the stack's speech
// members, that the owner's clip replaces the voice, and that the cloning
// policy holds.
func TestStackSpeech(t *testing.T) {
	srv, local := newStackHarness(t, false)

	code, out := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "hermes", "input": "Hello", "voice": "alloy"})
	if code != http.StatusOK || out != "RIFF-audio" {
		t.Fatalf("speech = %d %s", code, out)
	}
	m := local.lastBody(t)
	if m["model"] != "hermes.speech.default" || m["speaker_ref_b64"] != "U0hBRE9X" || m["voice"] != nil || m["input"] != "Hello" {
		t.Errorf("default voice body = %v", m)
	}

	// The voice field picks a stack voice, and is then dropped.
	if code, _ := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "hermes", "input": "Hi", "voice": "expressive"}); code != http.StatusOK {
		t.Fatalf("voice field = %d", code)
	}
	if m := local.lastBody(t); m["model"] != "hermes.speech.expressive" || m["voice"] != nil || m["speaker_ref_b64"] != nil {
		t.Errorf("expressive by voice = %v", m)
	}
	// <stack>:<voice> picks one too, and keeps a model voice name.
	if code, _ := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "hermes:expressive", "input": "Hi", "voice": "default"}); code != http.StatusOK {
		t.Fatalf("model suffix = %d", code)
	}
	if m := local.lastBody(t); m["model"] != "hermes.speech.expressive" || m["voice"] != "default" {
		t.Errorf("expressive by name = %v", m)
	}
	// llama-server makes wav and pcm only, so another format becomes wav.
	for format, want := range map[string]string{"opus": "wav", "mp3": "wav", "pcm": "pcm", "wav": "wav"} {
		if code, _ := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "vox", "input": "Hi", "response_format": format}); code != http.StatusOK {
			t.Fatalf("format %s = %d", format, code)
		}
		if got := local.lastBody(t)["response_format"]; got != want {
			t.Errorf("format %s became %v, want %s", format, got, want)
		}
	}
	if code, _ := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "hermes:nope", "input": "Hi"}); code != http.StatusNotFound {
		t.Errorf("unknown voice = %d, want 404", code)
	}

	// A client clip needs cloning on the client and the stack.
	for _, key := range []string{plainKey, cloneKey} {
		if code, _ := postJSON(t, srv, "/v1/audio/speech", key, map[string]any{"model": "hermes", "input": "Hi", "speaker_ref_b64": "QQ=="}); code != http.StatusForbidden {
			t.Errorf("clone to a stack without cloning, key %s = %d, want 403", key, code)
		}
	}
	if code, _ := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "vox", "input": "Hi", "speaker_ref_b64": "QQ=="}); code != http.StatusForbidden {
		t.Errorf("clone by a client without cloning = %d, want 403", code)
	}
	n := len(local.paths)
	if code, _ := postJSON(t, srv, "/v1/audio/speech", cloneKey, map[string]any{"model": "vox", "input": "Hi", "speaker_ref_b64": "QQ=="}); code != http.StatusOK {
		t.Errorf("clone by a cloning client = %d, want 200", code)
	}
	if len(local.paths) != n+1 || local.lastBody(t)["speaker_ref_b64"] != "QQ==" {
		t.Errorf("the clone did not pass unchanged: %v", local.lastBody(t))
	}

	// The other members load in the background.
	deadline := time.Now().Add(2 * time.Second)
	for {
		local.mu.Lock()
		loads := slices.Clone(local.loads)
		local.mu.Unlock()
		if slices.Contains(loads, "hermes.transcription") {
			if slices.Contains(loads, "hermes.chat") {
				t.Errorf("a loaded member loaded again: %v", loads)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background loads = %v", loads)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStackSpeechCloning(t *testing.T) {
	srv, local := newStackHarness(t, true)
	if code, _ := postJSON(t, srv, "/v1/audio/speech", plainKey, map[string]any{"model": "hermes:expressive", "input": "Hi", "speaker_ref_b64": "QQ=="}); code != http.StatusForbidden {
		t.Errorf("a client without cloning = %d, want 403", code)
	}
	if code, _ := postJSON(t, srv, "/v1/audio/speech", cloneKey, map[string]any{"model": "hermes:expressive", "input": "Hi", "speaker_ref_b64": "QQ=="}); code != http.StatusOK {
		t.Fatalf("both allow = %d", code)
	}
	if m := local.lastBody(t); m["speaker_ref_b64"] != "QQ==" {
		t.Errorf("client clip = %v", m)
	}
	// The owner's clip wins over the client's.
	if code, _ := postJSON(t, srv, "/v1/audio/speech", cloneKey, map[string]any{"model": "hermes", "input": "Hi", "speaker_ref_b64": "QQ=="}); code != http.StatusOK {
		t.Fatalf("default = %d", code)
	}
	if m := local.lastBody(t); m["speaker_ref_b64"] != "U0hBRE9X" {
		t.Errorf("the client replaced the owner's clip: %v", m)
	}
}

func TestStackTranscription(t *testing.T) {
	srv, local := newStackHarness(t, false)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "hermes")
	_ = mw.WriteField("language", "en")
	fw, _ := mw.CreateFormFile("file", "clip.wav")
	_, _ = fw.Write([]byte("RIFF-in"))
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/transcriptions", &buf)
	req.Header.Set("Authorization", "Bearer "+plainKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(out), "hello") {
		t.Fatalf("transcription = %d %s", resp.StatusCode, out)
	}
	local.mu.Lock()
	body, ctype := local.bodies[len(local.bodies)-1], local.ctypes[len(local.ctypes)-1]
	local.mu.Unlock()
	_, params, _ := mime.ParseMediaType(ctype)
	r := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	got := map[string]string{}
	for {
		p, err := r.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p)
		got[p.FormName()] = string(b)
	}
	if got["model"] != "hermes.transcription" || got["language"] != "en" || got["file"] != "RIFF-in" {
		t.Errorf("form = %v", got)
	}
}

func TestStackChatAndModels(t *testing.T) {
	srv, local := newStackHarness(t, false)
	code, out := postJSON(t, srv, "/v1/chat/completions", plainKey, chatBody("hermes", "hi"))
	if code != http.StatusOK {
		t.Fatalf("chat = %d %s", code, out)
	}
	if m := local.lastBody(t); m["model"] != "hermes.chat" {
		t.Errorf("chat body = %v", m)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+plainKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(b), `"id":"hermes"`) || !strings.Contains(string(b), `"voices":["default","expressive"]`) ||
		!strings.Contains(string(b), `"context_length":65536`) || !strings.Contains(string(b), `"capabilities":{"vision":true}`) {
		t.Errorf("models = %s", b)
	}
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/audio/voices?model=hermes", nil)
	req.Header.Set("Authorization", "Bearer "+plainKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(b), `"id":"expressive"`) {
		t.Errorf("voices = %s", b)
	}
}

func TestPreparedSummaryRequiresResidentStack(t *testing.T) {
	for _, key := range []string{"sibyl_prepare", "sibyl_tool_prefill"} {
		t.Run(key, func(t *testing.T) { checkPreparation(t, key) })
	}
}

func checkPreparation(t *testing.T, key string) {
	srv, local := newStackHarness(t, false)
	available := func() bool {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models?"+key+"=hermes", nil)
		req.Header.Set("Authorization", "Bearer "+cloneKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(resp.Body)
		return bytes.Contains(data, []byte(`"`+key+`":{"version":1}`))
	}
	body := map[string]any{"model": "hermes", "messages": []any{}, key: true}
	if !available() {
		t.Fatal("no capability for the ready stack")
	}
	if status, out := postJSON(t, srv, "/v1/chat/completions", cloneKey, body); status != 200 {
		t.Fatalf("ready: %d %s", status, out)
	}
	if got := local.lastBody(t); got["model"] != "hermes.chat" || got[key] != true {
		t.Fatalf("lost prepare marker: %v", got)
	}
	local.mu.Lock()
	local.running = `{"running":[]}`
	local.mu.Unlock()
	if available() {
		t.Fatal("stopped stack advertised preparation")
	}
	if status, _ := postJSON(t, srv, "/v1/chat/completions", cloneKey, body); status != 409 {
		t.Fatalf("stopped stack: %d", status)
	}
	local.mu.Lock()
	defer local.mu.Unlock()
	if len(local.paths) != 1 || len(local.loads) != 0 {
		t.Fatal("speculative request loaded or reached a stopped stack")
	}
}
