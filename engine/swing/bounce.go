package swing

import "math"

// Signal is a decision at the close of a bar.
type Signal struct {
	Side    string // "long" | "short"
	Entry   float64
	Stop    float64
	Target  float64
	Level   float64
	Touches int
	RR      float64
	ATR     float64
	Kind    string // "" (4h), "breakout", "fakeout"
}

// BounceParams are swingbot.config.Params (4h zones; mode bounce or breakout).
type BounceParams struct {
	Mode         string // bounce | breakout
	TrendBars    int    // SMA filter length in bars, 0 = off
	PivotK       int
	StopATR      float64
	RRMin        float64
	ZoneATR      float64
	TestATR      float64
	MinTouches   int
	MaxHoldBars  int
	LookbackBars int
	ATRLen       int
}

// LiveBounce is data/params.json of the Python bot (the parameters it traded with).
func LiveBounce() BounceParams {
	return BounceParams{Mode: "bounce", TrendBars: 300, PivotK: 3, StopATR: 0.75, RRMin: 1.5, ZoneATR: 0.5,
		TestATR: 0.25, MinTouches: 2, MaxHoldBars: 42, LookbackBars: 540, ATRLen: 14}
}

// Window is how many closed bars a decision reads (the live runner fetched lookback_bars + 50).
func (p BounceParams) Window() int { return p.LookbackBars + 50 }

// BounceSignal decides at the close of the last bar of b (strategy.signal_at on a prepared frame).
func BounceSignal(b Bars, p BounceParams) *Signal {
	t := b.Len() - 1
	if t < 1 {
		return nil
	}
	atr := ATR(b.High, b.Low, b.Close, p.ATRLen)
	a := atr[t]
	if !finite(a) || a <= 0 {
		return nil
	}
	allowLong, allowShort := true, true
	if p.TrendBars > 0 {
		if t+1 < p.TrendBars {
			return nil
		}
		sma := sum(b.Close[t+1-p.TrendBars:t+1]) / float64(p.TrendBars)
		allowLong, allowShort = b.Close[t] > sma, b.Close[t] < sma
	}
	ph, pl := Pivots(b.High, b.Low, p.PivotK)
	zones := usable(ZonesAt(t, b.High, b.Low, ph, pl, p.PivotK, p.LookbackBars, p.ZoneATR*a), p.MinTouches)
	if p.Mode == "breakout" {
		return breakout4h(b, t, p, a, zones, allowLong, allowShort)
	}
	return bounce4h(b, t, p, a, zones, allowLong, allowShort)
}

func bounce4h(b Bars, t int, p BounceParams, a float64, zones []Zone, allowLong, allowShort bool) *Signal {
	o, h, l, c := b.Open[t], b.High[t], b.Low[t], b.Close[t]
	var sup, res *Zone
	for i := range zones {
		z := &zones[i]
		if z.Price < c && (sup == nil || z.Price > sup.Price) {
			sup = z
		}
		if z.Price > c && (res == nil || z.Price < res.Price) {
			res = z
		}
	}
	if sup == nil || res == nil {
		return nil
	}
	if allowLong && l <= sup.Price+p.TestATR*a && c > o {
		stop := sup.Price - p.StopATR*a
		target := res.Price - p.TestATR*a
		rr := (target - c) / (c - stop)
		if target > c && rr >= p.RRMin {
			return &Signal{Side: "long", Entry: c, Stop: stop, Target: target, Level: sup.Price, Touches: sup.Touches,
				RR: rr, ATR: a}
		}
	}
	if allowShort && h >= res.Price-p.TestATR*a && c < o {
		stop := res.Price + p.StopATR*a
		target := sup.Price + p.TestATR*a
		rr := (c - target) / (stop - c)
		if target < c && rr >= p.RRMin {
			return &Signal{Side: "short", Entry: c, Stop: stop, Target: target, Level: res.Price, Touches: res.Touches,
				RR: rr, ATR: a}
		}
	}
	return nil
}

func breakout4h(b Bars, t int, p BounceParams, a float64, zones []Zone, allowLong, allowShort bool) *Signal {
	o, c, prev := b.Open[t], b.Close[t], b.Close[t-1]
	var up, down *Zone
	for i := range zones {
		z := &zones[i]
		if prev <= z.Price && c-z.Price >= p.TestATR*a && (up == nil || z.Price > up.Price) {
			up = z
		}
		if prev >= z.Price && z.Price-c >= p.TestATR*a && (down == nil || z.Price < down.Price) {
			down = z
		}
	}
	if allowLong && up != nil && c > o {
		stop := up.Price - p.StopATR*a
		return &Signal{Side: "long", Entry: c, Stop: stop, Target: c + p.RRMin*(c-stop), Level: up.Price,
			Touches: up.Touches, RR: p.RRMin, ATR: a}
	}
	if allowShort && down != nil && c < o {
		stop := down.Price + p.StopATR*a
		return &Signal{Side: "short", Entry: c, Stop: stop, Target: c - p.RRMin*(stop-c), Level: down.Price,
			Touches: down.Touches, RR: p.RRMin, ATR: a}
	}
	return nil
}

func sum(x []float64) float64 {
	s := 0.0
	for _, v := range x {
		s += v
	}
	return s
}

// Rolling4h is swingbot.data.with_rolling_candle: closed aligned bars that end before the trailing window, plus one
// bar built from the last n closed small bars (so a 4h decision can be taken every few minutes).
func Rolling4h(hist, small Bars, n int) (Bars, bool) {
	if small.Len() < n || n <= 0 {
		return Bars{}, false
	}
	w := small.Tail(n)
	start := w.OpenTime[0]
	hi, lo, vol := math.Inf(-1), math.Inf(1), 0.0
	for i := 0; i < n; i++ {
		hi = math.Max(hi, w.High[i])
		lo = math.Min(lo, w.Low[i])
		vol += w.Volume[i]
	}
	var out Bars
	for i := 0; i < hist.Len(); i++ {
		if hist.CloseTime[i] < start {
			out.OpenTime = append(out.OpenTime, hist.OpenTime[i])
			out.CloseTime = append(out.CloseTime, hist.CloseTime[i])
			out.Open = append(out.Open, hist.Open[i])
			out.High = append(out.High, hist.High[i])
			out.Low = append(out.Low, hist.Low[i])
			out.Close = append(out.Close, hist.Close[i])
			out.Volume = append(out.Volume, hist.Volume[i])
		}
	}
	out.OpenTime = append(out.OpenTime, start)
	out.CloseTime = append(out.CloseTime, w.CloseTime[n-1])
	out.Open = append(out.Open, w.Open[0])
	out.High = append(out.High, hi)
	out.Low = append(out.Low, lo)
	out.Close = append(out.Close, w.Close[n-1])
	out.Volume = append(out.Volume, vol)
	return out, true
}
