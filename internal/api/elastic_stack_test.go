package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/diffsec/sibyl/internal/gpu"
	"github.com/diffsec/sibyl/internal/hardware"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/router"
	"github.com/diffsec/sibyl/internal/stacks"
)

func TestElasticStack(t *testing.T) {
	f := newFixture(t)
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		dev := filepath.Join(f.paths.SysfsRoot, "devices", addr)
		write(t, filepath.Join(dev, "mem_info_vram_total"), strconv.Itoa(24<<30))
		write(t, filepath.Join(dev, "mem_info_vram_used"), "0")
	}
	const chat = "qwen4-35b-a3b-balanced"
	write(t, filepath.Join(f.paths.Models, chat, "Qwen4-35B-A3B-Balanced.strata"), "pack")
	write(t, filepath.Join(f.paths.Models, "voice", "voice-Q8_0.gguf"), ggufFile(t,
		map[string]any{"general.architecture": "qwen3", "qwen3.block_count": 1, "qwen3.context_length": 32768}))
	write(t, filepath.Join(f.paths.Models, "voice", "mmproj-voice-F16.gguf"),
		ggufFile(t, map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true, "clip.has_gen_audio_encoder": true}))
	put := func(path, data string) {
		t.Helper()
		if code, out := f.putBytes(t, path, []byte(data)); code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, code, out)
		}
	}
	put("/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`)
	put("/models/chat-14b", `{"embedding":true}`)
	put("/models/"+chat, `{"layout":"gpu:0","parallel":2,"ctx_size":262144}`)
	const stack = `{"chat":"` + chat + `","min_ctx":262144,"speech":[{"name":"default","model":"voice--voice-q8_0"}]}`
	store := func(m Measurement) {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.paths.measureFile(m.Model), string(b))
	}
	store(Measurement{Model: "voice--voice-q8_0", ImageTag: "test", Contexts: []int{4096}, Bytes: [][]int64{{0, 4 << 30}}})
	m := Measurement{Model: chat, ImageTag: "test", Contexts: []int{262144}, Parallel: 2, StrataKV: "int8",
		Bytes: [][]int64{{23 << 30, 128 << 10}}, ExpertCacheMiB: 8192}
	store(m)
	put("/stacks/trial", stack)
	_, raw := f.doRaw(t, "GET", "/stacks")
	var fits []StackFit
	if err := json.Unmarshal(raw, &fits); err != nil || len(fits) != 1 || !fits[0].Fits || fits[0].ChatCtx != 262144 {
		t.Fatalf("fit: %s, %v", raw, err)
	}
	fit := fits[0]
	if fit.GPUs[0].Voice != 4<<30 || fit.GPUs[0].Chat != 18<<30 || fit.GPUs[1].Chat != 0 || fit.Members[0].Measured {
		t.Fatalf("fixed allocations or headroom lost: %+v", fit)
	}
	var list []router.LocalStack
	raw, err := os.ReadFile(f.paths.routerFile(router.StacksName))
	if err != nil || json.Unmarshal(raw, &list) != nil || len(list) != 1 || !slices.Equal(list[0].Preload, []string{"chat-14b", "trial.speech.default"}) {
		t.Fatalf("cold start prerequisites: %s, %v", raw, err)
	}
	for _, failVoice := range []bool{true, false} {
		calls := make(chan string, 4)
		swap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls <- r.URL.Path
			if failVoice && strings.Contains(r.URL.Path, "speech") {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}))
		f.server.LlamaSwapURL = swap.URL
		if code, out := f.doRaw(t, "POST", "/stacks/trial/load"); code != http.StatusAccepted {
			t.Fatalf("load: %d %s", code, out)
		}
		var r Running
		for range 500 {
			r = Running{}
			f.server.loads.view(&r)
			if len(r.Loading) == 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		swap.Close()
		close(calls)
		var got []string
		for path := range calls {
			got = append(got, path)
		}
		want := []string{"/upstream/chat-14b/health", "/upstream/trial.speech.default/health"}
		if !failVoice {
			want = append(want, "/upstream/trial.chat/health")
		}
		if !slices.Equal(got, want) || len(r.Loading) != 0 || (r.Errors["stack:trial"] != "") != failVoice {
			t.Fatalf("failed voice %t: loads %v, status %+v", failVoice, got, r)
		}
	}
	for why, change := range map[string]func(*Measurement){
		"no cache evidence":      func(m *Measurement) { m.ExpertCacheMiB = 0 },
		"too little reclaimable": func(m *Measurement) { m.ExpertCacheMiB = 5120 },
		"larger than peak":       func(m *Measurement) { m.ExpertCacheMiB = 24576 },
		"other GPU":              func(m *Measurement) { m.Bytes = [][]int64{{0, 23 << 30}} },
		"other slots":            func(m *Measurement) { m.Parallel = 1 },
		"other context":          func(m *Measurement) { m.Contexts = []int{16384} },
		"other vision":           func(m *Measurement) { m.Vision = true },
	} {
		bad := m
		change(&bad)
		store(bad)
		if code, out := f.putBytes(t, "/stacks/trial", []byte(stack)); code != http.StatusUnprocessableEntity {
			t.Errorf("%s accepted: %d %s", why, code, out)
		}
	}
}

