package api

import "testing"

func TestWeightsFit(t *testing.T) {
	const gib = int64(1) << 30
	vram, ram := 44*gib, 62*gib
	for _, c := range []struct {
		name      string
		gpu, host int64
		want      Fit
	}{
		// unsloth/Qwen4-35B-A3B-GGUF Q8_0: 35.6 GiB on the GPUs, and a
		// 20.3 GiB per-layer table in the second shard.
		{"table in RAM", 36 * gib, 20 * gib, FitGPU},
		{"table over half the RAM", 36 * gib, 40 * gib, FitNo},
		{"weights over VRAM", 50 * gib, 2 * gib, FitSplit},
		{"too large", 80 * gib, 2 * gib, FitNo},
	} {
		if got := weightsFit(c.gpu, c.host, vram, ram); got != c.want {
			t.Errorf("%s: weightsFit = %s, want %s", c.name, got, c.want)
		}
	}
}
