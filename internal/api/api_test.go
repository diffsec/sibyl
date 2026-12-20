package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
	"github.com/diffsec/sibyl/internal/hostctl"
	"github.com/diffsec/sibyl/internal/models"
	"github.com/diffsec/sibyl/internal/router"
)

const token = "test-token"

type fixture struct {
	server *Server
	srv    *httptest.Server
	paths  Paths
	run    string
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, p, body string) {
	t.Helper()
	mkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newFixture builds a fake host with two AMD GPUs and two models.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	p := Paths{
		Config:    filepath.Join(root, "config"),
		Models:    filepath.Join(root, "models"),
		DropIn:    filepath.Join(root, "dropin"),
		SysfsRoot: filepath.Join(root, "sys"),
	}
	run := filepath.Join(root, "run")
	for _, d := range []string{filepath.Join(p.Config, "llama-swap"), p.Models, p.DropIn, filepath.Join(run, "requests")} {
		mkdir(t, d)
	}
	for i, addr := range []string{"0000:03:00.0", "0000:83:00.0"} {
		dev := filepath.Join(p.SysfsRoot, "devices", addr)
		write(t, filepath.Join(dev, "vendor"), "0x1002")
		card := filepath.Join(p.SysfsRoot, "class", "drm", "card"+string(rune('0'+i)))
		mkdir(t, card)
		if err := os.Symlink(dev, filepath.Join(card, "device")); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(p.Models, "chat-14b.gguf"), "x")
	write(t, filepath.Join(p.Models, "big-00001-of-00002.gguf"), "x")
	write(t, filepath.Join(p.Models, "big-00002-of-00002.gguf"), "x")

	s := &Server{
		Paths:    p,
		Host:     hostctl.New(run),
		Token:    token,
		Registry: "ghcr.io/diffsec",
		ImageTag: "test",
		Version:  "test",
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &fixture{server: s, srv: srv, paths: p, run: run}
}

func (f *fixture) do(t *testing.T, method, path, body string, auth bool) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (f *fixture) requests(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.run, "requests"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		// strip the timestamp prefix
		names = append(names, e.Name()[strings.Index(e.Name(), ".")+1:])
	}
	sort.Strings(names)
	return names
}

func TestAuth(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.do(t, "GET", "/health", "", false); code != http.StatusOK {
		t.Errorf("/health without token = %d, want 200", code)
	}
	if code, _ := f.do(t, "GET", "/gpus", "", false); code != http.StatusUnauthorized {
		t.Errorf("/gpus without token = %d, want 401", code)
	}
	req, _ := http.NewRequest("GET", f.srv.URL+"/gpus", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("/gpus with wrong token = %d, want 401", resp.StatusCode)
	}
}

func TestPutHardwareAppliesConfig(t *testing.T) {
	f := newFixture(t)

	code, body := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`, true)
	if code != http.StatusOK {
		t.Fatalf("PUT /hardware = %d %v", code, body)
	}
	if body["models"].(float64) != 2 || body["backend_changed"] != true {
		t.Errorf("apply result = %v", body)
	}

	cfg, err := os.ReadFile(filepath.Join(f.paths.Config, "llama-swap", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), "--device ROCm0,ROCm1") {
		t.Errorf("llama-swap config does not span both GPUs:\n%s", cfg)
	}
	dropIn, err := os.ReadFile(filepath.Join(f.paths.DropIn, "backend.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dropIn), "HIP_VISIBLE_DEVICES=0,1") {
		t.Errorf("drop-in = %s", dropIn)
	}
	if got := f.requests(t); len(got) != 2 || got[0] != "reload.all" || got[1] != "restart.llama-swap" {
		t.Errorf("requests = %v", got)
	}

	// Applying again with no change must not touch the config or restart llama-swap.
	cfgPath := filepath.Join(f.paths.Config, "llama-swap", "config.yaml")
	before, _ := os.Stat(cfgPath)
	if code, body := f.do(t, "POST", "/apply", "", true); code != http.StatusOK || body["backend_changed"] != false || body["config_changed"] != false {
		t.Errorf("second apply = %d %v", code, body)
	}
	if after, _ := os.Stat(cfgPath); !after.ModTime().Equal(before.ModTime()) {
		t.Error("an unchanged apply rewrote config.yaml")
	}
	if got := f.requests(t); len(got) != 2 {
		t.Errorf("second apply queued more requests: %v", got)
	}
}

func TestPutHardwareRejectsUnknownGPU(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[2],"layout":"span"}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("code = %d, want 422", code)
	}
	if code, _ := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0],"layout":"span","extra":1}`, true); code != http.StatusBadRequest {
		t.Errorf("unknown field: code = %d, want 400", code)
	}
}

