package tui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/diffsec/sibyl/internal/client"
	"github.com/diffsec/sibyl/internal/stacks"
)

// fakeStacksAPI answers the stack routes, and records each change.
type fakeStacksAPI struct {
	mu   sync.Mutex
	puts map[string]string
	fits int
}

func (f *fakeStacksAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/stacks":
		_, _ = io.WriteString(w, `[{"name":"hermes","stack":{"chat":"inkling","min_ctx":64000,"speech":[{"name":"default","model":"vox","speaker":"shadow"}]},
			"members":[{"entry":"hermes.chat","model":"inkling","role":"chat","gpus":[0,1],"bytes":19799572992,"measured":true},
			{"entry":"hermes.speech.default","model":"vox","role":"speech","voice":"default","speaker":"shadow","gpus":[0],"bytes":7251845120}],
			"gpus":[{"index":0,"total_bytes":25753026560,"voice_bytes":7251845120,"chat_bytes":8240060672},
			{"index":1,"total_bytes":25753026560,"embedding_bytes":1639838016,"chat_bytes":11559512320}],"chat_ctx":64000,"fits":true}]`)
	case r.URL.Path == "/voices":
		_, _ = io.WriteString(w, `[{"name":"shadow","format":"mp3","bytes":207724,"seconds":12.98,"used_by":["hermes"]}]`)
	case r.URL.Path == "/models":
		_, _ = io.WriteString(w, `[{"id":"inkling","path":"a.strata"},{"id":"vox","path":"v.gguf","kind":"speech"},{"id":"asr","path":"t.gguf","kind":"transcription"}]`)
	case r.URL.Path == "/running":
		_, _ = io.WriteString(w, `{"models":[{"id":"hermes.chat","state":"ready"}]}`)
	case strings.HasSuffix(r.URL.Path, "/fit"):
		f.fits++
		var st stacks.Stack
		_ = json.Unmarshal(body, &st)
		fits := st.MinCtx <= 64000
		out := map[string]any{"name": "voice", "stack": st, "fits": fits, "chat_ctx": 64000}
		if !fits {
			out["error"] = "stack voice: the chat model gets 64000 tokens, less than min_ctx"
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut:
		f.puts[r.URL.Path] = string(body)
		_, _ = io.WriteString(w, `{"models":3}`)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func runCmd(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	return cmd()
}

// TestStacksView checks the list, the dry-run fit before an apply, and
// that a stack that does not fit cannot apply.
func TestStacksView(t *testing.T) {
	api := &fakeStacksAPI{puts: map[string]string{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	v := newStacksView(&client.Client{Base: srv.URL, Token: "t", HTTP: srv.Client()})
	v.update(runCmd(v.activate()))
	list := ansiRE.ReplaceAllString(v.render(120), "")
	for _, want := range []string{"> hermes  fits  1 of 2 members loaded", "chat context 64000 tokens (min_ctx 64000)",
		"GPU 0 VVVVVVVVVVVCCCCCCCCCCCCC················ 14.4/24.0 GiB", "GPU 1 EEECCCCCCCCCCCCCCCCCC", "speech default", "· speaker shadow · GPU 0 · 6.8 GiB estimated", "shadow           mp3 13.0 s  used by hermes"} {
		if !strings.Contains(list, want) {
			t.Errorf("list lacks %q:\n%s", want, list)
		}
	}

	// A new stack: the form fields, then the dry run.
	v.fName, v.fChat, v.fVoices, v.fMinCtx = "voice", "inkling", "default=vox@shadow, second=vox", "90000"
	v.update(runCmd(v.fit()))
	if v.preview == nil || v.preview.fit.Fits {
		t.Fatalf("preview = %+v", v.preview)
	}
	out := ansiRE.ReplaceAllString(v.render(120), "")
	if !strings.Contains(out, "less than min_ctx") || !strings.Contains(out, "cannot apply") || strings.Contains(v.help(), "enter apply") {
		t.Errorf("a failed fit offers to apply:\n%s\n%s", out, v.help())
	}
	if runCmd(v.update(tea.KeyPressMsg{Code: tea.KeyEnter})) != nil || len(api.puts) != 0 {
		t.Fatalf("enter applied a stack that does not fit: %v", api.puts)
	}

	v.preview = nil
	v.fMinCtx = "32000"
	v.update(runCmd(v.fit()))
	if v.preview == nil || !v.preview.fit.Fits || !strings.Contains(v.help(), "enter apply") {
		t.Fatalf("preview = %+v", v.preview)
	}
	if len(api.puts) != 0 {
		t.Fatal("the dry run saved the stack")
	}
	msg := runCmd(v.update(tea.KeyPressMsg{Code: tea.KeyEnter}))
	if d, ok := msg.(stackDone); !ok || d.err != nil {
		t.Fatalf("apply = %#v", msg)
	}
	var st stacks.Stack
	if err := json.Unmarshal([]byte(api.puts["/stacks/voice"]), &st); err != nil || st.MinCtx != 32000 || len(st.Speech) != 2 ||
		st.Speech[0].Speaker != "shadow" || st.Speech[1].Name != "second" {
		t.Errorf("saved stack = %s", api.puts["/stacks/voice"])
	}
}

func TestParseVoices(t *testing.T) {
	vs, err := client.ParseVoices(" default=vox@shadow ,expressive=cb, ")
	if err != nil || len(vs) != 2 || vs[0] != (stacks.Voice{Name: "default", Model: "vox", Speaker: "shadow"}) || vs[1].Model != "cb" {
		t.Fatalf("voices = %+v %v", vs, err)
	}
	if client.FormatVoices(vs) != "default=vox@shadow, expressive=cb" {
		t.Errorf("format = %q", client.FormatVoices(vs))
	}
	if _, err := client.ParseVoices("vox"); err == nil {
		t.Error("a voice without a name passed")
	}
}
