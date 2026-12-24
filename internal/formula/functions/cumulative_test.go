package functions

import (
	"math"
	"testing"
)

// 只加總平均值附近的項，結果必須和逐項加總完全相同。
func TestCumulativeMatchesFullSum(t *testing.T) {
	for _, mean := range []float64{0.5, 5, 1600, 2500, 40000} {
		pmf := func(i float64) float64 {
			lg, _ := math.Lgamma(i + 1)
			return math.Exp(i*math.Log(mean) - mean - lg)
		}
		for _, k := range []float64{0, math.Floor(mean / 2), math.Floor(mean), math.Floor(mean + 3*math.Sqrt(mean)), mean*2 + 5000} {
			k = math.Floor(k)
			want := 0.0
			for i := 0.0; i <= k; i++ {
				want += pmf(i)
			}
			if got := cumulative(k, mean, pmf); got.Num != math.Min(want, 1) {
				t.Errorf("mean=%v k=%v: got %v, want %v", mean, k, got, want)
			}
		}
	}
}