func TestModelSettingsAndDelete(t *testing.T) {
	f := newFixture(t)
	f.do(t, "PUT", "/hardware", `{"backend":"vulkan","gpus":[0,1],"layout":"span"}`, true)

	if code, b := f.do(t, "PUT", "/models/chat-14b", `{"layout":"gpu:1","ctx_size":16384}`, true); code != http.StatusOK {
		t.Fatalf("PUT model = %d %v", code, b)
	}
	cfg, _ := os.ReadFile(filepath.Join(f.paths.Config, "llama-swap", "config.yaml"))
	if !strings.Contains(string(cfg), "--ctx-size 16384 --split-mode none --device Vulkan1") {
		t.Errorf("config:\n%s", cfg)
	}
	if code, _ := f.do(t, "PUT", "/models/chat-14b", `{"args":["--port=1"]}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("reserved arg: code = %d, want 422", code)
	}
	if code, _ := f.do(t, "PUT", "/models/missing", `{}`, true); code != http.StatusNotFound {
		t.Errorf("missing model: code = %d, want 404", code)
	}

	if code, b := f.do(t, "DELETE", "/models/big", "", true); code != http.StatusOK {
		t.Fatalf("DELETE = %d %v", code, b)
	}
	left, _ := filepath.Glob(filepath.Join(f.paths.Models, "big-*"))
	if len(left) != 0 {
		t.Errorf("shards left after delete: %v", left)
	}
	if _, err := os.Stat(filepath.Join(f.paths.Models, "chat-14b.gguf")); err != nil {
		t.Errorf("delete removed the wrong model: %v", err)
	}
}

func TestRestartService(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.do(t, "POST", "/services/open-webui/restart", "", true); code != http.StatusAccepted {
		t.Errorf("code = %d, want 202", code)
	}
	if code, _ := f.do(t, "POST", "/services/sshd/restart", "", true); code != http.StatusBadRequest {
		t.Errorf("sshd: code = %d, want 400", code)
	}
	if got := f.requests(t); len(got) != 1 || got[0] != "restart.open-webui" {
		t.Errorf("requests = %v", got)
	}
}

// With no hardware.yaml, the first apply must match the image default
// drop-in and leave llama-swap alone.
func TestFirstApplyDoesNotRestart(t *testing.T) {
	f := newFixture(t)
	code, body := f.do(t, "POST", "/apply", "", true)
	if code != http.StatusOK || body["backend_changed"] != false {
		t.Fatalf("first apply = %d %v", code, body)
	}
	if got := f.requests(t); len(got) != 0 {
		t.Errorf("first apply queued %v", got)
	}
	if _, err := os.Stat(filepath.Join(f.paths.DropIn, "backend.conf")); !os.IsNotExist(err) {
		t.Errorf("first apply wrote a drop-in: %v", err)
	}
}

func TestPutModelTuning(t *testing.T) {
	f := newFixture(t)
	body := `{"ctx_size":262144,"sampling":{"temperature":0.6,"top_k":20},"speculative":{"types":["draft-simple"],"draft_model":"chat-14b","draft_max":3},"kv_cache":{"type_k":"q8_0","type_v":"q8_0"}}`
	if code, b := f.do(t, "PUT", "/models/big", body, true); code != http.StatusOK {
		t.Fatalf("PUT tuning = %d %v", code, b)
	}
	cfg, _ := os.ReadFile(filepath.Join(f.paths.Config, "llama-swap", "config.yaml"))
	if !strings.Contains(string(cfg), "--spec-draft-model /models/chat-14b.gguf") || !strings.Contains(string(cfg), "--temp 0.6") {
		t.Errorf("config:\n%s", cfg)
	}
	missing := `{"speculative":{"types":["draft-simple"],"draft_model":"nope"}}`
	if code, _ := f.do(t, "PUT", "/models/big", missing, true); code != http.StatusUnprocessableEntity {
		t.Errorf("missing draft model: code = %d, want 422", code)
	}
	self := `{"speculative":{"types":["draft-simple"],"draft_model":"big"}}`
	if code, _ := f.do(t, "PUT", "/models/big", self, true); code != http.StatusUnprocessableEntity {
		t.Errorf("self draft: code = %d, want 422", code)
	}
}

func TestBenchmark(t *testing.T) {
	f := newFixture(t)
	f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[1,0],"layout":"span"}`, true)
	if code, b := f.do(t, "POST", "/models/big/benchmark", "", true); code != http.StatusAccepted {
		t.Fatalf("start = %d %v", code, b)
	}
	dir := filepath.Join(f.run, "bench")
	for ext, want := range map[string]string{".path": "big-00001-of-00002.gguf", ".gpus": "0,1"} {
		got, _ := os.ReadFile(filepath.Join(dir, "big"+ext))
		if string(got) != want {
			t.Errorf("%s = %q, want %q", ext, got, want)
		}
	}
	if got := f.requests(t); !slices.Contains(got, "bench.big") {
		t.Errorf("requests = %v, want bench.big among them", got)
	}
	if code, b := f.do(t, "GET", "/models/big/benchmark", "", true); code != 200 || b["status"] != "queued" {
		t.Errorf("queued = %d %v", code, b)
	}

	// The agent finishes: HIP produced results, Vulkan failed.
	write(t, filepath.Join(dir, "big.status"), "done 2026-10-26T00:00:00Z")
	write(t, filepath.Join(dir, "big.hip.json"), `[{"n_prompt":512,"n_gen":0,"avg_ts":901.5},{"n_prompt":0,"n_gen":128,"avg_ts":38.2}]`)
	write(t, filepath.Join(dir, "big.vulkan.json"), ``)
	write(t, filepath.Join(dir, "big.vulkan.log"), "loading\nerror: failed to load model\n")
	code, b := f.do(t, "GET", "/models/big/benchmark", "", true)
	if code != 200 || b["recommended"] != "hip" {
		t.Fatalf("done = %d %v", code, b)
	}
	res := b["results"].(map[string]any)
	if res["hip"].(map[string]any)["generation_tokens_per_second"] != 38.2 {
		t.Errorf("hip = %v", res["hip"])
	}
	if res["vulkan"].(map[string]any)["error"] != "error: failed to load model" {
		t.Errorf("vulkan = %v", res["vulkan"])
	}
	if code, _ := f.do(t, "POST", "/models/missing/benchmark", "", true); code != http.StatusNotFound {
		t.Errorf("missing model = %d", code)
	}
}

