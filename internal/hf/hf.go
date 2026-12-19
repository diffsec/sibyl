// Package hf is a small client for the Hugging Face Hub API: search GGUF
// repositories, list a repository's GGUF files, and build download URLs.
package hf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/diffsec/sibyl/internal/gguf"
	"github.com/diffsec/sibyl/internal/models"
)

// DefaultBase is the Hub address.
const DefaultBase = "https://huggingface.co"

var (
	repoRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	revisionRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitOIDRe   = regexp.MustCompile(`^[0-9a-f]{40}$`) // a Git blob ID: SHA-1
	splitRe    = regexp.MustCompile(`^(.*)-([0-9]{5})-of-([0-9]{5})\.gguf$`)
)

// altExt is the extension of a GGUF file that a repository keeps out of the
// file lists of other tools. unsloth/Inkling-2-Mini-GGUF has its files for
// mainline llama.cpp as Mainline_Support/<name>.gguf_file, next to files
// with the same names in a layout that only Unsloth's llama.cpp reads.
const altExt = ".gguf_file"

// isGGUF reports a GGUF file, by either extension.
func isGGUF(p string) bool { return strings.HasSuffix(strings.ToLower(p), ".gguf") || isAlt(p) }

// isAlt reports a file with the altExt extension.
func isAlt(p string) bool { return strings.HasSuffix(strings.ToLower(p), altExt) }

// ValidRepo reports whether id looks like "owner/name".
func ValidRepo(id string) bool { return repoRe.MatchString(id) && !strings.Contains(id, "..") }

// ValidRevision reports whether rev is a full commit SHA.
func ValidRevision(rev string) bool { return revisionRe.MatchString(rev) }

// Client talks to the Hub.
type Client struct {
	Base string
	HTTP *http.Client

	mu    sync.RWMutex
	token string // optional, for gated and private repositories
}

// New returns a Client for base with request timeouts suited to API calls.
func New(base, token string) *Client {
	return &Client{Base: strings.TrimSuffix(base, "/"), HTTP: &http.Client{Timeout: 30 * time.Second}, token: token}
}

// SetToken changes the access token for later requests. An empty token
// signs out.
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = token
}

// HasToken reports whether requests carry a token.
func (c *Client) HasToken() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token != ""
}

// Authorize adds the token, if any, to a request to the Hub.
func (c *Client) Authorize(req *http.Request) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

// ErrAccess means the Hub refused a request: the repository is gated or
// private, and the token is missing or has no access.
var ErrAccess = errors.New("hugging face refused access: the repository is gated or private. " +
	"Accept its terms on huggingface.co with your account, and set an access token in Sibyl")

// WhoAmI returns the account name for a token, which it checks with the Hub.
func (c *Client) WhoAmI(ctx context.Context, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/whoami-v2", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("hugging face rejected the token: check that it is a valid access token")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("hugging face: %s", resp.Status)
	}
	var who struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&who); err != nil {
		return "", err
	}
	if who.Name == "" {
		return "", errors.New("hugging face returned no account name for the token")
	}
	return who.Name, nil
}

// Summary is one search result.
type Summary struct {
	ID        string `json:"id"`
	Downloads int    `json:"downloads"`
	Likes     int    `json:"likes"`
	Gated     any    `json:"gated,omitempty"`
	Modified  string `json:"lastModified,omitempty"`
}

// File is one file in a repository at one revision.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// GitOID is the Git blob ID of a file that is not in LFS. Hugging Face
	// gives a SHA-256 for LFS files only, so a small file is checked
	// against this SHA-1 of its Git blob.
	GitOID string `json:"git_oid,omitempty"`
	// Dest is the file's path inside the model folder. An empty Dest means
	// the base name of Path, which is where a GGUF file goes.
	Dest string `json:"dest,omitempty"`
}

// Variant is one downloadable model: a single GGUF file, a full split set,
// or a whole Edge0 model folder.
type Variant struct {
	Name string `json:"name"`
	Size int64  `json:"size_bytes"`
	// VisionSize is the matched image companion's size, included in Size.
	VisionSize int64  `json:"vision_bytes,omitempty"`
	Shards     int    `json:"shards"`
	Files      []File `json:"files"`
	// Engine is "edge0" for an Edge0 model folder, and empty for GGUF.
	Engine string `json:"engine,omitempty"`
	// RAM is the system memory that an Edge0 model keeps while it runs.
	RAM int64 `json:"ram_bytes,omitempty"`
}

