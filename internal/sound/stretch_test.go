package sound

import (
	"math"
	"testing"
)

func tone(seconds, hz float64) []int16 {
	out := make([]int16, int(seconds*Rate))
	for i := range out {
		out[i] = int16(12000 * math.Sin(2*math.Pi*hz*float64(i)/Rate))
	}
	return out
}

// crossings counts how often a wave starts anew.
func crossings(s []int16) int {
	n := 0
	for i := 1; i < len(s); i++ {
		if s[i-1] < 0 && s[i] >= 0 {
			n++
		}
	}
	return n
}

func stretched(in []int16, speed func(i int) float64) []int16 {
	var s Stretch
	var out []int16
	for i := 0; i < len(in); i += ChunkBytes / 2 {
		out = append(out, s.Add(in[i:min(len(in), i+ChunkBytes/2)], speed(i))...)
	}
	return append(out, s.Flush()...)
}

func TestStretchIsFasterAtTheSamePitch(t *testing.T) {
	in := tone(4, 180)
	out := stretched(in, func(int) float64 { return 1.5 })
	if got := float64(len(in)) / float64(len(out)); got < 1.45 || got > 1.55 {
		t.Fatalf("%.2fx as fast", got)
	}
	if hz := float64(crossings(out)) * Rate / float64(len(out)); hz < 176 || hz > 184 {
		t.Fatalf("180 Hz became %.0f Hz", hz)
	}
	for i := 1; i < len(out); i++ {
		if d := int(out[i]) - int(out[i-1]); d > 1500 || d < -1500 {
			t.Fatalf("a click of %d at sample %d", d, i)
		}
	}
}

func TestStretchAtNormalSpeedChangesNothing(t *testing.T) {
	in := tone(1, 180)
	out := stretched(in, func(int) float64 { return 1 })
	if len(out) != len(in) {
		t.Fatalf("%d samples became %d", len(in), len(out))
	}
	for i := range in {
		if in[i] != out[i] {
			t.Fatalf("sample %d differs", i)
		}
	}
}

func TestStretchChangesSpeedWithoutAClick(t *testing.T) {
	out := stretched(tone(4, 180), func(i int) float64 { return 1 + 0.5*float64(i/Rate%2) })
	for i := 1; i < len(out); i++ {
		if d := int(out[i]) - int(out[i-1]); d > 1500 || d < -1500 {
			t.Fatalf("a click of %d at sample %d", d, i)
		}
	}
}