func TestOpenWebUIIntegration(t *testing.T) {
	f := newFixture(t)
	var gotModel, gotEmbedKey string
	var gotConn map[string]any
	owuiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/retrieval/embedding/update":
			var b struct {
				Model string `json:"RAG_EMBEDDING_MODEL"`
				Cfg   struct {
					Key string `json:"key"`
				} `json:"openai_config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			gotModel, gotEmbedKey = b.Model, b.Cfg.Key
		case "/openai/config":
			_, _ = w.Write([]byte(`{"ENABLE_OPENAI_API":true,"OPENAI_API_BASE_URLS":["http://llama-swap:8080/v1"],"OPENAI_API_KEYS":["none"],"OPENAI_API_CONFIGS":{}}`))
			return
		case "/openai/config/update":
			_ = json.NewDecoder(r.Body).Decode(&gotConn)
		}
		_, _ = w.Write([]byte(`{"RAG_EMBEDDING_ENGINE":"","RAG_EMBEDDING_MODEL":"x","openai_config":{"url":""}}`))
	}))
	defer owuiSrv.Close()
	f.server.OpenWebUI = &OpenWebUI{Base: owuiSrv.URL, URL: "http://router:8080/v1", Key: "owui-router-key",
		OldURLs: []string{"http://llama-swap:8080/v1"}}

	if code, _ := f.do(t, "PUT", "/integrations/open-webui", `{"api_key":"bad-key"}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("bad key = %d, want 422", code)
	}
	if _, err := os.Stat(filepath.Join(f.paths.Config, "open-webui.key")); !os.IsNotExist(err) {
		t.Error("a rejected key was stored")
	}
	f.do(t, "PUT", "/models/chat-14b", `{"embedding":true}`, true)
	code, b := f.do(t, "PUT", "/integrations/open-webui", `{"api_key":"good-key"}`, true)
	if code != 200 || b["configured"] != true || b["embedding_model"] != "chat-14b" {
		t.Fatalf("good key = %d %v", code, b)
	}
	if gotModel != "chat-14b" || gotEmbedKey != "owui-router-key" {
		t.Errorf("open webui embedding was set to %q with key %q", gotModel, gotEmbedKey)
	}
	if urls, _ := gotConn["OPENAI_API_BASE_URLS"].([]any); len(urls) != 1 || urls[0] != "http://router:8080/v1" {
		t.Errorf("open webui connection %v", gotConn)
	}
	if st, err := os.Stat(filepath.Join(f.paths.Config, "open-webui.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v %v", st, err)
	}
}

