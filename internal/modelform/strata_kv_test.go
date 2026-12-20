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

func TestStrataPrefillSettingsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		size int
		form string
	}{{0, ""}, {2048, "2048"}, {4096, "4096"}} {
		f := FromSettings(models.Settings{StrataPrefill: tc.size, StrataKV: "int8", Parallel: 2, CtxSize: 32768})
		if f.StrataPrefill != tc.form {
			t.Fatalf("prefill %d form = %q", tc.size, f.StrataPrefill)
		}
		s, err := f.Settings()
		if err != nil || s.StrataPrefill != tc.size || s.StrataKV != "int8" || s.Parallel != 2 || s.CtxSize != 32768 {
			t.Fatalf("prefill %d roundtrip: %+v, %v", tc.size, s, err)
		}
		f.StrataPrefill = ""
		s, err = f.Settings()
		if err != nil || s.StrataPrefill != 0 || FromSettings(s).StrataPrefill != "" {
			t.Fatalf("prefill %d reset: %+v, %v", tc.size, s, err)
		}
	}
	for _, invalid := range []string{"automatic", "2048.5", "999999999999999999999999999999"} {
		if _, err := (Form{StrataPrefill: invalid}).Settings(); err == nil {
			t.Fatalf("accepted invalid prefill chunk %q", invalid)
		}
	}
}
