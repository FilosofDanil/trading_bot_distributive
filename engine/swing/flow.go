package swing

import (
	"math"
	"sort"
)

// FlowParams are swingbot.config.FlowParams: 4h levels, decisions at the close of 1h bars.
type FlowParams struct {
	Setups       string // breakout | fakeout | both
	PivotK       int
	ZoneATR      float64
	MinTouches   int
	LookbackBars int
	ATRLen       int
	BreakATR     float64
	AccBars      int
	AccATR       float64
	AccTests     int
	VolK         float64
	DeltaMin     float64
	LiqTouches   int
	ExpandK      float64
	StopATR      float64
	PokeATR      float64
	ApproachBars int
	ApproachATR  float64
	WeakK        float64
	WeakDelta    float64
	FakeStopATR  float64
	RR           float64
	MaxHoldBars  int
	VolWindow    int
}

// DefaultFlow is the FlowParams class default.
func DefaultFlow() FlowParams {
	return FlowParams{Setups: "both", PivotK: 6, ZoneATR: 0.5, MinTouches: 2, LookbackBars: 540, ATRLen: 14,
		BreakATR: 0.15, AccBars: 12, AccATR: 1.0, AccTests: 2, VolK: 1.5, DeltaMin: 0.05, LiqTouches: 3, ExpandK: 2.0,
		StopATR: 0.75, PokeATR: 0.05, ApproachBars: 6, ApproachATR: 1.5, WeakK: 1.0, WeakDelta: 0.1, FakeStopATR: 0.25,
		RR: 2.0, MaxHoldBars: 168, VolWindow: 168}
}

// LiveFlow is load_flow_params() of the Python bot (what its breakout scan traded).
func LiveFlow() FlowParams {
	p := DefaultFlow()
	p.Setups, p.VolK, p.RR, p.PivotK = "breakout", 2.0, 2.0, 3
	return p
}

// Window1h / Window4h are the closed bars a decision reads (as the live runner fetched them).
func (p FlowParams) Window1h() int { return p.VolWindow + 2*p.AccBars + 50 }
func (p FlowParams) Window4h() int { return p.LookbackBars + 50 }

// ratioAt is x[i] / (rolling median of the window bars before i, min_periods window/2); NaN when the median is
// missing or not positive (flow._ratio_to_median at one index).
func ratioAt(x []float64, i, window int) float64 {
	if i <= 0 {
		return math.NaN()
	}
	buf := make([]float64, 0, window)
	for _, v := range x[max(0, i-window):i] {
		if !math.IsNaN(v) {
			buf = append(buf, v)
		}
	}
	if len(buf) < max(window/2, 1) {
		return math.NaN()
	}
	sort.Float64s(buf)
	med := buf[len(buf)/2]
	if len(buf)%2 == 0 {
		med = (buf[len(buf)/2-1] + buf[len(buf)/2]) / 2
	}
	if med > 0 {
		return x[i] / med
	}
	return math.NaN()
}

