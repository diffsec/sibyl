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
	t       *testing.T
	f       *fixture
	mu      sync.Mutex
	paths   []string
	reqs    []string
	metrics map[string]string
}

var ctxFlag = regexp.MustCompile(`--(?:ctx-size|context) (\d+)`)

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
	if metrics, ok := v.metrics[r.URL.Path]; ok {
		_, _ = w.Write([]byte(metrics))
		return
	}
	switch r.URL.Path {
	case "/unload":
		v.set(100, 200)
	case "/upstream/qwen4-35b-a3b-balanced/metrics":
		_, _ = w.Write([]byte(`{"engine":{"expert_cache_mib":4096,"max_context":12345,"kv":"fp16"}}`))
		return
	case "/v1/chat/completions":
		if strings.Contains(string(cfg), "--kv fp16") {
			v.set(100+10<<30, 200)
		} else {
			v.set(100+1000+ctx*6, 200+500+ctx*4)
		}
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

	if code, raw := f.doRaw(t, "POST", "/models/chat/measure"); code != http.StatusAccepted || !strings.Contains(string(raw), "[4096,16384]") {
		t.Fatalf("start = %d %s", code, raw)
	}
	if code, _ := f.doRaw(t, "POST", "/models/chat/measure"); code != http.StatusConflict {
		// The first run can finish first on a fast machine.
		t.Logf("a second start = %d", code)
	}
	j := waitMeasurement(t, f, "chat")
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
	j = waitMeasurement(t, f, "voice--voice-q8_0")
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

func waitMeasurement(t *testing.T, f *fixture, id string) MeasureJob {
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

func TestStackStrataKVMeasurement(t *testing.T) {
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
	const id = "qwen4-35b-a3b-balanced"
	write(t, filepath.Join(f.paths.Models, id, "Qwen4-35B-A3B-Balanced.strata"), "pack")
	const stack = `{"chat":"` + id + `"}`
	saveMeasurement := func(kv string) {
		t.Helper()
		m := Measurement{Model: id, ImageTag: f.server.ImageTag, StrataKV: kv,
			Contexts: []int{32768}, Bytes: [][]int64{{8 << 30, 0}}, ExpertCacheMiB: 4096}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.paths.measureFile(id), string(raw))
	}
	// Qwen4 measurements predating the new default do not identify their
	// cache format, so their reservations cannot safely admit a stack.
	saveMeasurement("")
	if code, out := f.putBytes(t, "/stacks/cache-stack", []byte(stack)); code != http.StatusUnprocessableEntity ||
		!strings.Contains(out, "automatic or unrecorded") || !strings.Contains(out, "measure it again") {
		t.Fatalf("legacy Qwen measurement = %d %s", code, out)
	}
	saveMeasurement("int8")
	if code, out := f.putBytes(t, "/stacks/cache-stack", []byte(stack)); code != http.StatusOK {
		t.Fatalf("default Qwen cache = %d %s", code, out)
	}
	if code, out := f.putBytes(t, "/models/"+id, []byte(`{"layout":"gpu:0","ctx_size":12345,"strata_kv":"fp16"}`)); code != http.StatusOK ||
		!strings.Contains(out, "measure it again") {
		t.Fatalf("change stacked model cache = %d %s", code, out)
	}
	checkSlotCommands(t, f, map[string]string{id: "--kv fp16"})
	cfg, err := os.ReadFile(f.paths.llamaSwapFile())
	if err != nil || strings.Contains(string(cfg), "cache-stack.chat:") {
		t.Fatalf("incompatible stack is still served: %s, %v", cfg, err)
	}
	_, raw := f.doRaw(t, "GET", "/stacks")
	var fits []StackFit
	if err := json.Unmarshal(raw, &fits); err != nil || len(fits) != 1 || fits[0].Fits ||
		!strings.Contains(fits[0].Error, "not fp16") {
		t.Fatalf("cache remeasurement status = %s, %v", raw, err)
	}
	// A disabled stack must not prevent measuring its standalone model.
	if code, raw := f.doRaw(t, "POST", "/models/"+id+"/measure"); code != http.StatusAccepted {
		t.Fatalf("remeasure stacked model = %d %s", code, raw)
	}
	job := waitMeasurement(t, f, id)
	if job.Status != "done" || job.Measurement == nil || job.Measurement.StrataKV != "fp16" ||
		job.Measurement.ExpertCacheMiB != 4096 || len(job.Measurement.Contexts) != 1 || job.Measurement.Contexts[0] != 12345 {
		t.Fatalf("cache measurement = %+v", job)
	}
	settings, err := models.LoadSettings(f.paths.settingsFile())
	if err != nil || settings[id].CtxSize != 12345 || settings[id].StrataKV != "fp16" {
		t.Fatalf("settings after remeasurement = %+v, %v", settings[id], err)
	}
	checkSlotCommands(t, f, map[string]string{id: "--kv fp16", "cache-stack.chat": "--kv fp16"})
	_, raw = f.doRaw(t, "GET", "/stacks")
	fits = nil
	if err := json.Unmarshal(raw, &fits); err != nil || len(fits) != 1 || !fits[0].Fits || !fits[0].Members[0].Measured {
		t.Fatalf("remeasured stack did not recover = %s, %v", raw, err)
	}
	// An explicit int8 measurement is also valid for the omitted default.
	saveMeasurement("int8")
	if code, out := f.putBytes(t, "/models/"+id, []byte(`{}`)); code != http.StatusOK || strings.Contains(out, "measure it again") {
		t.Fatalf("return to default cache = %d %s", code, out)
	}
	cfg, err = os.ReadFile(f.paths.llamaSwapFile())
	if err != nil || strings.Contains(string(cfg), " --kv ") || !strings.Contains(string(cfg), "cache-stack.chat:") {
		t.Fatalf("default cache command = %s, %v", cfg, err)
	}
}

func TestNemoChonkMeasurement(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings models.Settings
		context  int
		slots    int
		kv       string
		images   bool
		chunk    int
		fail     bool
		dynamic  int
	}{
		{"bf16 default", models.Settings{}, 32768, 0, "bf16", false, 4096, false, 0},
		{"native smaller chunk", models.Settings{}, 32768, 0, "bf16", false, 2048, false, 0},
		{"explicit zero mode", models.Settings{}, 32768, 0, "bf16", false, 2048, false, 0},
		{"single int8", models.Settings{Parallel: 1, StrataKV: "int8"}, 32768, 0, "int8", false, 4096, false, 0},
		{"two bf16", models.Settings{Parallel: 2}, 32768, 2, "bf16", false, 4096, false, 0},
		{"two int8", models.Settings{Parallel: 2, StrataKV: "int8"}, 32768, 2, "int8", false, 4096, false, 0},
		{"explicit 2048", models.Settings{StrataPrefill: 2048}, 32768, 0, "bf16", false, 2048, false, 0},
		{"explicit 4096", models.Settings{StrataPrefill: 4096}, 32768, 0, "bf16", false, 4096, false, 0},
		{"refused width", models.Settings{StrataPrefill: 2048}, 32768, 0, "bf16", false, 4096, true, 0},
		{"wrong explicit width", models.Settings{StrataPrefill: 4096}, 32768, 0, "bf16", false, 2048, true, 0},
		{"unreported explicit width", models.Settings{StrataPrefill: 2048}, 32768, 0, "bf16", false, 0, true, 0},
		{"unreported native width", models.Settings{}, 32768, 0, "bf16", false, 0, true, 0},
		{"negative width", models.Settings{}, 32768, 0, "bf16", false, -1, true, 0},
		{"wrong slots", models.Settings{Parallel: 2, StrataKV: "int8"}, 32768, 0, "int8", false, 4096, true, 0},
		{"wrong cache", models.Settings{Parallel: 2, StrataKV: "int8"}, 32768, 2, "bf16", false, 4096, true, 0},
		{"unreported cache", models.Settings{}, 32768, 0, "", false, 4096, true, 0},
		{"negative slots", models.Settings{}, 32768, -1, "bf16", false, 4096, true, 0},
		{"wrong context", models.Settings{Parallel: 2}, 65536, 2, "bf16", false, 4096, true, 0},
		{"wrong vision", models.Settings{Parallel: 2}, 32768, 2, "bf16", true, 4096, true, 0},
		{"dynamic single", models.Settings{StrataDynamicPrefill: true}, 32768, 0, "bf16", false, 2048, false, 1},
		{"dynamic two int8", models.Settings{Parallel: 2, StrataKV: "int8", StrataDynamicPrefill: true}, 32768, 2, "int8", false, 2048, false, 1},
		{"dynamic wrong base", models.Settings{StrataDynamicPrefill: true}, 32768, 0, "bf16", false, 4096, true, 1},
		{"dynamic missing base", models.Settings{StrataDynamicPrefill: true}, 32768, 0, "bf16", false, 0, true, 1},
		{"dynamic missing mode", models.Settings{StrataDynamicPrefill: true}, 32768, 0, "bf16", false, 2048, true, 0},
		{"dynamic invalid mode", models.Settings{StrataDynamicPrefill: true}, 32768, 0, "bf16", false, 2048, true, 2},
		{"automatic unexpected dynamic", models.Settings{}, 32768, 0, "bf16", false, 2048, true, 1},
		{"explicit unexpected dynamic", models.Settings{StrataPrefill: 2048}, 32768, 0, "bf16", false, 2048, true, 1},
		{"automatic invalid mode", models.Settings{}, 32768, 0, "bf16", false, 2048, true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.server.reloadWait = time.Millisecond
			const id = "nemochonk-nano-95b-a7b-compact"
			write(t, filepath.Join(f.paths.Models, id, "NemoChonk-Nano-95B-A7B-Compact.strata"), "pack")
			tc.settings.Layout = "gpu:0"
			raw, err := json.Marshal(tc.settings)
			if err != nil {
				t.Fatal(err)
			}
			if code, out := f.putBytes(t, "/models/"+id, raw); code != http.StatusOK {
				t.Fatalf("settings: %d %s", code, out)
			}
			engine := map[string]any{
				"max_context": tc.context, "batch_slots": tc.slots, "images": tc.images, "chunk": tc.chunk,
			}
			if tc.kv != "" {
				engine["kv"] = tc.kv
			}
			if tc.dynamic != 0 || tc.name == "explicit zero mode" {
				engine["dynamic_prefill"] = tc.dynamic
			}
			metrics, err := json.Marshal(map[string]any{"engine": engine})
			if err != nil {
				t.Fatal(err)
			}
			v := &fakeVRAM{t: t, f: f, metrics: map[string]string{"/upstream/" + id + "/metrics": string(metrics)}}
			for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
				v.paths = append(v.paths, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_used"))
			}
			v.set(100, 200)
			swap := httptest.NewServer(v)
			defer swap.Close()
			f.server.LlamaSwapURL = swap.URL
			if code, out := f.doRaw(t, "POST", "/models/"+id+"/measure"); code != http.StatusAccepted {
				t.Fatalf("start measurement: %d %s", code, out)
			}
			job := waitMeasurement(t, f, id)
			if tc.fail {
				if job.Status != "failed" || !strings.Contains(job.Error, "differ from the measurement settings") {
					t.Fatalf("incompatible engine report accepted: %+v", job)
				}
				if _, err := os.Stat(f.paths.measureFile(id)); !os.IsNotExist(err) {
					t.Fatalf("failed measurement saved a reservation: %v", err)
				}
				return
			}
			if job.Status != "done" || job.Measurement == nil || job.Measurement.StrataKV != tc.kv ||
				job.Measurement.Parallel != tc.settings.Parallel || job.Measurement.ExpertCacheMiB != 0 ||
				job.Measurement.StrataPrefill != tc.chunk || job.Measurement.StrataPrefillRequested != tc.settings.StrataPrefill ||
				job.Measurement.StrataDynamicPrefill != tc.settings.StrataDynamicPrefill ||
				!equal2(job.Measurement.Bytes, [][]int64{{1000 + 32768*6, 500 + 32768*4}}) {
				t.Fatalf("measurement lost native configuration or full peak: %+v", job)
			}
			settings, err := models.LoadSettings(f.paths.settingsFile())
			if err != nil || settings[id].CtxSize != tc.settings.CtxSize || settings[id].Parallel != tc.settings.Parallel ||
				settings[id].StrataKV != tc.settings.StrataKV || settings[id].StrataPrefill != tc.settings.StrataPrefill ||
				settings[id].StrataDynamicPrefill != tc.settings.StrataDynamicPrefill {
				t.Fatalf("measurement changed model settings: %+v %v", settings[id], err)
			}
		})
	}
}

