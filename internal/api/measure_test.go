package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diffsec/sibyl/internal/models"
)

// fakeVRAM stands in for llama-swap and the GPUs' sysfs files. A chat model
// takes a base plus a cost per token of the context in the llama-swap
// config, and a speech model peaks during its request.
type fakeVRAM struct {
	t     *testing.T
	f     *fixture
	mu    sync.Mutex
	paths []string
	reqs  []string
}

var ctxFlag = regexp.MustCompile(`--ctx-size (\d+)`)

func (v *fakeVRAM) set(used ...int64) {
	v.t.Helper()
	for i, p := range v.paths {
		if err := os.WriteFile(p, []byte(strconv.FormatInt(used[i], 10)), 0o600); err != nil {
			v.t.Error(err)
		}
	}
}

func (v *fakeVRAM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.reqs = append(v.reqs, r.URL.Path)
	cfg, _ := os.ReadFile(v.f.paths.llamaSwapFile())
	ctx := int64(0)
	if m := ctxFlag.FindSubmatch(cfg); m != nil {
		ctx, _ = strconv.ParseInt(string(m[1]), 10, 64)
	}
	switch r.URL.Path {
	case "/unload":
		v.set(100, 200)
	case "/v1/chat/completions":
		v.set(100+1000+ctx*6, 200+500+ctx*4)
		_, _ = w.Write([]byte(`{"timings":{"predicted_n":8,"predicted_ms":10}}`))
		return
	case "/v1/audio/speech":
		v.set(100, 200+3000)
		time.Sleep(30 * time.Millisecond)
		v.set(100, 200+2500)
		_, _ = w.Write([]byte("RIFF"))
		return
	default:
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte("{}"))
}

// TestMeasure checks that a chat model is measured at two contexts, that the
// difference gives its memory per token, that a speech model's peak counts,
// that the context setting comes back, and that GET /models shows the result.
func TestMeasure(t *testing.T) {
	f := newFixture(t)
	f.server.reloadWait = time.Millisecond
	v := &fakeVRAM{t: t, f: f}
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		dev := filepath.Join(f.paths.SysfsRoot, "devices", addr)
		write(t, filepath.Join(dev, "mem_info_vram_total"), strconv.Itoa(24<<30))
		v.paths = append(v.paths, filepath.Join(dev, "mem_info_vram_used"))
	}
	v.set(100, 200)
	swap := httptest.NewServer(v)
	defer swap.Close()
	f.server.LlamaSwapURL = swap.URL

	write(t, filepath.Join(f.paths.Models, "chat", "chat.gguf"), ggufFile(t,
		map[string]any{"general.architecture": "llama", "llama.block_count": 1, "llama.context_length": 32768}))
	write(t, filepath.Join(f.paths.Models, "voice", "voice-Q8_0.gguf"), ggufFile(t,
		map[string]any{"general.architecture": "qwen3", "qwen3.block_count": 1, "qwen3.context_length": 32768}))
	write(t, filepath.Join(f.paths.Models, "voice", "mmproj-voice-F16.gguf"),
		ggufFile(t, map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true, "clip.has_gen_audio_encoder": true}))
	if code, b := f.do(t, "PUT", "/models/chat", `{"ctx_size":12345,"hidden":true,"parallel":2}`, true); code != http.StatusOK {
		t.Fatalf("settings = %d %v", code, b)
	}
	// Only one model may carry a --ctx-size flag for the fake to read.
	if code, b := f.do(t, "PUT", "/models/chat-14b", `{"hidden":true}`, true); code != http.StatusOK {
		t.Fatalf("settings = %d %v", code, b)
	}

	wait := func(id string) MeasureJob {
		t.Helper()
		for range 500 {
			_, raw := f.doRaw(t, "GET", "/models/"+id+"/measure")
			var j MeasureJob
			if err := json.Unmarshal(raw, &j); err == nil && j.Status != "running" && j.Status != "" {
				return j
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s: the measurement did not finish", id)
		return MeasureJob{}
	}

	if code, raw := f.doRaw(t, "POST", "/models/chat/measure"); code != http.StatusAccepted || !strings.Contains(string(raw), "[4096,16384]") {
		t.Fatalf("start = %d %s", code, raw)
	}
	if code, _ := f.doRaw(t, "POST", "/models/chat/measure"); code != http.StatusConflict {
		// The first run can finish first on a fast machine.
		t.Logf("a second start = %d", code)
	}
	j := wait("chat")
	if j.Status != "done" || j.Measurement == nil {
		t.Fatalf("chat = %+v", j)
	}
	m := j.Measurement
	if m.Parallel != 2 {
		t.Errorf("measured slot setting = %d, want 2", m.Parallel)
	}
	if want := [][]int64{{1000 + 4096*6, 500 + 4096*4}, {1000 + 16384*6, 500 + 16384*4}}; !equal2(m.Bytes, want) {
		t.Errorf("bytes = %v, want %v", m.Bytes, want)
	}
	if m.BytesPerToken != 10 || m.Stale {
		t.Errorf("bytes per token = %d, stale %v", m.BytesPerToken, m.Stale)
	}
	settings, err := models.LoadSettings(f.paths.settingsFile())
	if err != nil || settings["chat"].CtxSize != 12345 || !settings["chat"].Hidden {
		t.Errorf("settings after the measurement = %+v, %v", settings["chat"], err)
	}

	// The speech model's figure is its peak, less the idle GPU.
	if code, b := f.do(t, "PUT", "/models/chat", `{"hidden":true}`, true); code != http.StatusOK {
		t.Fatalf("settings = %d %v", code, b)
	}
	if code, raw := f.doRaw(t, "POST", "/models/voice--voice-q8_0/measure"); code != http.StatusAccepted || !strings.Contains(string(raw), "[4096]") {
		t.Fatalf("start voice = %d %s", code, raw)
	}
	j = wait("voice--voice-q8_0")
	if j.Status != "done" || j.Measurement == nil || !equal2(j.Measurement.Bytes, [][]int64{{0, 3000}}) || j.Measurement.Kind != models.KindSpeech {
		t.Fatalf("voice = %+v", j)
	}

	_, raw := f.doRaw(t, "GET", "/models")
	var list []modelView
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, mv := range list {
		if mv.ID == "chat" && (mv.Measured == nil || mv.Measured.BytesPerToken != 10) {
			t.Errorf("GET /models chat measured = %+v", mv.Measured)
		}
	}
	f.server.ImageTag = "sha-newer"
	if m := f.server.readMeasurement("chat"); m == nil || !m.Stale {
		t.Errorf("after an update: %+v, want stale", m)
	}
	if code, _ := f.doRaw(t, "GET", "/models/chat-14b/measure"); code != http.StatusNotFound {
		t.Errorf("no measurement = %d, want 404", code)
	}
	if code, _ := f.doRaw(t, "POST", "/models/gone/measure"); code != http.StatusNotFound {
		t.Errorf("a missing model = %d, want 404", code)
	}
}

func equal2(a, b [][]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				return false
			}
		}
	}
	return true
}
