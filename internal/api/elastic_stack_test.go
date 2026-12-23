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
	for _, body := range []string{`{"parallel":3}`, `{"ctx_size":1048577}`, `{"ctx_size":4095}`, `{"strata_kv":"bf16"}`, `{"strata_kv":"fp16"}`,
		`{"strata_prefill":1024}`, `{"strata_prefill":-2048}`, `{"strata_prefill":8192}`,
		`{"strata_dynamic_prefill":true,"strata_prefill":2048}`, `{"strata_dynamic_prefill":true,"strata_prefill":4096}`} {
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
		ctx      int
		peaks    []int64
		vision   bool
		parallel int
		kv       string
		stale    bool
		want     int
	}{
		{32768, []int64{0, 22 << 30}, false, 0, "bf16", false, http.StatusUnprocessableEntity},
		{131072, []int64{22 << 30, 65536}, false, 0, "bf16", false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 22 << 30}, true, 0, "bf16", false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 24 << 30}, false, 0, "bf16", false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 22 << 30}, false, 2, "bf16", false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 22 << 30}, false, 0, "int8", false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 22 << 30}, false, 0, "", false, http.StatusUnprocessableEntity},
		{131072, []int64{0, 22 << 30}, false, 0, "bf16", true, http.StatusUnprocessableEntity},
		{131072, []int64{65536, 22 << 30}, false, 0, "bf16", false, http.StatusOK},
	} {
		tag := f.server.ImageTag
		if tc.stale {
			tag = "old-image"
		}
		raw, err := json.Marshal(Measurement{Model: id, ImageTag: tag, Vision: tc.vision, Parallel: tc.parallel, StrataKV: tc.kv, StrataPrefill: 4096,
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
	// A stack override must match the measured native slot count, not just
	// the standalone model's inherited default.
	if code, out := f.putBytes(t, "/stacks/nano", []byte(`{"chat":"`+id+`","parallel":2}`)); code != http.StatusUnprocessableEntity {
		t.Fatalf("reused a one-slot peak for two slots: %d %s", code, out)
	}
	if code, out := f.putBytes(t, "/models/"+id, []byte(`{"ctx_size":131072,"layout":"gpu:1","parallel":2,"strata_kv":"int8"}`)); code != http.StatusOK {
		t.Fatalf("opt-in model settings: %d %s", code, out)
	}
	raw, err := json.Marshal(Measurement{Model: id, ImageTag: f.server.ImageTag, Parallel: 2, StrataKV: "int8", StrataPrefill: 4096,
		Contexts: []int{131072}, Bytes: [][]int64{{65536, 22 << 30}}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.paths.measureFile(id), string(raw))
	for _, slots := range []int{0, 1, 2, 3} {
		body := `{"chat":"` + id + `","parallel":` + strconv.Itoa(slots) + `}`
		code, out := f.putBytes(t, "/stacks/nano", []byte(body))
		want := http.StatusOK
		if slots == 1 || slots == 3 {
			want = http.StatusUnprocessableEntity
		}
		if code != want {
			t.Fatalf("stack override %d: %d %s", slots, code, out)
		}
	}
	checkSlotCommands(t, f, map[string]string{id: "--parallel 2 --kv int8", "nano.chat": "--parallel 2 --kv int8"})
}

func TestNemoChonkPeerReservation(t *testing.T) {
	f := newFixture(t)
	const id = "nemochonk-nano-95b-a7b-compact"
	write(t, filepath.Join(f.paths.Models, id, "NemoChonk-Nano-95B-A7B-Compact.strata"), "pack")
	raw, err := json.Marshal(Measurement{Model: id, ImageTag: f.server.ImageTag, StrataKV: "int8", Parallel: 2,
		StrataPrefill: 2048, StrataDynamicPrefill: true, Contexts: []int{32768}, Bytes: [][]int64{{20 << 30, 0}}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.paths.measureFile(id), string(raw))
	m := models.Model{ID: id, Engine: models.EngineStrata, Family: models.StrataNemoChonk}
	hw := hardware.Config{GPUs: []int{0, 1}}
	cards := []gpu.GPU{{Index: 0, VRAMTotal: 24 << 30}, {Index: 1, VRAMTotal: 24 << 30}}
	settings := models.Settings{Layout: "gpu:0", CtxSize: 32768, Parallel: 2, StrataKV: "int8", StrataDynamicPrefill: true, Args: []string{"--hip-peer"}}
	fit := func(held int64) chatFit {
		_, cf := f.server.stackChat(m, settings, 0, hw, cards, map[int]int64{1: held}, nil)
		return cf
	}
	if cf := fit(11 << 30); cf.err != nil || cf.perGPU[1] != 8<<30 || cf.perGPU[0] != 20<<30 {
		t.Fatalf("peer and primary budget: %+v", cf)
	}
	if cf := fit(17 << 30); cf.err == nil || !strings.Contains(cf.err.Error(), "--hip-peer") {
		t.Fatalf("peer cannot crowd out companions: %+v", cf)
	}
	settings.Args = nil
	if cf := fit(17 << 30); cf.err != nil || cf.perGPU[1] != 0 {
		t.Fatalf("single card: %+v", cf)
	}
}

func TestNemoChonkPrefillStack(t *testing.T) {
	f := newFixture(t)
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		write(t, filepath.Join(f.paths.SysfsRoot, "devices", addr, "mem_info_vram_total"), strconv.Itoa(24<<30))
	}
	const id = "nemochonk-nano-95b-a7b-compact"
	write(t, filepath.Join(f.paths.Models, id, "NemoChonk-Nano-95B-A7B-Compact.strata"), "pack")
	const stack = `{"chat":"` + id + `"}`
	putModel := func(size int, dynamic bool) string {
		t.Helper()
		code, out := f.putBytes(t, "/models/"+id, []byte(`{"layout":"gpu:0","ctx_size":32768,"strata_prefill":`+strconv.Itoa(size)+`,"strata_dynamic_prefill":`+strconv.FormatBool(dynamic)+`}`))
		if code != http.StatusOK {
			t.Fatalf("set prefill %d: %d %s", size, code, out)
		}
		return out
	}
	store := func(requested, effective int, dynamic bool) {
		t.Helper()
		raw, err := json.Marshal(Measurement{Model: id, ImageTag: f.server.ImageTag, StrataKV: "bf16",
			StrataPrefill: effective, StrataPrefillRequested: requested, StrataDynamicPrefill: dynamic,
			Contexts: []int{32768}, Bytes: [][]int64{{20 << 30, 0}}})
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.paths.measureFile(id), string(raw))
	}
	reject := func() {
		t.Helper()
		if code, out := f.putBytes(t, "/stacks/prefill", []byte(stack)); code != http.StatusUnprocessableEntity ||
			!strings.Contains(out, "prefill chunk measurement") {
			t.Fatalf("reused incompatible peak: %d %s", code, out)
		}
		if code, out := f.do(t, "POST", "/stacks/prefill/fit", stack, true); code != http.StatusOK || out["fits"] != false {
			t.Fatalf("preview reused incompatible peak: %d %v", code, out)
		}
	}
	accept := func() {
		t.Helper()
		if code, out := f.putBytes(t, "/stacks/prefill", []byte(stack)); code != http.StatusOK {
			t.Fatalf("matching prefill measurement: %d %s", code, out)
		}
	}
	putModel(0, false)
	store(0, 0, false)
	reject() // A legacy peak does not identify its effective width.
	store(0, 2048, false)
	accept()
	for _, size := range []int{4096, 2048, 0} {
		if out := putModel(size, false); !strings.Contains(out, "prefill chunk measurement") {
			t.Fatalf("width change did not invalidate the stack: %s", out)
		}
		cfg, err := os.ReadFile(f.paths.llamaSwapFile())
		if err != nil || strings.Contains(string(cfg), "prefill.chat:") {
			t.Fatalf("incompatible stack is still served: %s, %v", cfg, err)
		}
		reject()
		if size != 0 {
			wrong := 2048
			if size == 2048 {
				wrong = 4096
			}
			store(size, wrong, false) // A matching request is not enough without the effective width.
			reject()
		}
		effective := size
		if effective == 0 {
			effective = 2048
		}
		store(size, effective, false)
		accept()
		settings, err := models.LoadSettings(f.paths.settingsFile())
		if err != nil || settings[id].StrataPrefill != size || settings[id].StrataDynamicPrefill {
			t.Fatalf("stack changed the inherited prefill setting: %+v, %v", settings[id], err)
		}
		if size != 0 {
			flag := "--prefill " + strconv.Itoa(size)
			checkSlotCommands(t, f, map[string]string{id: flag, "prefill.chat": flag})
		} else if cfg, err := os.ReadFile(f.paths.llamaSwapFile()); err != nil || strings.Contains(string(cfg), " --prefill ") {
			t.Fatalf("automatic width became pinned: %s, %v", cfg, err)
		}
	}
	for _, size := range []int{0, 2048, 4096} {
		if out := putModel(0, true); !strings.Contains(out, "prefill chunk measurement") {
			t.Fatalf("dynamic mode reused a static peak: %s", out)
		}
		reject()
		store(0, 2048, false)
		reject() // Equal base widths do not make the modes interchangeable.
		for _, base := range []int{0, 4096} {
			store(0, base, true)
			reject()
		}
		store(0, 2048, true)
		accept()
		checkSlotCommands(t, f, map[string]string{id: "--dynamic-prefill", "prefill.chat": "--dynamic-prefill"})
		settings, err := models.LoadSettings(f.paths.settingsFile())
		if err != nil || !settings[id].StrataDynamicPrefill || settings[id].StrataPrefill != 0 {
			t.Fatalf("stack changed dynamic prefill settings: %+v, %v", settings[id], err)
		}
		if out := putModel(size, false); !strings.Contains(out, "prefill chunk measurement") {
			t.Fatalf("static mode reused a dynamic peak: %s", out)
		}
		reject()
		effective := size
		if effective == 0 {
			effective = 2048
		}
		store(size, effective, false)
		accept()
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
		kv := ""
		prefill := 0
		if id == "nano" {
			kv = "bf16"
			prefill = 4096
		}
		raw, err := json.Marshal(Measurement{Model: id, ImageTag: f.server.ImageTag, StrataKV: kv, StrataPrefill: prefill, Contexts: []int{262144}, Bytes: [][]int64{peak}})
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