func TestNemoChonkPrefillRefusal(t *testing.T) {
	f := newFixture(t)
	f.server.reloadWait = time.Millisecond
	const id = "nemochonk-nano-95b-a7b-compact"
	write(t, filepath.Join(f.paths.Models, id, "NemoChonk-Nano-95B-A7B-Compact.strata"), "pack")
	const setting = `{"layout":"gpu:0","strata_prefill":4096}`
	if code, out := f.putBytes(t, "/models/"+id, []byte(setting)); code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, out)
	}
	v := &fakeVRAM{t: t, f: f}
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		v.paths = append(v.paths, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_used"))
	}
	v.set(100, 200)
	swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			http.Error(w, "native engine refused prefill width", http.StatusUnprocessableEntity)
			return
		}
		v.ServeHTTP(w, r)
	}))
	defer swap.Close()
	f.server.LlamaSwapURL = swap.URL
	if code, out := f.doRaw(t, "POST", "/models/"+id+"/measure"); code != http.StatusAccepted {
		t.Fatalf("start measurement: %d %s", code, out)
	}
	if job := waitMeasurement(t, f, id); job.Status != "failed" || !strings.Contains(job.Error, "native engine refused prefill width") {
		t.Fatalf("refusal accepted as a measurement: %+v", job)
	}
	if _, err := os.Stat(f.paths.measureFile(id)); !os.IsNotExist(err) {
		t.Fatalf("refused width saved a peak: %v", err)
	}
	settings, err := models.LoadSettings(f.paths.settingsFile())
	if err != nil || settings[id].CtxSize != 0 || settings[id].StrataPrefill != 4096 {
		t.Fatalf("refusal changed model settings: %+v, %v", settings[id], err)
	}
}
