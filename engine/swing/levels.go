// Package swing is the decision logic of SwingBot (Engine/Trading_Bot/swingbot) in Go: support/resistance zones
// from confirmed pivots, the 4h bounce/breakout signal (strategy.py) and the 1h level break vs fake-out (flow.py).
// Pure functions of closed bars: no network, no clock. testdata/reference.json holds the Python signals bar by bar.
package swing

import (
	"math"
	"sort"
)

// Bars are closed candles, oldest first. TakerBuy may be nil (4h frames of the bounce do not need it).
type Bars struct {
	OpenTime, CloseTime    []int64
	Open, High, Low, Close []float64
	Volume, TakerBuy       []float64
}

func (b Bars) Len() int { return len(b.Close) }

// Tail is the last n bars (all of them when n >= Len).
func (b Bars) Tail(n int) Bars {
	if n >= b.Len() || n < 0 {
		return b
	}
	s := b.Len() - n
	cut := func(x []float64) []float64 {
		if x == nil {
			return nil
		}
		return x[s:]
	}
	return Bars{OpenTime: b.OpenTime[s:], CloseTime: b.CloseTime[s:], Open: cut(b.Open), High: cut(b.High),
		Low: cut(b.Low), Close: cut(b.Close), Volume: cut(b.Volume), TakerBuy: cut(b.TakerBuy)}
}

// Zone is a cluster of pivot prices.
type Zone struct {
	Price   float64
	Touches int
	Lo, Hi  float64
}

// ATR is Wilder's ATR; the value at i uses bars <= i only (NaN before the first n bars).
func ATR(high, low, close []float64, n int) []float64 {
	out := make([]float64, len(close))
	for i := range out {
		out[i] = math.NaN()
	}
	if len(close) < n || n <= 0 {
		return out
	}
	tr := make([]float64, len(close))
	for i := range close {
		prev := close[0]
		if i > 0 {
			prev = close[i-1]
		}
		tr[i] = math.Max(high[i]-low[i], math.Max(math.Abs(high[i]-prev), math.Abs(low[i]-prev)))
	}
	out[n-1] = npSum(tr[:n]) / float64(n)
	for i := n; i < len(tr); i++ {
		out[i] = (out[i-1]*float64(n-1) + tr[i]) / float64(n)
	}
	return out
}

// Pivots marks pivot highs / lows at i, judged on bars i-k..i+k (the first extreme of the window must sit at i).
// A pivot at i is only known at bar i+k.
func Pivots(high, low []float64, k int) (ph, pl []bool) {
	n := len(high)
	ph, pl = make([]bool, n), make([]bool, n)
	for i := k; i < n-k; i++ {
		hi, lo := i-k, i-k
		for j := i - k; j <= i+k; j++ {
			if high[j] > high[hi] {
				hi = j
			}
			if low[j] < low[lo] {
				lo = j
			}
		}
		ph[i], pl[i] = hi == i, lo == i
	}
	return ph, pl
}

// Cluster merges sorted pivot prices into zones while neighbours are within tol.
func Cluster(prices []float64, tol float64) []Zone {
	if len(prices) == 0 || !(tol > 0) {
		return nil
	}
	p := append([]float64(nil), prices...)
	sort.Float64s(p)
	var zones []Zone
	group := []float64{p[0]}
	flush := func() {
		zones = append(zones, Zone{Price: npSum(group) / float64(len(group)), Touches: len(group), Lo: group[0],
			Hi: group[len(group)-1]})
	}
	for _, x := range p[1:] {
		if x-group[len(group)-1] <= tol {
			group = append(group, x)
		} else {
			flush()
			group = []float64{x}
		}
	}
	flush()
	return zones
}

// ZonesAt are the zones visible at the close of bar t: pivots in [t-lookback, t-k].
func ZonesAt(t int, high, low []float64, ph, pl []bool, k, lookback int, tol float64) []Zone {
	start := max(0, t-lookback)
	end := t - k + 1
	if end <= start {
		return nil
	}
	var prices []float64
	for i := start; i < end; i++ {
		if ph[i] {
			prices = append(prices, high[i])
		}
	}
	for i := start; i < end; i++ {
		if pl[i] {
			prices = append(prices, low[i])
		}
	}
	return Cluster(prices, tol)
}

func usable(zones []Zone, minTouches int) []Zone {
	out := zones[:0:0]
	for _, z := range zones {
		if z.Touches >= minTouches {
			out = append(out, z)
		}
	}
	return out
}

// npSum adds like numpy's add.reduce (the first item, then the pairwise sum of the rest), so zone prices and ATR
// match the Python reference bit for bit in the common case.
func npSum(a []float64) float64 {
	if len(a) == 0 {
		return 0
	}
	return a[0] + pairwise(a[1:])
}

func pairwise(a []float64) float64 {
	n := len(a)
	switch {
	case n < 8:
		s := 0.0
		for _, x := range a {
			s += x
		}
		return s
	case n <= 128:
		var r [8]float64
		copy(r[:], a[:8])
		i := 8
		for ; i < n-(n%8); i += 8 {
			for j := 0; j < 8; j++ {
				r[j] += a[i+j]
			}
		}
		s := (r[0] + r[1]) + (r[2] + r[3]) + ((r[4] + r[5]) + (r[6] + r[7]))
		for ; i < n; i++ {
			s += a[i]
		}
		return s
	default:
		m := n / 2
		m -= m % 8
		return pairwise(a[:m]) + pairwise(a[m:])
	}
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }
