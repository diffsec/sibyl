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
	choices := []struct {
		size    int
		dynamic bool
		form    string
	}{{0, false, ""}, {2048, false, "2048"}, {4096, false, "4096"}, {0, true, "dynamic"}}
	for _, tc := range choices {
		f := FromSettings(models.Settings{StrataPrefill: tc.size, StrataDynamicPrefill: tc.dynamic, StrataKV: "int8", Parallel: 2, CtxSize: 32768})
		if f.StrataPrefill != tc.form {
			t.Fatalf("prefill %q form = %q", tc.form, f.StrataPrefill)
		}
		s, err := f.Settings()
		if err != nil || s.StrataPrefill != tc.size || s.StrataDynamicPrefill != tc.dynamic || s.StrataKV != "int8" || s.Parallel != 2 || s.CtxSize != 32768 {
			t.Fatalf("prefill %q roundtrip: %+v, %v", tc.form, s, err)
		}
		for _, next := range choices {
			edited := FromSettings(s)
			edited.StrataPrefill = next.form
			got, err := edited.Settings()
			if err != nil || got.StrataPrefill != next.size || got.StrataDynamicPrefill != next.dynamic || got.StrataKV != "int8" || got.Parallel != 2 || got.CtxSize != 32768 || FromSettings(got).StrataPrefill != next.form {
				t.Fatalf("prefill %q to %q: %+v, %v", tc.form, next.form, got, err)
			}
		}
	}
	for _, invalid := range []string{"automatic", "2048.5", "999999999999999999999999999999"} {
		if _, err := (Form{StrataPrefill: invalid}).Settings(); err == nil {
			t.Fatalf("accepted invalid prefill chunk %q", invalid)
		}
	}
}
