package hf

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/gguf"
	"github.com/diffsec/sibyl/internal/models"
)

func TestVariants(t *testing.T) {
	files := []File{
		{Path: "Model-Q4_K_M.gguf", Size: 10},
		{Path: "big/Model-Q8_0-00001-of-00002.gguf", Size: 5},
		{Path: "big/Model-Q8_0-00002-of-00002.gguf", Size: 6},
		{Path: "Model-IQ2-00001-of-00003.gguf", Size: 1}, // incomplete split set
		{Path: "mmproj-F16.gguf", Size: 3},
		{Path: "imatrix.gguf", Size: 2},
	}
	got := Variants(files)
	if len(got) != 2 {
		t.Fatalf("variants = %+v", got)
	}
	if got[0].Name != "Model-Q4_K_M" || got[0].Shards != 1 || got[0].Size != 13 || got[0].VisionSize != 3 {
		t.Errorf("single = %+v", got[0])
	}
	if got[1].Name != "big/Model-Q8_0" || got[1].Shards != 2 || got[1].Size != 14 || got[1].VisionSize != 3 {
		t.Errorf("split = %+v", got[1])
	}
}

// unsloth/Inkling-2-Mini-GGUF keeps its files for mainline llama.cpp in a
// folder, with the extension .gguf_file. The picker offers each of them
// under the plain name, in place of the file that mainline cannot load.
func TestVariantsPreferMainlineFiles(t *testing.T) {
	got := Variants([]File{
		{Path: "Model-UD-Q4_K_XL.gguf", Size: 10},
		{Path: "Model-UD-Q8_K_XL.gguf", Size: 20},
		{Path: "Mainline_Support/Model-UD-Q4_K_XL.gguf_file", Size: 11, Dest: "Model-UD-Q4_K_XL.gguf"},
		{Path: "dspark-Model-Q8_0.gguf", Size: 1},
	})
	if len(got) != 3 {
		t.Fatalf("variants = %+v", got)
	}
	v, err := FindVariant(got, "Model-UD-Q4_K_XL")
	if err != nil || v.Size != 11 || v.Shards != 1 || v.Files[0].Path != "Mainline_Support/Model-UD-Q4_K_XL.gguf_file" {
		t.Errorf("mainline variant = %+v, %v", v, err)
	}
	// A quant with no mainline file keeps its own file.
	if v, err := FindVariant(got, "Model-UD-Q8_K_XL"); err != nil || v.Size != 20 {
		t.Errorf("plain variant = %+v, %v", v, err)
	}
}

