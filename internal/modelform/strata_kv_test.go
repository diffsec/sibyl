package modelform

import (
	"testing"

	"github.com/diffsec/sibyl/internal/models"
)

func TestStrataKVSettingsRoundTrip(t *testing.T) {
	for _, value := range []string{"", "int8", "fp16", "k8v4", "q4_0", "fp8"} {
		f := FromSettings(models.Settings{StrataKV: value, Parallel: 4, CtxSize: 32768})
		f.Layout = "gpu:1"
		s, err := f.Settings()
		if err != nil || s.StrataKV != value || s.Parallel != 4 || s.CtxSize != 32768 || s.Layout != "gpu:1" {
			t.Fatalf("cache %q roundtrip: %+v, %v", value, s, err)
		}
		f.StrataKV = ""
		s, err = f.Settings()
		if err != nil || s.StrataKV != "" {
			t.Fatalf("cache %q reset: %+v, %v", value, s, err)
		}
	}
}