// setArch makes amdkfd report a ROCm target for one fixture GPU.
func (f *fixture) setArch(t *testing.T, card int, version string) {
	t.Helper()
	sys := f.paths.SysfsRoot
	addr := []string{"0000:03:00.0", "0000:83:00.0"}[card]
	minor := strconv.Itoa(128 + card)
	render := filepath.Join(sys, "class", "drm", "renderD"+minor)
	mkdir(t, render)
	if err := os.Symlink(filepath.Join(sys, "devices", addr), filepath.Join(render, "device")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(sys, "class", "kfd", "kfd", "topology", "nodes", strconv.Itoa(card+1), "properties"),
		"gfx_target_version "+version+"\ndrm_render_minor "+minor+"\n")
}

func TestHIPRefusedOnUnsupportedGPU(t *testing.T) {
	f := newFixture(t)
	f.setArch(t, 0, "110000") // gfx1100
	f.setArch(t, 1, "100302") // gfx1032, an RX 6600: Vulkan only
	if code, b := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0,1],"layout":"span"}`, true); code != http.StatusUnprocessableEntity {
		t.Fatalf("hip on gfx1032 = %d %v, want 422", code, b)
	}
	if code, b := f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[0],"layout":"span"}`, true); code != 200 {
		t.Fatalf("hip on gfx1100 = %d %v", code, b)
	}
	if code, b := f.do(t, "GET", "/status", "", true); code != 200 {
		t.Fatalf("status = %d %v", code, b)
	}

	// A benchmark across both GPUs runs Vulkan only, and says why HIP did not run.
	f.do(t, "PUT", "/hardware", `{"backend":"vulkan","gpus":[0,1],"layout":"span"}`, true)
	if code, b := f.do(t, "POST", "/models/big/benchmark", "", true); code != http.StatusAccepted {
		t.Fatalf("start = %d %v", code, b)
	}
	dir := filepath.Join(f.run, "bench")
	if got, _ := os.ReadFile(filepath.Join(dir, "big.backends")); string(got) != "vulkan" {
		t.Errorf("backends = %q, want vulkan", got)
	}
	write(t, filepath.Join(dir, "big.status"), "done 2026-10-28T00:00:00Z")
	write(t, filepath.Join(dir, "big.vulkan.json"), `[{"n_prompt":0,"n_gen":128,"avg_ts":30}]`)
	_, b := f.do(t, "GET", "/models/big/benchmark", "", true)
	res := b["results"].(map[string]any)
	if b["recommended"] != "vulkan" || !strings.Contains(res["hip"].(map[string]any)["error"].(string), "not run") {
		t.Errorf("benchmark = %v", b)
	}
}

