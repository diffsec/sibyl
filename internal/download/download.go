// Package download fetches GGUF models from Hugging Face into the models
// directory. Jobs run one at a time. Each file is downloaded into a hidden
// partial directory, resumed with HTTP Range after a failure, and checked
// against its SHA-256 before the directory is renamed into place. The model
// scanner skips hidden directories, so no half-downloaded model is ever listed.
package download

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/models"
)

// Status is a job state.
type Status string

const (
	Queued      Status = "queued"
	Downloading Status = "downloading"
	Verifying   Status = "verifying"
	Done        Status = "done"
	Failed      Status = "failed"
	Canceled    Status = "canceled"
)

// headroom is the free space left on the disk after a download.
const headroom = 2 << 30

// Job is one model download.
type Job struct {
	ID         string    `json:"id"`
	Repo       string    `json:"repo"`
	Revision   string    `json:"revision"`
	Variant    string    `json:"variant"`
	Dir        string    `json:"dir"`            // final directory name under the models directory or pool
	Pool       string    `json:"pool,omitempty"` // empty for the models directory
	Files      []hf.File `json:"files"`
	Status     Status    `json:"status"`
	BytesDone  int64     `json:"bytes_done"`
	BytesTotal int64     `json:"bytes_total"`
	Error      string    `json:"error,omitempty"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
	// CompanionOnly adds a missing image companion without replacing the
	// installed model. BaseFiles pins the installed files that must match.
	CompanionOnly bool      `json:"companion_only,omitempty"`
	BaseFiles     []hf.File `json:"base_files,omitempty"`
	// ModelID identifies an explicit in-place install. Verify its weights
	// directly, without requiring or creating a download manifest.
	ModelID string `json:"model_id,omitempty"`
}

// Manager runs download jobs.
type Manager struct {
	ModelsDir string
	// PoolsDir holds one directory per model pool. A job can download into a pool.
	PoolsDir  string
	StateFile string
	HF        *hf.Client
	Log       *slog.Logger
	// OnDone runs after a model is moved into place, so the caller can
	// regenerate the llama-swap configuration.
	OnDone func()
	// HTTP downloads file bodies. It must not have an overall timeout.
	HTTP *http.Client
	// StallTimeout aborts and retries an attempt that receives no data.
	StallTimeout time.Duration

	saveMu  sync.Mutex // serialize snapshots and writes to the shared temporary file
	mu      sync.Mutex
	jobs    map[string]*Job
	cancels map[string]context.CancelFunc
	wake    chan struct{}
}

var dirUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// DirName turns a variant name into a folder name. The folder and the file
// base name match, so the model gets a short ID (see models.ID).
func DirName(variant string) string {
	d := dirUnsafe.ReplaceAllString(filepath.Base(variant), "-")
	return strings.Trim(d, "-.")
}

// genericNames are file names that say nothing of the model, as many
// LoRA repositories name their adapter file.
var genericNames = map[string]bool{
	"adapter": true, "adapter_model": true, "adapter-model": true, "ggml-adapter-model": true,
	"lora": true, "lora_adapter": true, "lora-adapter": true, "model": true,
}

// namedAfterRepo gives a one-file variant with a generic name, such as
// adapter.gguf, a folder and a file named after the repository. Two such
// files from two repositories would otherwise get one folder and one
// model ID.
func namedAfterRepo(repo string, v hf.Variant) (string, []hf.File) {
	dir := DirName(v.Name)
	if len(v.Files) != 1 || !genericNames[strings.ToLower(dir)] {
		return dir, v.Files
	}
	_, name, _ := strings.Cut(repo, "/")
	dir = DirName(name + "-" + dir)
	f := v.Files[0]
	f.Dest = dir + strings.ToLower(filepath.Ext(f.Path))
	return dir, []hf.File{f}
}

// Start loads saved jobs, requeues unfinished ones, and starts the worker.
func (m *Manager) Start(ctx context.Context) error {
	m.jobs = map[string]*Job{}
	m.cancels = map[string]context.CancelFunc{}
	m.wake = make(chan struct{}, 1)
	if m.StallTimeout == 0 {
		m.StallTimeout = 2 * time.Minute
	}
	if m.HTTP == nil {
		m.HTTP = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: time.Minute,
			TLSHandshakeTimeout:   30 * time.Second,
		}}
	}
	data, err := os.ReadFile(m.StateFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		var saved []*Job
		if err := json.Unmarshal(data, &saved); err != nil {
			return fmt.Errorf("parse %s: %w", m.StateFile, err)
		}
		for _, j := range saved {
			if j.Status == Downloading || j.Status == Verifying {
				j.Status = Queued
			}
			m.jobs[j.ID] = j
		}
	}
	go m.worker(ctx)
	m.poke()
	return nil
}

func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// List returns every job, newest first.
func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, *j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Created.After(out[b].Created) })
	return out
}

// Get returns one job.
func (m *Manager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return *j, true
}

// Add queues a download of one variant into the models directory, or into
// a pool. An empty revision means the current commit of main, pinned now so
// every file comes from one commit.
func (m *Manager) Add(ctx context.Context, repo, revision, variant, pool string) (Job, error) {
	if !hf.ValidRepo(repo) {
		return Job{}, fmt.Errorf("invalid repository %q", repo)
	}
	if pool != "" {
		if fi, err := os.Stat(filepath.Join(m.PoolsDir, pool)); !models.PoolRE.MatchString(pool) || err != nil || !fi.IsDir() {
			return Job{}, fmt.Errorf("no model pool %q", pool)
		}
	}
	revision, variants, err := m.variants(ctx, repo, revision)
	if err != nil {
		return Job{}, err
	}
	v, err := hf.FindVariant(variants, variant)
	if err != nil {
		return Job{}, err
	}
	dir, files := namedAfterRepo(repo, v)
	if dir == "" {
		return Job{}, fmt.Errorf("variant %q has no usable name", v.Name)
	}
	var baseFiles []hf.File
	if _, err := os.Lstat(filepath.Join(m.root(pool), dir)); err == nil {
		vision, ok := visionFile(v)
		if !ok {
			return Job{}, fmt.Errorf("%s is already installed", dir)
		}
		for _, f := range v.Files {
			if f.Path != vision.Path {
				baseFiles = append(baseFiles, f)
			}
		}
		probe := &Job{Repo: repo, Variant: v.Name, Dir: dir, Pool: pool, Files: []hf.File{vision}, BaseFiles: baseFiles}
		if err := m.checkInstalledBase(probe); err != nil {
			return Job{}, fmt.Errorf("%s is already installed: %w", dir, err)
		}
		if _, err := os.Lstat(filepath.Join(m.root(pool), dir, destOf(vision))); !errors.Is(err, os.ErrNotExist) {
			return Job{}, fmt.Errorf("%s is already installed", dir)
		}
		v.Files, v.Size = []hf.File{vision}, vision.Size
		files = v.Files
	}

	return m.enqueue(Job{
		Repo: repo, Revision: revision, Variant: v.Name, Dir: dir,
		Pool: pool, Files: files, BytesTotal: v.Size,
		CompanionOnly: len(baseFiles) > 0, BaseFiles: baseFiles,
	})
}

func (m *Manager) variants(ctx context.Context, repo, revision string) (string, []hf.Variant, error) {
	if revision == "" {
		rev, err := m.HF.Revision(ctx, repo)
		if err != nil {
			return "", nil, err
		}
		revision = rev
	}
	if !hf.ValidRevision(revision) {
		return "", nil, fmt.Errorf("revision must be a 40-character commit SHA, got %q", revision)
	}
	variants, err := m.HF.RepoVariants(ctx, repo, revision)
	return revision, variants, err
}

func (m *Manager) enqueue(job Job) (Job, error) {
	m.mu.Lock()
	for _, existing := range m.jobs {
		if existing.Pool != job.Pool || existing.Dir != job.Dir {
			continue
		}
		if existing.CompanionOnly && job.CompanionOnly && destOf(existing.Files[0]) != destOf(job.Files[0]) {
			continue
		}
		if existing.Status == Queued || existing.Status == Downloading || existing.Status == Verifying {
			m.mu.Unlock()
			return Job{}, fmt.Errorf("%s is already downloading (job %s)", job.Dir, existing.ID)
		}
	}
	j := &job
	j.ID, j.Status, j.Created = newID(), Queued, time.Now().UTC()
	j.Updated = j.Created
	m.jobs[j.ID] = j
	// The worker can change the job as soon as the lock is free.
	out := *j
	m.mu.Unlock()

	if err := m.save(); err != nil {
		return Job{}, err
	}
	m.poke()
	return out, nil
}

// visionFile is the companion already selected by Hugging Face discovery,
// not any other auxiliary file in the repository.
func visionFile(v hf.Variant) (hf.File, bool) {
	if v.VisionSize == 0 {
		return hf.File{}, false
	}
	family := models.StrataFamily(v.Name + ".strata")
	for _, f := range v.Files {
		base := filepath.Base(f.Path)
		if v.Engine == "" && models.IsProjector(base) {
			return f, true
		}
		for _, name := range models.StrataVisionFiles(family) {
			if base == name {
				return f, true
			}
		}
	}
	return hf.File{}, false
}

// checkInstalledBase checks provenance and file presence without rehashing
// all installed weights. Only an identical pinned set can gain a companion.
func (m *Manager) checkInstalledBase(j *Job) error {
	dir := filepath.Join(m.root(j.Pool), j.Dir)
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("the installed model directory changed")
	}
	sourcePath := filepath.Join(dir, ".sibyl-source.json")
	if st, err := os.Lstat(sourcePath); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("no managed model provenance")
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	var source struct {
		Repo, Variant string
		Files         []hf.File
	}
	if err := json.Unmarshal(data, &source); err != nil {
		return fmt.Errorf("read installed provenance: %w", err)
	}
	if source.Repo != j.Repo || source.Variant != j.Variant {
		return fmt.Errorf("the installed model has different provenance")
	}
	for _, f := range j.BaseFiles {
		matched := false
		for _, old := range source.Files {
			if old.Path == f.Path && destOf(old) == destOf(f) && old.Size == f.Size &&
				((f.SHA256 != "" && old.SHA256 == f.SHA256) || (f.GitOID != "" && old.GitOID == f.GitOID)) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("the installed source of %s differs; refusing to mix model revisions", f.Path)
		}
		dest := dir
		parts := strings.Split(destOf(f), string(filepath.Separator))
		for i, part := range parts {
			dest = filepath.Join(dest, part)
			st, err := os.Lstat(dest)
			if err != nil || (i < len(parts)-1 && !st.IsDir()) ||
				(i == len(parts)-1 && (!st.Mode().IsRegular() || st.Size() != f.Size)) {
				return fmt.Errorf("the installed file %s changed", f.Path)
			}
		}
	}
	return nil
}

// installedCompanion also handles a restart just after atomic publication:
// identical verified content is complete, but user files are never replaced.
func (m *Manager) installedCompanion(j *Job) (bool, error) {
	f := j.Files[0]
	dest := filepath.Join(m.root(j.Pool), j.Dir, destOf(f))
	st, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() || st.Size() != f.Size {
		return false, fmt.Errorf("the companion destination already exists")
	}
	if err := verify(dest, f); err != nil {
		return false, fmt.Errorf("the companion destination already exists: %w", err)
	}
	return true, nil
}

// Cancel stops a job and deletes its partial files.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no job %q", id)
	}
	if j.Status == Done || j.Status == Failed || j.Status == Canceled {
		m.mu.Unlock()
		return fmt.Errorf("job %s has already finished (%s)", id, j.Status)
	}
	j.Status = Canceled
	j.Updated = time.Now().UTC()
	if cancel := m.cancels[id]; cancel != nil {
		cancel()
	}
	partial := m.partialDir(j)
	m.mu.Unlock()
	_ = os.RemoveAll(partial)
	return m.save()
}

// Retry requeues a failed job. Its partial files are kept, so it resumes.
func (m *Manager) Retry(id string) error {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no job %q", id)
	}
	if j.Status != Failed {
		m.mu.Unlock()
		return fmt.Errorf("job %s is %s, not failed", id, j.Status)
	}
	j.Status = Queued
	j.Error = ""
	j.Updated = time.Now().UTC()
	m.mu.Unlock()
	if err := m.save(); err != nil {
		return err
	}
	m.poke()
	return nil
}

// root is the directory that a job downloads into.
func (m *Manager) root(pool string) string {
	if pool == "" {
		return m.ModelsDir
	}
	return filepath.Join(m.PoolsDir, pool)
}

// partialDir is on the same file system as the final directory, so the
// last step is a rename.
func (m *Manager) partialDir(j *Job) string {
	return filepath.Join(m.root(j.Pool), ".partial-"+j.ID)
}

func (m *Manager) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		}
		for {
			j := m.next()
			if j == nil {
				break
			}
			m.run(ctx, j)
		}
	}
}

func (m *Manager) next() *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	var next *Job
	for _, j := range m.jobs {
		if j.Status == Queued && (next == nil || j.Created.Before(next.Created)) {
			next = j
		}
	}
	return next
}

func (m *Manager) setStatus(j *Job, s Status, errMsg string) {
	m.mu.Lock()
	if j.Status != Canceled {
		j.Status = s
		j.Error = errMsg
	}
	j.Updated = time.Now().UTC()
	m.mu.Unlock()
	if err := m.save(); err != nil {
		m.Log.Error("save download state", "err", err)
	}
}

func (m *Manager) run(parent context.Context, j *Job) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	m.mu.Lock()
	m.cancels[j.ID] = cancel
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.cancels, j.ID)
		m.mu.Unlock()
	}()

	m.setStatus(j, Downloading, "")
	m.Log.Info("download started", "job", j.ID, "repo", j.Repo, "variant", j.Variant)
	if err := m.fetchAll(ctx, j); err != nil {
		if ctx.Err() != nil && parent.Err() == nil {
			return // canceled by the user; Cancel already cleaned up
		}
		m.Log.Error("download failed", "job", j.ID, "err", err)
		m.setStatus(j, Failed, err.Error())
		return
	}
	m.setStatus(j, Done, "")
	m.Log.Info("download finished", "job", j.ID, "dir", j.Dir)
	if m.OnDone != nil {
		m.OnDone()
	}
}

func (m *Manager) fetchAll(ctx context.Context, j *Job) error {
	var checked []os.FileInfo
	if j.CompanionOnly {
		var err error
		if j.ModelID != "" {
			m.setStatus(j, Verifying, "")
			checked, err = m.verifyWeights(ctx, j)
		} else {
			err = m.checkInstalledBase(j)
		}
		if err != nil {
			return err
		}
		if exists, err := m.installedCompanion(j); err != nil || exists {
			return err
		}
		if j.ModelID != "" {
			m.setStatus(j, Downloading, "")
		}
	}
	partial := m.partialDir(j)
	if err := os.MkdirAll(partial, 0o750); err != nil {
		return err
	}
	if err := m.checkSpace(j, partial); err != nil {
		return err
	}
	for _, f := range j.Files {
		if err := m.fetchFile(ctx, j, partial, f); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	m.setStatus(j, Verifying, "")
	for _, f := range j.Files {
		path := filepath.Join(partial, destOf(f))
		if err := verify(path, f); err != nil {
			_ = os.Remove(path) // discard corrupt partials, never an installed file
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	if j.CompanionOnly {
		if err := ctx.Err(); err != nil {
			return err
		}
		if j.ModelID != "" {
			if _, err := m.weightFiles(j, checked); err != nil {
				return err
			}
		} else if err := m.checkInstalledBase(j); err != nil {
			return err
		}
		f := j.Files[0]
		root, err := os.OpenRoot(m.root(j.Pool))
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		src := filepath.Join(filepath.Base(partial), destOf(f))
		if err := root.Link(src, filepath.Join(j.Dir, destOf(f))); err != nil {
			if exists, checkErr := m.installedCompanion(j); checkErr != nil || !exists {
				return fmt.Errorf("publish image companion without replacing existing files: %w", err)
			}
		}
		// Existing provenance continues to describe the untouched base
		// revision. The job records the companion's own pinned source.
		if err := os.RemoveAll(partial); err != nil {
			m.Log.Warn("remove completed companion partial", "job", j.ID, "err", err)
		}
		return nil
	}
	source, err := json.MarshalIndent(map[string]any{
		"repo": j.Repo, "revision": j.Revision, "variant": j.Variant, "files": j.Files,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(partial, ".sibyl-source.json"), source, 0o640); err != nil {
		return err
	}
	final := filepath.Join(m.root(j.Pool), j.Dir)
	if _, err := os.Stat(final); err == nil {
		return fmt.Errorf("%s appeared during the download; keeping the partial files in %s", final, partial)
	}
	return os.Rename(partial, final)
}

// checkSpace fails early when the disk cannot hold the rest of the download.
func (m *Manager) checkSpace(j *Job, partial string) error {
	var have int64
	for _, f := range j.Files {
		if st, err := os.Stat(filepath.Join(partial, destOf(f))); err == nil {
			have += st.Size()
		}
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(m.root(j.Pool), &st); err != nil {
		return err
	}
	free := int64(st.Bavail) * int64(st.Bsize) // Bsize is int64 on Linux and uint32 on macOS
	need := j.BytesTotal - have + headroom
	if free < need {
		return fmt.Errorf("not enough disk space: need %d GiB, %d GiB free", need>>30, free>>30)
	}
	return nil
}

// fetchFile downloads one file, resuming from a partial file and retrying
// with backoff. Each attempt fails if no data arrives for StallTimeout.
func (m *Manager) fetchFile(ctx context.Context, j *Job, dir string, f hf.File) error {
	dest := filepath.Join(dir, destOf(f))
	// A file of a model folder can be in a subfolder.
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt*attempt) * time.Second
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		done, err := m.attempt(ctx, j, dest, f)
		if done {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A refusal does not change on retry: the user must set a token
		// or accept the repository's terms first.
		if errors.Is(err, hf.ErrAccess) {
			return err
		}
		lastErr = err
		m.Log.Warn("download attempt failed", "job", j.ID, "file", f.Path, "attempt", attempt+1, "err", err)
	}
	return lastErr
}

func (m *Manager) attempt(parent context.Context, j *Job, dest string, f hf.File) (bool, error) {
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return false, err
	}
	defer func() { _ = out.Close() }()
	have, err := out.Seek(0, io.SeekEnd)
	if err != nil {
		return false, err
	}
	if have == f.Size {
		return true, nil
	}
	if have > f.Size {
		if err := out.Truncate(0); err != nil {
			return false, err
		}
		have = 0
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.HF.FileURL(j.Repo, j.Revision, f.Path), nil)
	if err != nil {
		return false, err
	}
	m.HF.Authorize(req)
	if have > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
	}
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusPartialContent && have > 0:
	case resp.StatusCode == http.StatusOK:
		if have > 0 { // the server ignored the Range header; start over
			if err := out.Truncate(0); err != nil {
				return false, err
			}
			if _, err := out.Seek(0, io.SeekStart); err != nil {
				return false, err
			}
			have = 0
		}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return false, hf.ErrAccess
	default:
		return false, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	stall := time.AfterFunc(m.StallTimeout, cancel)
	defer stall.Stop()
	buf := make([]byte, 1<<20)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			stall.Reset(m.StallTimeout)
			if _, err := out.Write(buf[:n]); err != nil {
				return false, err
			}
			have += int64(n)
			m.progress(j)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return false, rerr
		}
	}
	if have != f.Size {
		return false, fmt.Errorf("got %d of %d bytes", have, f.Size)
	}
	return true, nil
}

// progress recomputes BytesDone from the partial files on disk.
func (m *Manager) progress(j *Job) {
	var done int64
	for _, f := range j.Files {
		if st, err := os.Stat(filepath.Join(m.partialDir(j), destOf(f))); err == nil {
			done += st.Size()
		}
	}
	m.mu.Lock()
	j.BytesDone = done
	m.mu.Unlock()
}

// destOf returns where a file goes inside the model folder: its Dest, or
// its base name. A Dest that is not a plain relative path falls back to the
// base name, so a file never lands outside the folder.
func destOf(f hf.File) string {
	if f.Dest != "" && hf.SafePath(f.Dest) {
		return filepath.FromSlash(f.Dest)
	}
	return filepath.Base(f.Path)
}

// verify checks a downloaded file against its SHA-256, or against its Git
// blob ID when Hugging Face gives no SHA-256 for it. A Git blob ID is the
// SHA-1 of "blob <size>\x00" and the content.
func verify(path string, f hf.File) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return checkDigest(file, f)
}

func checkDigest(file io.Reader, f hf.File) error {
	want, name, h := f.SHA256, "SHA-256", sha256.New()
	if want == "" {
		if f.GitOID == "" {
			return errors.New("no digest to verify against")
		}
		// SHA-1 is what Git names a blob with. The commit that pins the
		// download is itself a SHA-1.
		want, name, h = f.GitOID, "Git blob ID", sha1.New()
		if _, err := fmt.Fprintf(h, "blob %d\x00", f.Size); err != nil {
			return err
		}
	}
	if _, err := io.Copy(h, file); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s mismatch: got %s, want %s", name, got, want)
	}
	return nil
}

func (m *Manager) save() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	jobs := make([]*Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		c := *j
		jobs = append(jobs, &c)
	}
	m.mu.Unlock()
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].Created.Before(jobs[b].Created) })
	data, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.StateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, m.StateFile)
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
