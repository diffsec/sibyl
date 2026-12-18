package api

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/router"
	"github.com/diffsec/sibyl/internal/stacks"
)

// testWAV is a mono 16-bit WAV file of the given length at 16 kHz.
func testWAV(seconds int) []byte {
	const rate = 16000
	b := []byte("RIFF\x00\x00\x00\x00WAVEfmt ")
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, rate*2)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(rate*2*seconds))
	return append(b, make([]byte, rate*2*seconds)...)
}

func (f *fixture) putBytes(t *testing.T, path string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, f.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// TestStacks checks the stack routes: the fit with a measured speech
// member and a Strata chat model, the llama-swap entries, the router's
// stack list with the owner's clip, and the refusals.
func TestStacks(t *testing.T) {
	f := newFixture(t)
	for _, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		dev := filepath.Join(f.paths.SysfsRoot, "devices", addr)
		write(t, filepath.Join(dev, "mem_info_vram_total"), strconv.Itoa(24<<30))
		write(t, filepath.Join(dev, "mem_info_vram_used"), "0")
	}
	const chat = "inkling-2-mini-sq-20"
	write(t, filepath.Join(f.paths.Models, chat, "Inkling-2-Mini-SQ-20.strata"), "pack")
	const voice = "voice--voice-q8_0"
	write(t, filepath.Join(f.paths.Models, "voice", "voice-Q8_0.gguf"), ggufFile(t,
		map[string]any{"general.architecture": "qwen3", "qwen3.block_count": 1, "qwen3.context_length": 32768}))
	write(t, filepath.Join(f.paths.Models, "voice", "mmproj-voice-F16.gguf"),
		ggufFile(t, map[string]any{"general.type": "mmproj", "clip.has_audio_encoder": true, "clip.has_gen_audio_encoder": true}))

	hermes := `{"chat":"` + chat + `","min_ctx":65536,"speech":[{"name":"default","model":"` + voice + `","speaker":"shadow"}]}`

	// The clip comes first, and the Strata model needs a measurement.
	if code, out := f.putBytes(t, "/stacks/hermes", []byte(hermes)); code != http.StatusUnprocessableEntity || !strings.Contains(out, "no such clip") {
		t.Fatalf("no clip = %d %s", code, out)
	}
	if code, out := f.putBytes(t, "/voices/shadow", []byte("not audio")); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad clip = %d %s", code, out)
	}
	if code, out := f.putBytes(t, "/voices/long", testWAV(61)); code != http.StatusUnprocessableEntity || !strings.Contains(out, "61 seconds") {
		t.Fatalf("long clip = %d %s", code, out)
	}
	clip := testWAV(2)
	if code, out := f.putBytes(t, "/voices/shadow", clip); code != http.StatusOK || !strings.Contains(out, `"format":"wav"`) {
		t.Fatalf("clip = %d %s", code, out)
	}
	if code, out := f.putBytes(t, "/stacks/hermes", []byte(hermes)); code != http.StatusUnprocessableEntity || !strings.Contains(out, "measure it first") {
		t.Fatalf("no measurement = %d %s", code, out)
	}

	measure := func(id string, m Measurement) {
		t.Helper()
		m.Model, m.ImageTag = id, f.server.ImageTag
		b, _ := json.Marshal(m)
		write(t, f.paths.measureFile(id), string(b))
	}
	// The pack uses 8 and 11 GiB, and the voice model 7.5 GiB.
	measure(chat, Measurement{Contexts: []int{4096, 16384}, Bytes: [][]int64{{8 << 30, 11 << 30}, {8 << 30, 11 << 30}}, BytesPerToken: 100})
	measure(voice, Measurement{Contexts: []int{4096}, Bytes: [][]int64{{0, 7680 << 20}}})

	code, out := f.putBytes(t, "/stacks/hermes", []byte(hermes))
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, out)
	}
	cfg, err := os.ReadFile(f.paths.llamaSwapFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hermes.chat:", "hermes.speech.default:", "--context 65536", "stack-hermes:"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("llama-swap config lacks %q:\n%s", want, cfg)
		}
	}
	var list []router.LocalStack
	raw, err := os.ReadFile(f.paths.routerFile(router.StacksName))
	if err != nil || json.Unmarshal(raw, &list) != nil || len(list) != 1 {
		t.Fatalf("router stacks = %s %v", raw, err)
	}
	ls := list[0]
	if ls.Chat != "hermes.chat" || ls.Context != 65536 || len(ls.Speech) != 1 || ls.Speech[0].Speaker != base64.StdEncoding.EncodeToString(clip) ||
		len(ls.Members) != 2 {
		t.Errorf("router stack = %+v", ls)
	}

	_, raw = f.doRaw(t, "GET", "/stacks")
	var fits []StackFit
	if err := json.Unmarshal(raw, &fits); err != nil || len(fits) != 1 {
		t.Fatalf("GET /stacks = %s %v", raw, err)
	}
	fit := fits[0]
	if !fit.Fits || fit.ChatCtx != 65536 || len(fit.Members) != 2 || fit.Members[0].Role != stacks.RoleChat {
		t.Fatalf("fit = %+v", fit)
	}
	// The voice member goes to the GPU with the most free memory: both
	// are empty, so GPU 0.
	if v := fit.Members[1]; len(v.GPUs) != 1 || v.GPUs[0] != 0 || !v.Measured || v.Bytes != 7680<<20 {
		t.Errorf("voice member = %+v", v)
	}
	if !strings.Contains(string(cfg), "--device ROCm0") {
		t.Errorf("the voice entry is not on GPU 0:\n%s", cfg)
	}

	// The dry run gives the fit, and writes nothing.
	before, _ := os.ReadFile(f.paths.stacksFile())
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/stacks/other/fit", strings.NewReader(`{"chat":"`+chat+`","speech":[{"name":"default","model":"gone"}]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var dry StackFit
	_ = json.NewDecoder(resp.Body).Decode(&dry)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || dry.Fits || dry.Name != "other" || !strings.Contains(dry.Error, "gone") {
		t.Errorf("dry run = %d %+v", resp.StatusCode, dry)
	}
	if after, _ := os.ReadFile(f.paths.stacksFile()); !bytes.Equal(before, after) {
		t.Error("the dry run changed stacks.yaml")
	}
	if ls.ChatModel != chat {
		t.Errorf("router stack chat_model = %q", ls.ChatModel)
	}

	// 8 + 7.5 GiB on GPU 0 fits, but a bigger voice does not.
	measure(voice, Measurement{Contexts: []int{4096}, Bytes: [][]int64{{0, 17 << 30}}})
	if code, out := f.putBytes(t, "/stacks/hermes", []byte(hermes)); code != http.StatusUnprocessableEntity || !strings.Contains(out, "largest voice members") {
		t.Fatalf("too big = %d %s", code, out)
	}
	if st, _ := stacks.Load(f.paths.stacksFile()); st.Stacks["hermes"].Chat != chat {
		t.Errorf("a failed put changed stacks.yaml: %+v", st)
	}

	for path, want := range map[string]int{
		"/stacks/" + chat: http.StatusUnprocessableEntity, // the ID of a model
		"/stacks/auto":    http.StatusUnprocessableEntity,
	} {
		if code, out := f.putBytes(t, path, []byte(hermes)); code != want {
			t.Errorf("%s = %d %s, want %d", path, code, out, want)
		}
	}
	if code, _ := f.doRaw(t, "DELETE", "/voices/shadow"); code != http.StatusConflict {
		t.Errorf("delete a clip in use = %d, want 409", code)
	}
	if code, _ := f.doRaw(t, "DELETE", "/models/"+voice); code != http.StatusConflict {
		t.Errorf("delete a stack member = %d, want 409", code)
	}
	if code, _ := f.doRaw(t, "DELETE", "/stacks/hermes"); code != http.StatusOK {
		t.Errorf("delete stack = %d", code)
	}
	if code, _ := f.doRaw(t, "DELETE", "/voices/shadow"); code != http.StatusOK {
		t.Errorf("delete a free clip = %d", code)
	}
	raw, _ = os.ReadFile(f.paths.routerFile(router.StacksName))
	if strings.TrimSpace(string(raw)) != "[]" {
		t.Errorf("router stacks after delete = %s", raw)
	}
	_, raw = f.doRaw(t, "GET", "/voices")
	if string(bytes.TrimSpace(raw)) != "[]" {
		t.Errorf("voices = %s", raw)
	}
}
