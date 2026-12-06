// Package stats has the small amount of statistics dupe needs to report
// failure rates honestly.
package stats

import "math"

// Wilson returns the 95% Wilson score interval for k successes in n trials.
// Unlike the textbook p ± 1.96·sqrt(p(1-p)/n), it behaves at 0/n and n/n:
// 0 failures in 20 runs gives [0, 16%], not [0, 0].
func Wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return 0, 1
	}
	const z = 1.959964
	p := float64(k) / float64(n)
	nf := float64(n)
	denom := 1 + z*z/nf
	center := (p + z*z/(2*nf)) / denom
	half := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / denom
	return math.Max(0, center-half), math.Min(1, center+half)
}

// Overlap reports whether two intervals share any point.
func Overlap(lo1, hi1, lo2, hi2 float64) bool {
	return lo1 <= hi2 && lo2 <= hi1
}