func (c *Client) get(ctx context.Context, rawURL string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	c.Authorize(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return ErrAccess
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("hugging face: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
}

// searchTags are the Hub tags of the repositories that Sibyl can run: GGUF
// files for llama.cpp, and .strata packs for the Strata engines.
var searchTags = []string{"gguf", "strata"}

// Search finds GGUF and Strata repositories, most downloaded first.
func (c *Client) Search(ctx context.Context, query string, limit int) ([]Summary, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	seen := map[string]bool{}
	var out []Summary
	for _, tag := range searchTags {
		q := url.Values{"search": {query}, "filter": {tag}, "sort": {"downloads"}, "limit": {fmt.Sprint(limit)}}
		var page []Summary
		if err := c.get(ctx, c.Base+"/api/models?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		for _, s := range page {
			if !seen[s.ID] {
				seen[s.ID] = true
				out = append(out, s)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Downloads > out[j].Downloads })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Revision returns the commit that "main" points to.
func (c *Client) Revision(ctx context.Context, repo string) (string, error) {
	if !ValidRepo(repo) {
		return "", fmt.Errorf("invalid repository %q", repo)
	}
	var info struct {
		SHA string `json:"sha"`
	}
	if err := c.get(ctx, c.Base+"/api/models/"+repo, &info); err != nil {
		return "", err
	}
	if !ValidRevision(info.SHA) {
		return "", fmt.Errorf("hugging face returned an invalid revision %q", info.SHA)
	}
	return info.SHA, nil
}

// Files lists the GGUF files of repo at rev, with their SHA-256 digests.
func (c *Client) Files(ctx context.Context, repo, rev string) ([]File, error) {
	if !ValidRepo(repo) || !ValidRevision(rev) {
		return nil, fmt.Errorf("invalid repository %q or revision %q", repo, rev)
	}
	var tree []struct {
		Type string `json:"type"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		LFS  *struct {
			OID string `json:"oid"`
		} `json:"lfs"`
	}
	if err := c.get(ctx, c.Base+"/api/models/"+repo+"/tree/"+rev+"?recursive=true", &tree); err != nil {
		return nil, err
	}
	var out []File
	for _, e := range tree {
		if e.Type != "file" || !isGGUF(e.Path) {
			continue
		}
		if !SafePath(e.Path) || e.LFS == nil || !sha256Re.MatchString(e.LFS.OID) {
			continue // unsafe name, or no digest to verify against
		}
		f := File{Path: e.Path, Size: e.Size, SHA256: e.LFS.OID}
		if isAlt(e.Path) {
			// llama-server and the model scan need the .gguf extension.
			f.Dest = strings.TrimSuffix(path.Base(e.Path), path.Ext(e.Path)) + ".gguf"
		}
		out = append(out, f)
	}
	return out, nil
}

// treeEntry is one entry of a repository's file tree.
type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	OID  string `json:"oid"`
	LFS  *struct {
		OID string `json:"oid"`
	} `json:"lfs"`
}

// tree lists every file of repo at rev.
func (c *Client) tree(ctx context.Context, repo, rev string) ([]treeEntry, error) {
	if !ValidRepo(repo) || !ValidRevision(rev) {
		return nil, fmt.Errorf("invalid repository %q or revision %q", repo, rev)
	}
	var tree []treeEntry
	if err := c.get(ctx, c.Base+"/api/models/"+repo+"/tree/"+rev+"?recursive=true", &tree); err != nil {
		return nil, err
	}
	return tree, nil
}

// folderFile returns the download of a tree entry that keeps its path
// inside the model folder, and false for a file that cannot be verified.
func folderFile(e treeEntry) (File, bool) {
	f := File{Path: e.Path, Size: e.Size, Dest: e.Path}
	switch {
	case e.Type != "file" || !SafePath(e.Path):
		return File{}, false // a hidden file such as .gitattributes, or an unsafe name
	case e.LFS != nil && sha256Re.MatchString(e.LFS.OID):
		f.SHA256 = e.LFS.OID
	case e.LFS == nil && gitOIDRe.MatchString(e.OID):
		f.GitOID = e.OID
	default:
		return File{}, false // no digest to verify against
	}
	return f, true
}

// Edge0Variant returns the whole-folder variant of an Edge0 repository, or
// false for any other repository. An Edge0 repository holds a strata pack at
// its root: model.json and the expert file. The variant leaves out the
// repository's assets folder, which holds pictures for the model card.
func (c *Client) Edge0Variant(ctx context.Context, repo, rev string) (Variant, bool, error) {
	tree, err := c.tree(ctx, repo, rev)
	if err != nil {
		return Variant{}, false, err
	}
	v, ok := edge0Variant(path.Base(repo), tree)
	return v, ok, nil
}

func edge0Variant(name string, tree []treeEntry) (Variant, bool) {
	v := Variant{Name: name, Engine: models.EngineEdge0}
	var manifest, experts bool
	for _, e := range tree {
		if strings.HasPrefix(e.Path, "assets/") {
			continue
		}
		f, ok := folderFile(e)
		if !ok {
			continue
		}
		switch e.Path {
		case "model.json":
			manifest = true
		case "experts.bin":
			experts = true
			v.RAM = models.Edge0RAM(e.Size)
		}
		v.Files = append(v.Files, f)
		v.Size += e.Size
		v.Shards++
	}
	if !manifest || !experts {
		return Variant{}, false
	}
	sort.Slice(v.Files, func(i, j int) bool { return v.Files[i].Path < v.Files[j].Path })
	return v, true
}

// strataParts are the files that a pack of each family needs beside it, by
// their path in the repository. The tokenizer files at the root or in
// tokenizer/ go with every pack.
var strataParts = map[string][]string{
	models.StrataQwen4: {models.StrataPLEFiles[0], "Qwen4-35B-A3B-MTP.strata"},
	models.StrataNemoChonk: {
		"tokenizer/tekken.json", "tokenizer/tokenizer.json",
		"tokenizer/generation_config.json", "tokenizer/chat_template.jinja",
	},
}

// strataVariants returns one variant for each .strata pack at the root of a
// repository of the strata-engine kind. A variant holds the pack, the parts
// that its family needs, its matched image companion, and the tokenizer and
// template files. Other packs and model card pictures stay out. A pack whose
// required parts are missing is not offered.
func strataVariants(tree []treeEntry) []Variant {
	byPath := map[string]File{}
	var shared []File
	for _, e := range tree {
		f, ok := folderFile(e)
		if !ok {
			continue
		}
		byPath[e.Path] = f
		dir, base := path.Split(e.Path)
		if (dir == "" || dir == "tokenizer/") && (strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".jinja")) {
			shared = append(shared, f)
		}
	}
	var out []Variant
	for p, f := range byPath {
		family := models.StrataFamily(p)
		if family == "" || strings.Contains(p, "/") {
			continue
		}
		v := Variant{Name: strings.TrimSuffix(p, path.Ext(p)), Engine: models.EngineStrata, Files: []File{f}}
		complete := true
		for _, part := range strataParts[family] {
			pf, ok := byPath[part]
			if !ok {
				complete = false
				break
			}
			v.Files = append(v.Files, pf)
			if strings.HasSuffix(part, ".gguf") {
				v.RAM = pf.Size
			}
		}
		if !complete {
			continue
		}
		for _, name := range models.StrataVisionFiles(family) {
			if vision, ok := byPath[name]; ok {
				v.Files = append(v.Files, vision)
				v.VisionSize = vision.Size
				break
			}
		}
		for _, sf := range shared {
			if !slices.Contains(strataParts[family], sf.Path) {
				v.Files = append(v.Files, sf)
			}
		}
		for _, vf := range v.Files {
			v.Size += vf.Size
		}
		v.Shards = len(v.Files)
		sort.Slice(v.Files, func(i, j int) bool { return v.Files[i].Path < v.Files[j].Path })
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RepoVariants lists what a repository offers for download: its GGUF
// variants, the whole folder when the repository is an Edge0 model, or one
// variant for each .strata pack. The GGUF files of an Edge0 or a Strata
// repository are parts of its models, so they are not offered alone.
func (c *Client) RepoVariants(ctx context.Context, repo, rev string) ([]Variant, error) {
	tree, err := c.tree(ctx, repo, rev)
	if err != nil {
		return nil, err
	}
	if folder, ok := edge0Variant(path.Base(repo), tree); ok {
		return []Variant{folder}, nil
	}
	if packs := strataVariants(tree); len(packs) > 0 {
		return packs, nil
	}
	files, err := c.Files(ctx, repo, rev)
	if err != nil {
		return nil, err
	}
	return Variants(files), nil
}

// SafePath reports whether a repository path is a plain relative path.
func SafePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsAny(p, "\x00\n\r") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// Variants groups GGUF files into downloadable models. A split set is one
// variant, and only when every shard is present. A matched multimodal
// projector goes with the model, never alone. Importance matrices
// (imatrix*), which a quantizer reads, are left out.
//
// A .gguf_file file is the build of a model for mainline llama.cpp. It
// takes the name of the model, without its folder, and it replaces the
// .gguf file of the same name, which mainline llama.cpp cannot load.
func Variants(files []File) []Variant {
	byName := map[string]*Variant{}
	want := map[string]int{}
	alt := map[string]bool{}
	projectors := make(map[string]map[string]File)
	for _, f := range files {
		if oldSupport(f.Path) {
			continue
		}
		if models.IsProjector(path.Base(f.Path)) {
			dir := path.Dir(f.Path)
			if projectors[dir] == nil {
				projectors[dir] = make(map[string]File)
			}
			base := path.Base(f.Path)
			if isAlt(base) {
				base = strings.TrimSuffix(base, path.Ext(base)) + ".gguf"
				f.Dest = base
			}
			if old, ok := projectors[dir][base]; !ok || isAlt(f.Path) || !isAlt(old.Path) {
				projectors[dir][base] = f
			}
		}
		if isAlt(f.Path) {
			alt[strings.TrimSuffix(path.Base(f.Path), path.Ext(f.Path))] = true
		}
	}
	for _, f := range files {
		if oldSupport(f.Path) {
			continue
		}
		base := path.Base(f.Path)
		if lower := strings.ToLower(base); models.IsProjector(base) || strings.HasPrefix(lower, "imatrix") {
			continue
		}
		name := strings.TrimSuffix(f.Path, path.Ext(f.Path))
		if stem := strings.TrimSuffix(base, path.Ext(base)); alt[stem] {
			if !isAlt(f.Path) {
				continue
			}
		}
		splitPath := f.Path
		if isAlt(splitPath) {
			splitPath = strings.TrimSuffix(splitPath, path.Ext(splitPath)) + ".gguf"
		}
		if m := splitRe.FindStringSubmatch(splitPath); m != nil {
			name = m[1]
			n, _ := strconv.Atoi(m[3]) // five digits, so it always parses
			want[name] = n
		}
		v, ok := byName[name]
		if !ok {
			v = &Variant{Name: name}
			if isAlt(f.Path) {
				v.Name = path.Base(name)
			}
			byName[name] = v
		}
		v.Files = append(v.Files, f)
		v.Size += f.Size
		v.Shards++
	}
	stems := make(map[string]map[string]bool)
	allStems := make(map[string]bool)
	for name, v := range byName {
		if companionExcluded.MatchString(path.Base(name)) {
			continue
		}
		if n, split := want[name]; split && n != v.Shards {
			continue
		}
		dir := path.Dir(v.Files[0].Path)
		if stems[dir] == nil {
			stems[dir] = make(map[string]bool)
		}
		stem := models.GGUFStem(v.Files[0].Path)
		stems[dir][stem] = true
		allStems[stem] = true
	}
	var out []Variant
	for name, v := range byName {
		if n, split := want[name]; split && n != v.Shards {
			continue // incomplete split set
		}
		sort.Slice(v.Files, func(i, j int) bool { return v.Files[i].Path < v.Files[j].Path })
		if !companionExcluded.MatchString(path.Base(v.Name)) {
			if f, ok := matchingProjector(v.Files[0], projectors, len(stems[path.Dir(v.Files[0].Path)]) == 1, len(allStems) == 1); ok {
				v.Files = append(v.Files, f)
				v.Size += f.Size
				v.VisionSize = f.Size
			}
		}
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// A filename can identify a drafter or embedding model before its metadata
// is downloaded. Neither can accept images as a full chat model.
var companionExcluded = regexp.MustCompile(`(?i)(^|[-_.])(dflash[0-9]*|eagle[0-9]*|dspark|engram|draft(er)?|mtp|embeddings?|embed)([-_.]|$)`)

// Old_Support is an obsolete llama.cpp layout, not a mainline alternative.
func oldSupport(p string) bool {
	for _, dir := range strings.Split(path.Dir(p), "/") {
		if strings.EqualFold(dir, "Old_Support") {
			return true
		}
	}
	return false
}

// matchingProjector prefers the model's folder, then the repository root,
// then an mmproj subfolder of either. Do not search unrelated quant folders.
func matchingProjector(model File, folders map[string]map[string]File, localGeneric, repoGeneric bool) (File, bool) {
	base := path.Base(model.Path)
	pick := func(files map[string]File, generic bool) (File, bool) {
		names := make([]string, 0, len(files))
		for name := range files {
			if !generic && models.GenericProjector(name) {
				continue
			}
			names = append(names, name)
		}
		name := models.PickProjector(base, names)
		f, ok := files[name]
		return f, ok
	}
	dir := path.Dir(model.Path)
	if f, ok := pick(folders[dir], localGeneric); ok {
		return f, true
	}
	if dir != "." {
		if f, ok := pick(folders["."], repoGeneric); ok {
			return f, true
		}
	}
	var found File
	for folder, files := range folders {
		if !strings.EqualFold(path.Base(folder), "mmproj") || (path.Dir(folder) != dir && path.Dir(folder) != ".") {
			continue
		}
		if f, ok := pick(files, repoGeneric); ok {
			if found.Path != "" {
				return File{}, false // competing mmproj folders
			}
			found = f
		}
	}
	return found, found.Path != ""
}

// FindVariant returns the variant called name.
func FindVariant(vs []Variant, name string) (Variant, error) {
	for _, v := range vs {
		if v.Name == name {
			return v, nil
		}
	}
	return Variant{}, errors.New("no complete GGUF variant named " + name)
}

// headerLimit bounds the bytes that Weights reads of each file. The tensor
// index follows the keys, and the tokenizer of a large vocabulary makes
// the keys a few MiB.
const headerLimit = 64 << 20

// Weights reads the tensor index of each GGUF file of a variant, with one
// range request per file, and returns the bytes that llama.cpp puts on the
// GPUs and the bytes that it keeps in system RAM. A per-layer embedding
// table in a file of its own, as in unsloth/Qwen4-35B-A3B-GGUF, counts as
// system RAM.
func (c *Client) Weights(ctx context.Context, repo, rev string, v Variant) (gpu, host int64, err error) {
	if !ValidRepo(repo) || !ValidRevision(rev) {
		return 0, 0, fmt.Errorf("invalid repository %q or revision %q", repo, rev)
	}
	var all []gguf.Tensor
	for _, f := range v.Files {
		if !isGGUF(f.Path) || models.IsProjector(path.Base(f.Path)) {
			continue
		}
		ts, err := c.tensors(ctx, repo, rev, f)
		if err != nil {
			return 0, 0, fmt.Errorf("%s: %w", f.Path, err)
		}
		all = append(all, ts...)
	}
	if len(all) == 0 {
		return 0, 0, errors.New("the variant has no GGUF tensors")
	}
	gpu, host, _ = models.SplitTensors(all)
	return gpu, host, nil
}

func (c *Client) tensors(ctx context.Context, repo, rev string, f File) ([]gguf.Tensor, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.FileURL(repo, rev, f.Path), nil)
	if err != nil {
		return nil, err
	}
	c.Authorize(req)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", headerLimit-1))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrAccess
	default:
		return nil, fmt.Errorf("hugging face: %s", resp.Status)
	}
	return gguf.Tensors(io.LimitReader(resp.Body, headerLimit), f.Size)
}

// FileURL is the download address of one file at one revision.
func (c *Client) FileURL(repo, rev, p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return c.Base + "/" + repo + "/resolve/" + rev + "/" + strings.Join(parts, "/")
}
