package download

import (
	"testing"

	"github.com/diffsec/sibyl/internal/hf"
)

// A one-file variant with a generic name, as many LoRA repositories name
// their adapter, takes the repository's name, so two such adapters get
// two folders and two model IDs.
func TestNamedAfterRepo(t *testing.T) {
	one := func(p string) hf.Variant {
		return hf.Variant{Name: p[:len(p)-len(".gguf")], Files: []hf.File{{Path: p}}, Shards: 1}
	}
	dir, files := namedAfterRepo("AtomicChat/Qwen4-35B-A3B-Pi-LoRA", one("adapter.gguf"))
	if dir != "Qwen4-35B-A3B-Pi-LoRA-adapter" || files[0].Dest != "Qwen4-35B-A3B-Pi-LoRA-adapter.gguf" || files[0].Path != "adapter.gguf" {
		t.Errorf("adapter.gguf: %s %+v", dir, files)
	}
	dir, files = namedAfterRepo("u/Repo", one("gguf/step-070/Adapter_Model.GGUF"))
	if dir != "Repo-Adapter_Model" || files[0].Dest != "Repo-Adapter_Model.gguf" {
		t.Errorf("a generic name in a subfolder: %s %+v", dir, files)
	}
	dir, files = namedAfterRepo("u/Repo", one("Inkling-2-Mini-Atomic-SWE-Hermes-F16.gguf"))
	if dir != "Inkling-2-Mini-Atomic-SWE-Hermes-F16" || files[0].Dest != "" {
		t.Errorf("a named file changed: %s %+v", dir, files)
	}
}
