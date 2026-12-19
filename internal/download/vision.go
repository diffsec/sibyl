package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/diffsec/sibyl/internal/hf"
	"github.com/diffsec/sibyl/internal/models"
)

// AddVision queues one companion in the scanned model's actual folder. Never
// fall back to a full download, even if the folder disappears mid-request.
func (m *Manager) AddVision(ctx context.Context, model models.Model, repo, revision string) (Job, error) {
	if repo == "" && model.Engine == models.EngineStrata {
		switch model.Family {
		case models.StrataInkling:
			repo = "strata-engine/Inkling-2-Mini-Strata"
		case models.StrataQwen4:
			repo = "strata-engine/Qwen4-35B-A3B-Strata"
		case models.StrataNemoChonk:
			repo = "strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata"
		}
	}
	if !hf.ValidRepo(repo) {
		return Job{}, errors.New("enter the original Hugging Face repository as owner/name")
	}
	revision, variants, err := m.variants(ctx, repo, revision)
	if err != nil {
		return Job{}, err
	}
	name := filepath.Base(model.Path)
	var job Job
	for _, v := range variants {
		if v.Engine != model.Engine || v.VisionSize <= 0 {
			continue
		}
		vision, ok := visionFile(v)
		if !ok || vision.SHA256 == "" {
			continue
		}
		// Match the exact pack or all GGUF shards, not unrelated tokenizer
		// files, optional Strata runtime components or just the model family.
		var weights []hf.File
		for _, f := range v.Files {
			if f.Path == vision.Path || (model.Engine == models.EngineStrata && destOf(f) != name) {
				continue
			}
			weights = append(weights, f)
		}
		if len(weights) != model.Shards || len(weights) == 0 || destOf(weights[0]) != name {
			continue
		}
		if job.ModelID != "" {
			return Job{}, fmt.Errorf("more than one variant matches %s in %s", name, repo)
		}
		if model.Engine == "" && models.GenericProjector(destOf(vision)) {
			// A manual folder can contain unrelated models. Never install
			// a projector that would be picked up by the wrong model.
			vision.Dest = "mmproj-" + models.GGUFStem(name) + ".gguf"
			if models.PickProjector(name, []string{vision.Dest}) == "" {
				return Job{}, fmt.Errorf("cannot name a matching projector for %s", name)
			}
		}
		job = Job{Repo: repo, Revision: revision, Variant: v.Name, ModelID: model.ID,
			Pool: model.Pool, Dir: filepath.Dir(model.Path), CompanionOnly: true,
			Files: []hf.File{vision}, BytesTotal: vision.Size, BaseFiles: weights}
	}
	if job.ModelID == "" {
		return Job{}, fmt.Errorf("no matching vision companion for %s in %s; check the repository and original model filename", name, repo)
	}
	if _, err := m.weightFiles(&job, nil); err != nil {
		return Job{}, err
	}
	dest := filepath.Join(m.root(job.Pool), job.Dir, destOf(job.Files[0]))
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return Job{}, fmt.Errorf("cannot install %s: destination exists or is inaccessible", filepath.Base(dest))
	}
	return m.enqueue(job)
}

// weightFiles checks all path components before reading the weights and again
// before publication. A retry or restart always takes a fresh digest first.
func (m *Manager) weightFiles(j *Job, checked []os.FileInfo) ([]os.FileInfo, error) {
	if !filepath.IsLocal(j.Dir) || j.Pool != "" && !models.PoolRE.MatchString(j.Pool) {
		return nil, errors.New("invalid installed model location")
	}
	dir := m.root(j.Pool)
	for _, part := range strings.Split("."+string(filepath.Separator)+j.Dir, string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
			return nil, errors.New("installed model folder is missing or symlinked")
		}
	}
	var files []os.FileInfo
	if checked == nil {
		files = make([]os.FileInfo, len(j.BaseFiles))
	}
	for i, f := range j.BaseFiles {
		name := destOf(f)
		st, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !st.Mode().IsRegular() || st.Size() != f.Size || filepath.Base(name) != name || f.SHA256 == "" {
			return nil, fmt.Errorf("%s does not match the installed model; check the repository and revision", name)
		}
		if checked == nil {
			files[i] = st
		} else if !os.SameFile(st, checked[i]) || !st.ModTime().Equal(checked[i].ModTime()) {
			return nil, fmt.Errorf("%s changed during the vision download", name)
		}
	}
	return files, nil
}

// Hash large weights in the download worker, never in the request handler.
func (m *Manager) verifyWeights(ctx context.Context, j *Job) ([]os.FileInfo, error) {
	files, err := m.weightFiles(j, nil)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(m.root(j.Pool))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	for _, f := range j.BaseFiles {
		file, err := root.Open(filepath.Join(j.Dir, destOf(f)))
		if err != nil {
			return nil, err
		}
		err = checkDigest(weightReader{ctx, file}, f)
		_ = file.Close()
		if err != nil {
			return nil, fmt.Errorf("installed %s: %w", destOf(f), err)
		}
	}
	return files, nil
}

type weightReader struct {
	ctx context.Context
	r   io.Reader
}

func (r weightReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
