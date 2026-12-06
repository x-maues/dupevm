package stats

import (
	"math"
	"testing"
)

func TestWilson(t *testing.T) {
	// reference values, worked out separately from the Wilson formula
	cases := []struct {
		k, n   int
		lo, hi float64
	}{
		{0, 20, 0, 0.1611},
		{20, 20, 0.8389, 1},
		{4, 50, 0.0315, 0.1884},
		{19, 20, 0.7639, 0.9911},
		{1, 8, 0.0224, 0.4709},
	}
	for _, c := range cases {
		lo, hi := Wilson(c.k, c.n)
		if math.Abs(lo-c.lo) > 0.0005 || math.Abs(hi-c.hi) > 0.0005 {
			t.Errorf("Wilson(%d, %d) = [%.4f, %.4f], want [%.4f, %.4f]", c.k, c.n, lo, hi, c.lo, c.hi)
		}
	}
	if lo, hi := Wilson(0, 0); lo != 0 || hi != 1 {
		t.Errorf("Wilson(0, 0) = [%v, %v], want [0, 1]", lo, hi)
	}
}

func TestOverlap(t *testing.T) {
	if !Overlap(0.1, 0.3, 0.25, 0.5) || Overlap(0.1, 0.2, 0.3, 0.4) {
		t.Error("overlap is wrong")
	}
}
