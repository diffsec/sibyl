package models

import (
	"path/filepath"
	"regexp"
	"strings"
)

// StrataVisionFiles lists the native image weights in the order the engine
// prefers. Both Inkling layouts have the same weights; v2 aligns the tensors.
func StrataVisionFiles(family string) []string {
	switch family {
	case StrataInkling:
		return []string{"Inkling-2-Mini-Vision-v2.strata", "Inkling-2-Mini-Vision.strata"}
	case StrataQwen4:
		return []string{"Qwen4-35B-A3B-Vision.strata"}
	case StrataNemoChonk:
		return []string{"NemoChonk-Nano-95B-A7B-Vision.strata"}
	default:
		return nil
	}
}

// CanInstallVision excludes models that cannot accept images and models
// that already have a companion, even when the operator switched it off.
func (m Model) CanInstallVision(s Settings) bool {
	return m.VisionPath == "" && !m.Drafter && !m.Voice() && !s.Embedding &&
		(m.Engine == "" || m.Engine == EngineStrata && len(StrataVisionFiles(m.Family)) > 0)
}

// VisionEnabled reports whether the local server will load the image weights.
// Without a setting, finding a matching companion enables image input. The
// projector of a voice model holds its audio weights, not image weights, and
// the model always loads it.
func (m Model) VisionEnabled(s Settings) bool {
	return m.VisionPath != "" && !m.Drafter && !m.Voice() && !s.Embedding && (s.Vision == nil || *s.Vision)
}

// VisionWeights is the extra GPU weight budget, separate from the language
// model's tensor index and from any experts offloaded to the CPU.
// NCX's image reader runs on the CPU and is budgeted separately in system RAM.
func (m Model) VisionWeights(s Settings) int64 {
	if m.Family != StrataNemoChonk && m.VisionEnabled(s) {
		return VisionBudget(m.Family, m.VisionSize)
	}
	return 0
}

// StrataRAM mirrors the launcher: the PLE table stays in system RAM, the
// CPU image reader can widen 16-bit weights to 32 bits, and either needs
// another 2 GiB of headroom. Text-only Inkling has no such requirement.
func StrataRAM(ple, vision int64) int64 {
	if ple == 0 && vision == 0 {
		return 0
	}
	return ple + 2*vision + 2<<30
}

// VisionBudget includes the native Strata engines' image buffers as well as
// the weights. Budget for the GPU reader even if the engine can fall back to
// the CPU on a small card. llama.cpp uses the fit margin for scratch space.
func VisionBudget(family string, size int64) int64 {
	if size == 0 {
		return 0
	}
	switch family {
	case StrataInkling:
		return max(size, 1332<<20)
	case StrataQwen4, StrataNemoChonk:
		return max(size, 1229<<20)
	default:
		return size
	}
}

var (
	projectorTag = regexp.MustCompile(`(?i)(^|[._-])mmproj([._-]|$)`)
	quantSuffix  = regexp.MustCompile(`(^|[._-])(?:ud-)?(?:bf16|fp?(?:16|32)|i?q[0-9]+[a-z0-9_]*|mxfp4)$`)
)

// IsProjector recognizes both mmproj-Model-f16.gguf and Model.mmproj-f16.gguf.
func IsProjector(name string) bool {
	ext := filepath.Ext(name)
	return (strings.EqualFold(ext, ".gguf") || strings.EqualFold(ext, ".gguf_file")) &&
		projectorTag.MatchString(strings.TrimSuffix(name, ext))
}

// GGUFStem groups the quantizations and shards that can share a projector.
func GGUFStem(name string) string {
	name = strings.ToLower(filepath.Base(name))
	if m := splitShard.FindStringSubmatch(name); m != nil {
		name = m[1]
	} else {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	return quantSuffix.ReplaceAllString(name, "")
}

func projectorStem(name string) string {
	stem := projectorTag.ReplaceAllString(GGUFStem(name), "-")
	return strings.Trim(stem, "._-")
}

// GenericProjector reports whether the name relies on the surrounding folder
// to identify the model, as in mmproj-F16.gguf or mmproj-model-f16.gguf.
func GenericProjector(name string) bool {
	stem := projectorStem(name)
	return stem == "" || stem == "model"
}

// PickProjector returns a matching basename. Prefer an explicit model name
// over a generic file and F16 over larger or quantized copies. Callers exclude
// generic files when a folder holds more than one model family.
func PickProjector(model string, candidates []string) string {
	stem := GGUFStem(model)
	var best string
	bestRank := 100
	for _, name := range candidates {
		if !IsProjector(name) || !safeArg.MatchString(name) || filepath.Base(name) != name {
			continue
		}
		rank := 0
		switch projectorStem(name) {
		case stem:
		case "", "model":
			rank = 10
		default:
			continue
		}
		base := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
		switch strings.TrimLeft(quantSuffix.FindString(base), "-_.") {
		case "f16", "fp16":
		case "bf16":
			rank++
		case "f32", "fp32":
			rank += 2
		default:
			rank += 3
		}
		if rank < bestRank || rank == bestRank && name < best {
			best, bestRank = name, rank
		}
	}
	return best
}
