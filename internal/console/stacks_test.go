package console

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestStacksPages checks the stack list, the dry-run fit before a save,
// that a stack that does not fit offers no save, and the clip upload.
func TestStacksPages(t *testing.T) {
	h := newHarness(t)
	h.login()
	w := h.do("GET", "/console/stacks", nil, false)
	body := w.Body.String()
	for _, want := range []string{"<h2 class=\"mono\">hermes</h2>", "chat context 64000 tokens (min_ctx 64000)", `class="seg-v"`, `class="seg-c"`,
		"aria-label=\"GPU 0: 14.4 GiB of 24.0 GiB used, voice 6.8 GiB, chat 7.7 GiB\"", "estimated", "speaker shadow",
		"vox has no measurement", "/console/stacks/edit?name=hermes", `enctype="multipart/form-data"`} {
		if !strings.Contains(body, want) {
			t.Errorf("stacks page lacks %q", want)
		}
	}
	// A clip in use has no delete button. A free clip has one.
	if strings.Count(body, `action="/console/stacks/voice/delete"`) != 1 {
		t.Errorf("delete buttons for clips = %d, want 1", strings.Count(body, `action="/console/stacks/voice/delete"`))
	}

	w = h.do("GET", "/console/stacks/edit?name=hermes", nil, false)
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, `<option value="qwen" selected>`) ||
		!strings.Contains(body, `value="64000"`) || !strings.Contains(body, `<option value="shadow" selected>shadow</option>`) {
		t.Errorf("edit page = %d:\n%s", w.Code, body)
	}
	if w := h.do("GET", "/console/stacks/edit?name=nope", nil, false); w.Code != http.StatusNotFound {
		t.Errorf("edit of a missing stack = %d", w.Code)
	}

	form := url.Values{"new": {"1"}, "name": {"new1"}, "chat": {"qwen"}, "min_ctx": {"90000"}, "rows": {"3"},
		"voice_name_0": {"default"}, "voice_model_0": {"vox"}, "voice_speaker_0": {"shadow"}, "voice_name_2": {"second"}, "voice_model_2": {"vox"}}
	w = h.do("POST", "/console/stacks/fit", form, true)
	body = w.Body.String()
	if !strings.Contains(body, "less than min_ctx 90000 &lt;b&gt;") || !strings.Contains(body, "cannot apply") || strings.Contains(body, "Save and apply") {
		t.Errorf("a failed fit offers a save:\n%s", body)
	}
	form.Set("min_ctx", "32000")
	w = h.do("POST", "/console/stacks/fit", form, true)
	if body := w.Body.String(); !strings.Contains(body, "New fit") || !strings.Contains(body, `formaction="/console/stacks/save"`) {
		t.Errorf("a fit that passes offers no save:\n%s", body)
	}
	for _, c := range h.api.calls {
		if strings.HasPrefix(c, "PUT /stacks/") {
			t.Fatalf("the dry run saved: %v", h.api.calls)
		}
	}
	w = h.do("POST", "/console/stacks/save", form, true)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("save = %d %s", w.Code, w.Body)
	}
	saved := h.api.body("PUT /stacks/new1")
	speech, _ := saved["speech"].([]any)
	if saved["chat"] != "qwen" || saved["min_ctx"] != float64(32000) || len(speech) != 2 {
		t.Fatalf("saved stack = %v", saved)
	}
	if v, _ := speech[1].(map[string]any); v["name"] != "second" || v["speaker"] != nil {
		t.Errorf("second voice = %v", v)
	}

	// The clip upload sends the file as it is.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("name", "shadow")
	fw, _ := mw.CreateFormFile("clip", "shadow.wav")
	_, _ = fw.Write([]byte("RIFF....WAVEfmt "))
	_ = mw.Close()
	r := httptest.NewRequest("POST", "https://"+testHost+"/console/stacks/voice", &buf)
	r.Host = testHost
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Origin", "https://"+testHost)
	r.Header.Set("X-Forwarded-For", h.addr)
	r.AddCookie(&http.Cookie{Name: CookieName, Value: h.jar})
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "clip+shadow+saved") {
		t.Fatalf("upload = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if b := h.api.body("PUT /voices/shadow"); b["bytes"] != 16 || b["head"] != "RIFF" {
		t.Errorf("uploaded clip = %v", b)
	}
}