// The search asks for both kinds of repository and lists each one once,
// most downloaded first.
func TestSearchGGUFAndStrata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("filter") {
		case "gguf":
			_, _ = w.Write([]byte(`[{"id":"o/a-GGUF","downloads":50},{"id":"o/both","downloads":20}]`))
		case "strata":
			_, _ = w.Write([]byte(`[{"id":"strata-engine/Inkling-2-Mini-Strata","downloads":90},{"id":"o/both","downloads":20}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	got, err := New(srv.URL, "").Search(context.Background(), "x", 2)
	if err != nil || len(got) != 2 || got[0].ID != "strata-engine/Inkling-2-Mini-Strata" || got[1].ID != "o/a-GGUF" {
		t.Errorf("search = %+v, err = %v", got, err)
	}
}

func TestSafePathAndValidators(t *testing.T) {
	for p, want := range map[string]bool{
		"a.gguf": true, "dir/a.gguf": true, "../a.gguf": false, "/a.gguf": false,
		"a/../b.gguf": false, ".hidden/a.gguf": false, "a\\b.gguf": false, "": false,
	} {
		if got := SafePath(p); got != want {
			t.Errorf("SafePath(%q) = %v, want %v", p, got, want)
		}
	}
	for r, want := range map[string]bool{"owner/name": true, "o/n.v-1_2": true, "owner": false, "o/../x": false, "o/n/x": false} {
		if got := ValidRepo(r); got != want {
			t.Errorf("ValidRepo(%q) = %v, want %v", r, got, want)
		}
	}
	if ValidRevision("main") || !ValidRevision("4c577be098c274a1f579e072178db01dd3a8e449") {
		t.Error("ValidRevision")
	}
}

func TestFileURLEscapes(t *testing.T) {
	c := New("https://hf.example", "")
	got := c.FileURL("o/r", "abc", "dir/a b.gguf")
	if got != "https://hf.example/o/r/resolve/abc/dir/a%20b.gguf" {
		t.Errorf("FileURL = %s", got)
	}
}

const testRev = "4c577be098c274a1f579e072178db01dd3a8e449"

func treeServer(t *testing.T, tree string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/models/o/Edge0-145B-q3k/tree/"+testRev) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(tree))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "")
}

// An Edge0 repository is offered as one folder. Its GGUF files are parts
// of the folder, so they are not offered alone.
func TestRepoVariantsEdge0(t *testing.T) {
	sha, blob := strings.Repeat("a", 64), strings.Repeat("b", 40)
	c := treeServer(t, `[
		{"type":"directory","path":"mtp","size":0,"oid":"`+blob+`"},
		{"type":"file","path":".gitattributes","size":10,"oid":"`+blob+`"},
		{"type":"file","path":"assets/hero.png","size":99,"oid":"`+blob+`","lfs":{"oid":"`+sha+`"}},
		{"type":"file","path":"model.json","size":20,"oid":"`+blob+`"},
		{"type":"file","path":"experts.bin","size":4000,"oid":"`+blob+`","lfs":{"oid":"`+sha+`"}},
		{"type":"file","path":"model-skeleton.gguf","size":600,"oid":"`+blob+`","lfs":{"oid":"`+sha+`"}},
		{"type":"file","path":"mtp/experts.bin","size":70,"oid":"`+blob+`","lfs":{"oid":"`+sha+`"}},
		{"type":"file","path":"start.sh","size":5,"oid":"not-a-digest"}
	]`)
	vs, err := c.RepoVariants(context.Background(), "o/Edge0-145B-q3k", testRev)
	if err != nil || len(vs) != 1 {
		t.Fatalf("variants = %+v, err = %v", vs, err)
	}
	v := vs[0]
	if v.Name != "Edge0-145B-q3k" || v.Engine != models.EngineEdge0 || v.Size != 4690 || v.Shards != 4 ||
		v.RAM != 4000+models.Edge0RAMOverhead {
		t.Errorf("variant = %+v", v)
	}
	for _, f := range v.Files {
		lfs := f.Path != "model.json"
		if f.Dest != f.Path || (f.SHA256 != "") != lfs || (f.GitOID != "") == lfs {
			t.Errorf("file = %+v", f)
		}
	}
}

// A Strata repository offers one variant for each pack, with its matched
// image companion, required parts, and tokenizer files. Other packs and
// companions are not offered alone.
func TestRepoVariantsStrata(t *testing.T) {
	sha, blob := strings.Repeat("a", 64), strings.Repeat("b", 40)
	lfs := func(p string, size int) string {
		return `{"type":"file","path":"` + p + `","size":` + strconv.Itoa(size) + `,"oid":"` + blob + `","lfs":{"oid":"` + sha + `"}}`
	}
	small := func(p string, size int) string {
		return `{"type":"file","path":"` + p + `","size":` + strconv.Itoa(size) + `,"oid":"` + blob + `"}`
	}
	c := treeServer(t, "["+strings.Join([]string{
		lfs("Qwen4-35B-A3B-Balanced.strata", 300),
		lfs("Qwen4-35B-A3B-Compact.strata", 100),
		lfs("Qwen4-35B-A3B-MTP.strata", 4),
		lfs("Qwen4-35B-A3B-Vision.strata", 9),
		lfs("Qwen4-35B-A3B-PLE-Q4.gguf", 110),
		lfs("Qwen4-35B-A3B-PLE-Q8_0.gguf", 210),
		small("README.md", 5),
		small("SHA256SUMS.txt", 5),
		lfs("tokenizer/tokenizer.json", 13),
		small("tokenizer/chat_template.jinja", 2),
		lfs("tokenizer/tiktoken.model", 48),
		lfs("assets/hero.svg", 1),
	}, ",")+"]")
	vs, err := c.RepoVariants(context.Background(), "o/Edge0-145B-q3k", testRev)
	if err != nil || len(vs) != 2 {
		t.Fatalf("variants = %+v, err = %v", vs, err)
	}
	v := vs[0]
	if v.Name != "Qwen4-35B-A3B-Balanced" || v.Engine != models.EngineStrata || v.RAM != 110 || v.Size != 300+4+110+13+2+9 || v.VisionSize != 9 || v.Shards != 6 {
		t.Errorf("variant = %+v", v)
	}
	var paths []string
	for _, f := range v.Files {
		if f.Dest != f.Path {
			t.Errorf("file %+v must keep its path", f)
		}
		paths = append(paths, f.Path)
	}
	if got := strings.Join(paths, " "); got != "Qwen4-35B-A3B-Balanced.strata Qwen4-35B-A3B-MTP.strata Qwen4-35B-A3B-PLE-Q4.gguf Qwen4-35B-A3B-Vision.strata tokenizer/chat_template.jinja tokenizer/tokenizer.json" {
		t.Errorf("files = %s", got)
	}
	if vs[1].Name != "Qwen4-35B-A3B-Compact" {
		t.Errorf("second variant = %+v", vs[1])
	}

	// A Qwen4 pack without its PLE table is not offered.
	c = treeServer(t, "["+lfs("Qwen4-35B-A3B-Balanced.strata", 300)+","+lfs("Qwen4-35B-A3B-MTP.strata", 4)+"]")
	if vs, err := c.RepoVariants(context.Background(), "o/Edge0-145B-q3k", testRev); err != nil || len(vs) != 0 {
		t.Errorf("without the PLE table: variants = %+v, err = %v", vs, err)
	}

	// An Inkling pack needs no required parts, but includes matched vision.
	c = treeServer(t, "["+lfs("Inkling-2-Mini-SQ-20.strata", 200)+","+lfs(models.StrataVisionFiles(models.StrataInkling)[0], 6)+","+lfs("tokenizer.json", 26)+","+small("chat_template.jinja", 7)+"]")
	vs, err = c.RepoVariants(context.Background(), "o/Edge0-145B-q3k", testRev)
	if err != nil || len(vs) != 1 || vs[0].Name != "Inkling-2-Mini-SQ-20" || vs[0].Size != 239 || vs[0].RAM != 0 || vs[0].VisionSize != 6 {
		t.Errorf("inkling variants = %+v, err = %v", vs, err)
	}
}

// A repository with no strata pack at its root keeps its GGUF variants.
func TestRepoVariantsGGUF(t *testing.T) {
	sha := strings.Repeat("a", 64)
	c := treeServer(t, `[
		{"type":"file","path":"model.json","size":20,"oid":"`+strings.Repeat("b", 40)+`"},
		{"type":"file","path":"Model-Q4_K_M.gguf","size":600,"lfs":{"oid":"`+sha+`"}}
	]`)
	vs, err := c.RepoVariants(context.Background(), "o/Edge0-145B-q3k", testRev)
	if err != nil || len(vs) != 1 || vs[0].Name != "Model-Q4_K_M" || vs[0].Engine != "" {
		t.Fatalf("variants = %+v, err = %v", vs, err)
	}
}

// Weights reads the tensor index of each shard with a range request. The
// per-layer embedding table in the second shard counts as system RAM.
func TestWeightsReadsTensorIndex(t *testing.T) {
	kv := map[string]any{"general.architecture": "qwen4"}
	shards := map[string][]gguf.Tensor{
		"m-00001-of-00002.gguf": {{Name: "token_embd.weight", Size: 1024}, {Name: "blk.0.ffn_up.weight", Size: 512}, {Name: "output.weight", Size: 1024}},
		"m-00002-of-00002.gguf": {{Name: "per_layer_token_embd.weight", Size: 4096}},
	}
	data := map[string][]byte{}
	var files []File
	for name, ts := range shards {
		b, err := gguf.EncodeTensors(kv, ts)
		if err != nil {
			t.Fatal(err)
		}
		data["/o/m/resolve/"+testRev+"/Q8_0/"+name] = b
		files = append(files, File{Path: "Q8_0/" + name, Size: int64(len(b))})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := data[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			t.Errorf("request for %s has Range %q", r.URL.Path, r.Header.Get("Range"))
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "")
	files = append(files, File{Path: "Q8_0/mmproj-F16.gguf", Size: 900})
	gpu, host, err := c.Weights(context.Background(), "o/m", testRev, Variant{Name: "Q8_0/m", Files: files})
	if err != nil || gpu != 1536 || host != 5120 {
		t.Errorf("Weights = %d, %d, %v, want 1536, 5120", gpu, host, err)
	}
	files[1].Path = "Q8_0/missing.gguf"
	if _, _, err := c.Weights(context.Background(), "o/m", testRev, Variant{Files: files}); err == nil {
		t.Error("want an error for a missing file")
	}
}

func TestVariantsProjectorLocations(t *testing.T) {
	for _, c := range []struct {
		name       string
		model      string
		projectors []string
		want       string
	}{
		{"same folder before root", "Q4/Model-Q4_K_M.gguf", []string{"mmproj-F16.gguf", "Q4/mmproj-F16.gguf"}, "Q4/mmproj-F16.gguf"},
		{"repository root", "Q4/Model-Q4_K_M.gguf", []string{"mmproj-F16.gguf"}, "mmproj-F16.gguf"},
		{"mmproj subfolder", "Q4/Model-Q4_K_M.gguf", []string{"mmproj/mmproj-F16.gguf"}, "mmproj/mmproj-F16.gguf"},
		{"local mmproj subfolder", "Q4/Model-Q4_K_M.gguf", []string{"Q4/MMProj/mmproj-F16.gguf"}, "Q4/MMProj/mmproj-F16.gguf"},
		{"unrelated folder", "Q4/Model-Q4_K_M.gguf", []string{"Other/mmproj-F16.gguf"}, ""},
		{"unrelated model", "Model-Q4_K_M.gguf", []string{"mmproj-Other-f16.gguf"}, ""},
		{"model suffix projector", "Model-Q4_K_M.gguf", []string{"Model.mmproj-f16.gguf"}, "Model.mmproj-f16.gguf"},
		{"multiple precisions", "Model-Q4_K_M.gguf", []string{"mmproj-BF16.gguf", "mmproj-F32.gguf", "mmproj-F16.gguf"}, "mmproj-F16.gguf"},
		{"drafter", "Model-DFlash2-Q4_K_M.gguf", []string{"mmproj-F16.gguf"}, ""},
		{"dspark drafter", "dspark-Model-Q8_0.gguf", []string{"mmproj-F16.gguf"}, ""},
		{"embedding", "Model-Embedding-Q8_0.gguf", []string{"mmproj-F16.gguf"}, ""},
		{"obsolete projector", "Model-Q4_K_M.gguf", []string{"Old_Support/mmproj-F16.gguf_file"}, ""},
		{"ambiguous mmproj folders", "Q4/Model-Q4_K_M.gguf", []string{"Q4/mmproj/mmproj-F16.gguf", "mmproj/mmproj-F16.gguf"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := []File{{Path: c.model, Size: 10}}
			for _, p := range c.projectors {
				files = append(files, File{Path: p, Size: 3})
			}
			vs := Variants(files)
			if len(vs) != 1 {
				t.Fatalf("variants = %+v", vs)
			}
			v := vs[0]
			if c.want == "" {
				if v.VisionSize != 0 || v.Size != 10 || len(v.Files) != 1 {
					t.Errorf("unexpected companion: %+v", v)
				}
			} else if v.VisionSize != 3 || v.Size != 13 || v.Shards != 1 || len(v.Files) != 2 || v.Files[1].Path != c.want {
				t.Errorf("variant = %+v, want companion %s", v, c.want)
			}
		})
	}
}

func TestVariantsRejectAmbiguousGenericProjectors(t *testing.T) {
	for _, c := range []struct {
		name, other, projector string
		want                   bool
	}{
		{"same model quant", "Orion-Q8_0.gguf", "mmproj-F16.gguf", true},
		{"different model", "Other-Q8_0.gguf", "mmproj-F16.gguf", false},
		{"different subfolder", "Other/Other-Q8_0.gguf", "mmproj-F16.gguf", false},
		{"generic model placeholder", "Other-Q8_0.gguf", "mmproj-model-f16.gguf", false},
		{"model-specific", "Other-Q8_0.gguf", "mmproj-Orion-f16.gguf", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			vs := Variants([]File{
				{Path: "Q4/Orion-Q4_K_M.gguf", Size: 10},
				{Path: c.other, Size: 20},
				{Path: c.projector, Size: 3},
			})
			v, err := FindVariant(vs, "Q4/Orion-Q4_K_M")
			if err != nil {
				t.Fatal(err)
			}
			if (v.VisionSize > 0) != c.want {
				t.Errorf("variant = %+v, want vision %v", v, c.want)
			}
		})
	}
}

func TestVariantsSplitMainlineVision(t *testing.T) {
	vs := Variants([]File{
		{Path: "Model-Q4_K_M-00001-of-00002.gguf", Size: 10},
		{Path: "Model-Q4_K_M-00002-of-00002.gguf", Size: 10},
		{Path: "Mainline_Support/Model-Q4_K_M-00001-of-00002.gguf_file", Dest: "Model-Q4_K_M-00001-of-00002.gguf", Size: 11},
		{Path: "Mainline_Support/Model-Q4_K_M-00002-of-00002.gguf_file", Dest: "Model-Q4_K_M-00002-of-00002.gguf", Size: 12},
		{Path: "Mainline_Support/mmproj-F16.gguf", Size: 3},
		{Path: "Mainline_Support/mmproj-F16.gguf_file", Size: 4},
		{Path: "Old_Support/Model-Q4_K_M-00001-of-00002.gguf_file", Size: 99},
		{Path: "Old_Support/mmproj-F16.gguf_file", Size: 99},
	})
	if len(vs) != 1 {
		t.Fatalf("variants = %+v", vs)
	}
	v := vs[0]
	if v.Name != "Model-Q4_K_M" || v.Shards != 2 || v.Size != 27 || v.VisionSize != 4 || len(v.Files) != 3 {
		t.Fatalf("variant = %+v", v)
	}
	if f := v.Files[2]; f.Path != "Mainline_Support/mmproj-F16.gguf_file" || f.Dest != "mmproj-F16.gguf" {
		t.Errorf("companion = %+v", f)
	}
}

func TestRepoVariantsVisionChecksums(t *testing.T) {
	sha := strings.Repeat("a", 64)
	for _, c := range []struct {
		name, digest string
		want         int64
	}{
		{"verified", sha, 3},
		{"invalid checksum", "bad", 0},
		{"missing checksum", "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			hub := treeServer(t, `[
				{"type":"file","path":"Model-Q4_K_M.gguf","size":10,"lfs":{"oid":"`+sha+`"}},
				{"type":"file","path":"mmproj-F16.gguf","size":3,"lfs":{"oid":"`+c.digest+`"}}
			]`)
			vs, err := hub.RepoVariants(context.Background(), "o/Edge0-145B-q3k", testRev)
			if err != nil || len(vs) != 1 {
				t.Fatalf("variants = %+v, %v", vs, err)
			}
			if vs[0].VisionSize != c.want || vs[0].Size != 10+c.want {
				t.Errorf("variant = %+v", vs[0])
			}
		})
	}
}

func TestStrataVisionPreferenceAndMissingCompanions(t *testing.T) {
	names := models.StrataVisionFiles(models.StrataInkling)
	sha := strings.Repeat("a", 64)
	pack := treeEntry{Type: "file", Path: "Inkling-2-Mini-SQ-20.strata", Size: 100, LFS: &struct {
		OID string `json:"oid"`
	}{OID: sha}}
	for _, c := range []struct {
		name   string
		vision []string
		want   string
	}{
		{"preferred", []string{names[1], names[0]}, names[0]},
		{"compatible fallback", []string{names[1]}, names[1]},
		{"missing", nil, ""},
		{"unrelated companion", []string{"Qwen4-35B-A3B-Vision.strata"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := []treeEntry{pack}
			for _, name := range c.vision {
				f := pack
				f.Path, f.Size = name, 3
				tree = append(tree, f)
			}
			vs := strataVariants(tree)
			if len(vs) != 1 {
				t.Fatalf("variants = %+v", vs)
			}
			v := vs[0]
			if c.want == "" {
				if v.VisionSize != 0 || v.Size != 100 || len(v.Files) != 1 {
					t.Errorf("unexpected companion: %+v", v)
				}
			} else if v.VisionSize != 3 || v.Size != 103 || len(v.Files) != 2 || v.Files[1].Path != c.want {
				t.Errorf("variant = %+v, want %s", v, c.want)
			}
		})
	}
}

func TestVariantsAuxiliaryFilesDoNotMakeVisionAmbiguous(t *testing.T) {
	vs := Variants([]File{
		{Path: "Model-Q4_K_M.gguf", Size: 10},
		{Path: "dspark-Model-Q8_0.gguf", Size: 1},
		{Path: "engram/Model-engram-BF16.gguf_file", Size: 2},
		{Path: "Old_Support/Model-Q4_K_M.gguf_file", Size: 99},
		{Path: "Old_Support/mmproj-F16.gguf_file", Size: 99},
		{Path: "mmproj-F16.gguf", Size: 3},
	})
	v, err := FindVariant(vs, "Model-Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	if v.Size != 13 || v.VisionSize != 3 || v.Files[0].Path != "Model-Q4_K_M.gguf" {
		t.Errorf("full model = %+v", v)
	}
	for _, v := range vs {
		if v.Name != "Model-Q4_K_M" && v.VisionSize != 0 {
			t.Errorf("auxiliary model gained vision: %+v", v)
		}
	}
}

func TestVariantsDoNotMixSplitFormats(t *testing.T) {
	vs := Variants([]File{
		{Path: "Model-Q4_K_M-00001-of-00002.gguf", Size: 10},
		{Path: "Model-Q4_K_M-00002-of-00002.gguf", Size: 10},
		{Path: "Mainline_Support/Model-Q4_K_M-00001-of-00002.gguf_file", Size: 11},
		{Path: "mmproj-F16.gguf", Size: 3},
	})
	if len(vs) != 0 {
		t.Errorf("mixed incompatible split formats: %+v", vs)
	}
}