// FlowSignal decides at the close of the last 1h bar of h1; h4 are the closed 4h bars (flow.flow_signal).
func FlowSignal(h1, h4 Bars, p FlowParams) *Signal {
	j := h1.Len() - 1
	if j < max(p.AccBars, p.ApproachBars)+1 {
		return nil
	}
	ct := h1.CloseTime[j]
	i := sort.Search(h4.Len(), func(k int) bool { return h4.CloseTime[k] > ct }) - 1
	if i < 0 {
		return nil
	}
	atr4 := ATR(h4.High, h4.Low, h4.Close, p.ATRLen)
	a := atr4[i]
	vol := h1.Volume
	volr := ratioAt(vol, j, p.VolWindow)
	if !finite(a) || a <= 0 || !finite(volr) {
		return nil
	}
	rng := make([]float64, h1.Len())
	for k := range rng {
		rng[k] = h1.High[k] - h1.Low[k]
	}
	rngr := ratioAt(rng, j, p.VolWindow)
	delta := 0.0
	if vol[j] > 0 && h1.TakerBuy != nil {
		delta = (2*h1.TakerBuy[j] - vol[j]) / vol[j]
	}
	ph, pl := Pivots(h4.High, h4.Low, p.PivotK)
	zones := usable(ZonesAt(i, h4.High, h4.Low, ph, pl, p.PivotK, p.LookbackBars, p.ZoneATR*a), p.MinTouches)
	prev := h1.Close[j-1]
	var above, below *Zone
	for k := range zones {
		z := &zones[k]
		if z.Price > prev && (above == nil || z.Price < above.Price) {
			above = z
		}
		if z.Price < prev && (below == nil || z.Price > below.Price) {
			below = z
		}
	}
	f := flowBar{h1: h1, j: j, a: a, volr: volr, rngr: rngr, delta: delta}
	if above != nil {
		if s := f.atLevel(p, *above, 1); s != nil {
			return s
		}
	}
	if below != nil {
		return f.atLevel(p, *below, -1)
	}
	return nil
}

type flowBar struct {
	h1                Bars
	j                 int
	a                 float64
	volr, rngr, delta float64
}

// atLevel: d = +1 level above price (resistance), d = -1 level below (support).
func (f flowBar) atLevel(p FlowParams, z Zone, d float64) *Signal {
	b, j, a := f.h1, f.j, f.a
	lvl, c := z.Price, b.Close[j]
	toward, away := b.High, b.Low
	sideWith, sideAgainst := "long", "short"
	if d < 0 {
		toward, away = b.Low, b.High
		sideWith, sideAgainst = "short", "long"
	}
	if (p.Setups == "breakout" || p.Setups == "both") && d*(c-lvl) >= p.BreakATR*a {
		w0 := j - p.AccBars
		noPrior, coiled, tests := math.Inf(-1), math.Inf(1), 0
		for k := w0; k < j; k++ {
			noPrior = math.Max(noPrior, d*(toward[k]-lvl))
			coiled = math.Min(coiled, d*(away[k]-lvl))
			if d*(toward[k]-lvl) >= -0.3*a {
				tests++
			}
		}
		active := f.volr >= p.VolK && d*f.delta >= p.DeltaMin
		liquidity := z.Touches >= p.LiqTouches || f.rngr >= p.ExpandK
		if noPrior <= 0.25*a && coiled >= -p.AccATR*a && tests >= p.AccTests && active && liquidity {
			stop := lvl - d*p.StopATR*a
			if risk := d * (c - stop); risk > 0 {
				return &Signal{Side: sideWith, Entry: c, Stop: stop, Target: c + d*p.RR*risk, Level: lvl,
					Touches: z.Touches, RR: p.RR, ATR: a, Kind: "breakout"}
			}
		}
	}
	if (p.Setups == "fakeout" || p.Setups == "both") && d*(toward[j]-lvl) >= p.PokeATR*a && d*(c-lvl) < 0 {
		far := math.Inf(1)
		if d < 0 {
			far = math.Inf(-1)
		}
		for k := j - p.ApproachBars; k < j; k++ {
			if d > 0 {
				far = math.Min(far, away[k])
			} else {
				far = math.Max(far, away[k])
			}
		}
		sharp := d*(b.Close[j-1]-far) >= p.ApproachATR*a
		weak := f.volr <= p.WeakK && d*f.delta <= p.WeakDelta
		if sharp && weak {
			stop := toward[j] + d*p.FakeStopATR*a
			if risk := d * (stop - c); risk > 0 {
				return &Signal{Side: sideAgainst, Entry: c, Stop: stop, Target: c - d*p.RR*risk, Level: lvl,
					Touches: z.Touches, RR: p.RR, ATR: a, Kind: "fakeout"}
			}
		}
	}
	return nil
}