func TestNemoChonkStack(t *testing.T) {
	f := newFixture(t)
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		write(t, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_total"), strconv.Itoa(24<<30))
	}
	const id = "nemochonk-nano-95b-a7b-compact"
	write(t, filepath.Join(f.paths.Models, id, "NemoChonk-Nano-95B-A7B-Compact.strata"), "pack")
	write(t, filepath.Join(f.paths.Models, id, "tokenizer", "tokenizer.json"), "{}")
	f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`, true)
	for _, body := range []string{`{"parallel":2}`, `{"ctx_size":1048577}`, `{"ctx_size":4095}`, `{"strata_kv":"int8"}`} {
		if code, out := f.putBytes(t, "/models/"+id, []byte(body)); code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid settings %s: %d %s", body, code, out)
		}
	}
	if code, out := f.putBytes(t, "/models/"+id, []byte(`{"ctx_size":131072,"layout":"gpu:1"}`)); code != http.StatusOK {
		t.Fatalf("model settings: %d %s", code, out)
	}
	m := models.Model{ID: id, Engine: models.EngineStrata, Family: models.StrataNemoChonk}
	if got := f.server.measureContexts(m, models.Settings{CtxSize: 131072}); !slices.Equal(got, []int{131072}) {
		t.Fatalf("measurement contexts: %v", got)
	}
	for _, tc := range []struct {
		ctx    int
		peaks  []int64
		vision bool
		want   int
	}{
		{32768, []int64{0, 22 << 30}, false, http.StatusUnprocessableEntity},
		{131072, []int64{22 << 30, 65536}, false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 22 << 30}, true, http.StatusUnprocessableEntity},
		{131072, []int64{0, 24 << 30}, false, http.StatusUnprocessableEntity},
		{131072, []int64{65536, 22 << 30}, false, http.StatusOK},
	} {
		raw, err := json.Marshal(Measurement{Model: id, ImageTag: f.server.ImageTag, Vision: tc.vision,
			Contexts: []int{tc.ctx}, Bytes: [][]int64{tc.peaks}})
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.paths.measureFile(id), string(raw))
		if code, out := f.putBytes(t, "/stacks/nano", []byte(`{"chat":"`+id+`"}`)); code != tc.want {
			t.Fatalf("measurement %+v: %d %s", tc, code, out)
		}
	}
	_, raw := f.doRaw(t, "GET", "/stacks")
	var fits []StackFit
	if err := json.Unmarshal(raw, &fits); err != nil || len(fits) != 1 || !fits[0].Fits ||
		fits[0].GPUs[0].Chat != 0 || fits[0].GPUs[1].Chat != 22<<30 {
		t.Fatalf("stack did not reserve the peak on one GPU: %s", raw)
	}
}

func TestNemoChonkReservesCardBeforeVoices(t *testing.T) {
	f := newFixture(t)
	const gib = 1 << 30
	hw := hardware.Config{Backend: hardware.BackendHIP, GPUs: []int{0, 1}, Layout: hardware.LayoutSpan}
	gpus := []gpu.GPU{{Index: 0, VRAMTotal: 24 * gib}, {Index: 1, VRAMTotal: 24 * gib}}
	installed := []models.Model{
		{ID: "nano", Engine: models.EngineStrata, Family: models.StrataNemoChonk},
		{ID: "vox", Kind: models.KindSpeech},
		{ID: "box", Kind: models.KindSpeech},
	}
	st := stacks.Stack{Chat: "nano", Speech: []stacks.Voice{{Name: "default", Model: "vox"}, {Name: "expressive", Model: "box"}}}
	settings := map[string]models.Settings{"nano": {Layout: "gpu:0", CtxSize: 262144}}
	for id, peak := range map[string][]int64{"nano": {22 * gib, 65536}, "vox": {0, 7 * gib}, "box": {0, 3 * gib}} {
		raw, err := json.Marshal(Measurement{Model: id, ImageTag: f.server.ImageTag, Contexts: []int{262144}, Bytes: [][]int64{peak}})
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.paths.measureFile(id), string(raw))
	}
	resident := map[int]int64{1: 2 * gib}
	fit := f.server.fitStack("trial", st, installed, settings, settings, hw, gpus, resident)
	if !fit.Fits || fit.GPUs[0].Chat != 22*gib || fit.GPUs[0].Voice != 0 ||
		fit.GPUs[1].Voice != 10*gib || fit.GPUs[1].Embedding != 2*gib {
		t.Fatalf("unexpected reservation: %+v", fit)
	}
	for _, member := range fit.plan.Members[1:] {
		if member.Settings.Layout != "gpu:1" {
			t.Errorf("%s assigned %s", member.Entry, member.Settings.Layout)
		}
	}
	// The second voice must not consume chat memory or the 512 MiB margin.
	resident[1] = 14 * gib
	if fit := f.server.fitStack("trial", st, installed, settings, settings, hw, gpus, resident); fit.Fits {
		t.Fatal("admitted two voices without headroom")
	}
}