func TestDefaultBackendOnUnsupportedGPU(t *testing.T) {
	f := newFixture(t)
	f.setArch(t, 0, "100302")
	code, b := f.do(t, "GET", "/hardware", "", true)
	if code != 200 || b["backend"] != "vulkan" {
		t.Errorf("default hardware = %d %v, want vulkan", code, b)
	}
}

// GET /models carries the GGUF metadata, for the context size estimate.
func TestModelsCarryMeta(t *testing.T) {
	f := newFixture(t)
	data, err := gguf.Encode(map[string]any{
		"general.architecture": "llama", "llama.block_count": 2, "llama.context_length": 8192,
		"llama.attention.head_count": 8, "llama.attention.head_count_kv": 8, "llama.attention.key_length": 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.paths.Models, "small.gguf"), string(data))
	_, raw := f.doRaw(t, "GET", "/models")
	var list []struct {
		ID   string       `json:"id"`
		Meta *models.Meta `json:"meta"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		switch m.ID {
		case "small":
			if m.Meta == nil || m.Meta.ContextLength != 8192 || m.Meta.AttentionLayers != 2 {
				t.Errorf("small meta = %+v", m.Meta)
			}
		case "chat-14b":
			if m.Meta != nil {
				t.Errorf("a file that is not GGUF has meta %+v", m.Meta)
			}
		}
	}
}

// doRaw sends an authorized request and returns the status and the body.
func (f *fixture) doRaw(t *testing.T, method, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// A .strata pack is one model. It gets the Strata launcher command, the
// llama.cpp tools refuse it, and a delete removes its folder.
func TestStrataModel(t *testing.T) {
	f := newFixture(t)
	folder := filepath.Join(f.paths.Models, "Qwen4-35B-A3B-Balanced")
	write(t, filepath.Join(folder, "Qwen4-35B-A3B-Balanced.strata"), "x")
	write(t, filepath.Join(folder, "Qwen4-35B-A3B-PLE-Q4.gguf"), "xx")
	write(t, filepath.Join(folder, "tokenizer", "tokenizer.json"), "{}")
	const id = "qwen4-35b-a3b-balanced"

	f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[1,0],"layout":"span"}`, true)
	if code, b := f.do(t, "PUT", "/models/"+id, `{"layout":"gpu:1","ctx_size":65536,"parallel":8,"strata_kv":"k8v4"}`, true); code != http.StatusOK {
		t.Fatalf("PUT settings = %d %v", code, b)
	}
	cfg, _ := os.ReadFile(filepath.Join(f.paths.Config, "llama-swap", "config.yaml"))
	want := "/opt/strata/launch.py --pack /models/Qwen4-35B-A3B-Balanced/Qwen4-35B-A3B-Balanced.strata --family qwen4 --alias " + id + " --gpus 1 --context 65536 --port ${PORT} --parallel 8 --kv k8v4"
	if !strings.Contains(string(cfg), want) {
		t.Errorf("config lacks %q:\n%s", want, cfg)
	}
	if strings.Contains(string(cfg), "ple-q4") {
		t.Errorf("the PLE table is listed as a model:\n%s", cfg)
	}
	var local []router.LocalModel
	data, err := os.ReadFile(f.paths.routerFile(router.ModelsName))
	if err != nil || json.Unmarshal(data, &local) != nil {
		t.Fatalf("router models = %s, %v", data, err)
	}
	if i := slices.IndexFunc(local, func(m router.LocalModel) bool { return m.ID == id }); i < 0 || local[i].Context != 65536 {
		t.Errorf("Strata context should not be divided by slots: %+v", local)
	}
	code, raw := f.doRaw(t, "GET", "/models")
	if code != http.StatusOK || !strings.Contains(string(raw), `"engine":"strata"`) || !strings.Contains(string(raw), `"family":"qwen4"`) || !strings.Contains(string(raw), `"strata_kv":"k8v4"`) {
		t.Errorf("GET /models = %d %s", code, raw)
	}
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/models/" + id, `{"embedding":true}`},
		{"PUT", "/models/" + id, `{"parallel":9}`},
		{"PUT", "/models/" + id, `{"sampling":{"top_k":65}}`},
		{"PUT", "/models/" + id, `{"backend":"vulkan"}`},
		{"PUT", "/models/" + id, `{"strata_kv":"fp8"}`},
		{"PUT", "/models/" + id, `{"strata_kv":"unknown"}`},
		{"PUT", "/models/chat-14b", `{"strata_kv":"int8"}`},
		{"PUT", "/models/" + id, `{"strata_prefill":2048}`},
		{"PUT", "/models/chat-14b", `{"strata_prefill":4096}`},
		{"PUT", "/models/" + id, `{"strata_dynamic_prefill":true}`},
		{"PUT", "/models/chat-14b", `{"strata_dynamic_prefill":true}`},
		{"POST", "/models/" + id + "/benchmark", ""},
		{"POST", "/models/" + id + "/optimize", `{"profile":"single"}`},
	} {
		if code, b := f.do(t, c.method, c.path, c.body, true); code != http.StatusUnprocessableEntity {
			t.Errorf("%s %s = %d %v, want 422", c.method, c.path, code, b)
		}
	}
	if code, b := f.do(t, "DELETE", "/models/"+id, "", true); code != http.StatusOK {
		t.Fatalf("DELETE = %d %v", code, b)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
}

