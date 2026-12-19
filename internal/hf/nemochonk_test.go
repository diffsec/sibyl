package hf

import (
	"slices"
	"strings"
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestNemoChonkVariants(t *testing.T) {
	const prefix = "NemoChonk-Nano-95B-A7B-"
	required := []string{"tokenizer/tekken.json", "tokenizer/tokenizer.json", "tokenizer/generation_config.json", "tokenizer/chat_template.jinja"}
	var tree []treeEntry
	for _, p := range append([]string{
		prefix + "Compact.strata", prefix + "Ultra.strata", prefix + "Vision.strata",
		prefix + "DMTP5.strata", prefix + "Draft.strata", prefix + "Other.strata",
		prefix + "Compact-extra.strata", "assets/hero.png",
	}, required...) {
		tree = append(tree, treeEntry{Type: "file", Path: p, Size: 10, OID: strings.Repeat("a", 40)})
	}
	variants := strataVariants(tree)
	if len(variants) != 2 {
		t.Fatalf("variants: %+v", variants)
	}
	for i, build := range []string{"Compact", "Ultra"} {
		v := variants[i]
		if v.Name != prefix+build || v.Engine != models.EngineStrata || v.Size != 60 || v.RAM != 0 || v.VisionSize != 10 || v.Shards != 6 {
			t.Errorf("variant: %+v", v)
		}
		want := append([]string{prefix + build + ".strata", prefix + "Vision.strata"}, required...)
		slices.Sort(want)
		var got []string
		for _, f := range v.Files {
			if f.Dest != f.Path {
				t.Errorf("lost tokenizer-relative destination: %+v", f)
			}
			got = append(got, f.Path)
		}
		if !slices.Equal(got, want) {
			t.Errorf("download files %v, want %v", got, want)
		}
	}
	for _, missing := range required {
		t.Run("missing/"+missing, func(t *testing.T) {
			incomplete := slices.DeleteFunc(slices.Clone(tree), func(e treeEntry) bool { return e.Path == missing })
			if got := strataVariants(incomplete); len(got) != 0 {
				t.Fatalf("offered model without %s: %+v", missing, got)
			}
		})
	}
	textOnly := slices.DeleteFunc(slices.Clone(tree), func(e treeEntry) bool { return e.Path == prefix+"Vision.strata" })
	if got := strataVariants(textOnly); len(got) != 2 || got[0].VisionSize != 0 || got[0].Size != 50 || got[1].VisionSize != 0 {
		t.Fatalf("text-only variants: %+v", got)
	}
}