// An Edge0 model folder is one model. It gets the launcher command, the
// llama.cpp tools refuse it, and a delete removes the whole folder.
func TestEdge0Model(t *testing.T) {
	f := newFixture(t)
	folder := filepath.Join(f.paths.Models, "Edge0-145B-q3k")
	write(t, filepath.Join(folder, "model.json"), `{"family":"Edge0","context":262144}`)
	write(t, filepath.Join(folder, "experts.bin"), "x")
	write(t, filepath.Join(folder, "model-skeleton.gguf"), "x")
	write(t, filepath.Join(folder, "mtp", "experts.bin"), "x")
	const id = "edge0-145b-q3k"

	f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[1,0],"layout":"span"}`, true)
	if code, b := f.do(t, "PUT", "/models/"+id, `{"layout":"gpu:1","ctx_size":65536}`, true); code != http.StatusOK {
		t.Fatalf("PUT settings = %d %v", code, b)
	}
	cfg, _ := os.ReadFile(filepath.Join(f.paths.Config, "llama-swap", "config.yaml"))
	want := "/opt/edge0/launch.py --model-dir /models/Edge0-145B-q3k --alias " + id + " --gpus 1 --context 65536 --port ${PORT}"
	if !strings.Contains(string(cfg), want) {
		t.Errorf("config lacks %q:\n%s", want, cfg)
	}
	// The folder's GGUF file is a part of the model, not a model.
	if strings.Contains(string(cfg), "model-skeleton") {
		t.Errorf("the folder's GGUF file is listed as a model:\n%s", cfg)
	}

	code, raw := f.doRaw(t, "GET", "/models")
	if code != http.StatusOK || !strings.Contains(string(raw), `"engine":"edge0"`) || !strings.Contains(string(raw), `"context":262144`) {
		t.Errorf("GET /models = %d %s", code, raw)
	}
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/models/" + id, `{"embedding":true}`},
		{"PUT", "/models/" + id, `{"parallel":1}`},
		{"PUT", "/models/" + id, `{"backend":"vulkan"}`},
		{"PUT", "/models/" + id, `{"strata_kv":"fp16"}`},
		{"PUT", "/models/" + id, `{"strata_prefill":2048}`},
		{"PUT", "/models/" + id, `{"strata_dynamic_prefill":true}`},
		{"POST", "/models/" + id + "/benchmark", ""},
		{"POST", "/models/" + id + "/optimize", `{"profile":"single"}`},
	} {
		if code, b := f.do(t, c.method, c.path, c.body, true); code != http.StatusUnprocessableEntity {
			t.Errorf("%s %s = %d %v, want 422", c.method, c.path, code, b)
		}
	}

	if code, b := f.do(t, "DELETE", "/models/"+id, "", true); code != http.StatusOK {
		t.Fatalf("DELETE = %d %v", code, b)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.paths.Models, "chat-14b.gguf")); err != nil {
		t.Errorf("another model went with it: %v", err)
	}
}

// A model on the HIP image can run on the Vulkan build. The API refuses a
// backend that the running image does not hold.
func TestModelBackend(t *testing.T) {
	f := newFixture(t)
	f.do(t, "PUT", "/hardware", `{"backend":"hip","gpus":[1,0],"layout":"span"}`, true)
	if code, b := f.do(t, "PUT", "/models/big", `{"backend":"vulkan"}`, true); code != http.StatusOK {
		t.Fatalf("PUT backend vulkan = %d %v", code, b)
	}
	cfg, _ := os.ReadFile(filepath.Join(f.paths.Config, "llama-swap", "config.yaml"))
	for _, want := range []string{"/opt/llama-vulkan/bin/llama-server", "LD_LIBRARY_PATH=/opt/llama-vulkan/lib", "--device Vulkan0,Vulkan1"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("config lacks %q:\n%s", want, cfg)
		}
	}
	for _, body := range []string{`{"backend":"metal"}`, `{"backend":"cuda"}`} {
		if code, b := f.do(t, "PUT", "/models/big", body, true); code != http.StatusUnprocessableEntity {
			t.Errorf("PUT %s = %d %v, want 422", body, code, b)
		}
	}
	f.do(t, "PUT", "/models/big", `{}`, true)
	f.do(t, "PUT", "/hardware", `{"backend":"vulkan","gpus":[1,0],"layout":"span"}`, true)
	if code, b := f.do(t, "PUT", "/models/big", `{"backend":"hip"}`, true); code != http.StatusUnprocessableEntity {
		t.Errorf("PUT hip on the vulkan image = %d %v, want 422", code, b)
	}
}

func TestInklingStrataKV(t *testing.T) {
	f := newFixture(t)
	const id = "inkling-2-mini-sq-20"
	write(t, filepath.Join(f.paths.Models, id, "Inkling-2-Mini-SQ-20.strata"), "pack")
	for _, kv := range []string{"", "fp16", "fp8"} {
		body := `{"strata_kv":"` + kv + `"}`
		if code, out := f.putBytes(t, "/models/"+id, []byte(body)); code != http.StatusOK {
			t.Fatalf("Inkling cache %s = %d %s", kv, code, out)
		}
		cfg, err := os.ReadFile(f.paths.llamaSwapFile())
		if err != nil {
			t.Fatal(err)
		}
		if kv == "" {
			if strings.Contains(string(cfg), " --kv ") {
				t.Errorf("automatic Inkling cache was overridden: %s", cfg)
			}
		} else {
			checkSlotCommands(t, f, map[string]string{id: "--kv " + kv})
		}
	}
	for _, kv := range []string{"int8", "k8v4", "q4_0", "unknown"} {
		if code, out := f.putBytes(t, "/models/"+id, []byte(`{"strata_kv":"`+kv+`"}`)); code != http.StatusUnprocessableEntity ||
			!strings.Contains(out, "strata_kv") {
			t.Errorf("unsupported Inkling cache %s = %d %s", kv, code, out)
		}
	}
	st, err := models.LoadSettings(f.paths.settingsFile())
	if err != nil || st[id].StrataKV != "fp8" {
		t.Errorf("invalid cache change replaced saved settings: %+v, %v", st[id], err)
	}
}
