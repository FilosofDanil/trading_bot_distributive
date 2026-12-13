package swing

import (
	"encoding/csv"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// The reference signals come from the Python bot (testdata/reference.py): every 4h decision over the last 400 bars
// and every 1h decision over the last 3000 bars of three symbols, frames cut the way the live runner cut them.

type refSignal struct {
	CloseTime int64   `json:"close_time"`
	Side      string  `json:"side"`
	Entry     float64 `json:"entry"`
	Stop      float64 `json:"stop"`
	Target    float64 `json:"target"`
	Level     float64 `json:"level"`
	Touches   int     `json:"touches"`
	RR        float64 `json:"rr"`
	ATR       float64 `json:"atr"`
	Kind      string  `json:"kind"`
}

type refCase struct {
	Name      string         `json:"name"`
	Kind      string         `json:"kind"`
	Symbol    string         `json:"symbol"`
	Params    map[string]any `json:"params"`
	Evaluated int            `json:"evaluated"`
	Signals   []refSignal    `json:"signals"`
}

func loadBars(t *testing.T, name string) Bars {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	var b Bars
	num := func(r []string, k string) float64 {
		i, ok := col[k]
		if !ok {
			return 0
		}
		v, err := strconv.ParseFloat(r[i], 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	_, hasTB := col["taker_buy"]
	for _, r := range rows[1:] {
		b.OpenTime = append(b.OpenTime, int64(num(r, "open_time")))
		b.CloseTime = append(b.CloseTime, int64(num(r, "close_time")))
		b.Open = append(b.Open, num(r, "open"))
		b.High = append(b.High, num(r, "high"))
		b.Low = append(b.Low, num(r, "low"))
		b.Close = append(b.Close, num(r, "close"))
		b.Volume = append(b.Volume, num(r, "volume"))
		if hasTB {
			b.TakerBuy = append(b.TakerBuy, num(r, "taker_buy"))
		}
	}
	return b
}

func slice(b Bars, from, to int) Bars {
	cut := func(x []float64) []float64 {
		if x == nil {
			return nil
		}
		return x[from:to]
	}
	return Bars{OpenTime: b.OpenTime[from:to], CloseTime: b.CloseTime[from:to], Open: cut(b.Open), High: cut(b.High),
		Low: cut(b.Low), Close: cut(b.Close), Volume: cut(b.Volume), TakerBuy: cut(b.TakerBuy)}
}

func pf(m map[string]any, k string) float64 { return m[k].(float64) }
func pi(m map[string]any, k string) int     { return int(m[k].(float64)) }

func bounceParams(m map[string]any) BounceParams {
	return BounceParams{Mode: m["mode"].(string), TrendBars: pi(m, "trend_bars"), PivotK: pi(m, "pivot_k"),
		StopATR: pf(m, "stop_atr"), RRMin: pf(m, "rr_min"), ZoneATR: pf(m, "zone_atr"), TestATR: pf(m, "test_atr"),
		MinTouches: pi(m, "min_touches"), MaxHoldBars: pi(m, "max_hold_bars"), LookbackBars: pi(m, "lookback_bars"),
		ATRLen: pi(m, "atr_len")}
}

func flowParams(m map[string]any) FlowParams {
	return FlowParams{Setups: m["setups"].(string), PivotK: pi(m, "pivot_k"), ZoneATR: pf(m, "zone_atr"),
		MinTouches: pi(m, "min_touches"), LookbackBars: pi(m, "lookback_bars"), ATRLen: pi(m, "atr_len"),
		BreakATR: pf(m, "break_atr"), AccBars: pi(m, "acc_bars"), AccATR: pf(m, "acc_atr"), AccTests: pi(m, "acc_tests"),
		VolK: pf(m, "vol_k"), DeltaMin: pf(m, "delta_min"), LiqTouches: pi(m, "liq_touches"), ExpandK: pf(m, "expand_k"),
		StopATR: pf(m, "stop_atr"), PokeATR: pf(m, "poke_atr"), ApproachBars: pi(m, "approach_bars"),
		ApproachATR: pf(m, "approach_atr"), WeakK: pf(m, "weak_k"), WeakDelta: pf(m, "weak_delta"),
		FakeStopATR: pf(m, "fake_stop_atr"), RR: pf(m, "rr"), MaxHoldBars: pi(m, "max_hold_bars"),
		VolWindow: pi(m, "vol_window")}
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

func sameSignal(t *testing.T, where string, got *Signal, want refSignal) {
	t.Helper()
	if got.Side != want.Side || got.Touches != want.Touches || got.Kind != want.Kind || !near(got.Entry, want.Entry) ||
		!near(got.Stop, want.Stop) || !near(got.Target, want.Target) || !near(got.Level, want.Level) ||
		!near(got.RR, want.RR) || !near(got.ATR, want.ATR) {
		t.Errorf("%s: got %+v, want %+v", where, *got, want)
	}
}

func TestParityWithPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ref struct{ Cases []refCase }
	if err := json.Unmarshal(raw, &ref); err != nil {
		t.Fatal(err)
	}
	bars := map[string]Bars{}
	get := func(name string) Bars {
		if b, ok := bars[name]; ok {
			return b
		}
		bars[name] = loadBars(t, name)
		return bars[name]
	}
	total := 0
	for _, c := range ref.Cases {
		want := map[int64]refSignal{}
		for _, s := range c.Signals {
			want[s.CloseTime] = s
		}
		got := 0
		switch c.Kind {
		case "bounce":
			p := bounceParams(c.Params)
			h4 := get(c.Symbol + "_4h.csv")
			for tt := h4.Len() - c.Evaluated; tt < h4.Len(); tt++ {
				s := BounceSignal(slice(h4, max(0, tt-p.Window()+1), tt+1), p)
				ct := h4.CloseTime[tt]
				w, ok := want[ct]
				switch {
				case s == nil && ok:
					t.Errorf("%s %s @%d: no signal, Python had %+v", c.Name, c.Symbol, ct, w)
				case s != nil && !ok:
					t.Errorf("%s %s @%d: signal %+v, Python had none", c.Name, c.Symbol, ct, *s)
				case s != nil:
					got++
					sameSignal(t, c.Name+" "+c.Symbol, s, w)
				}
			}
		case "flow":
			p := flowParams(c.Params)
			h1, h4 := get(c.Symbol+"_1h.csv"), get(c.Symbol+"_4h.csv")
			for j := h1.Len() - c.Evaluated; j < h1.Len(); j++ {
				f1 := slice(h1, j-p.Window1h()+1, j+1)
				ct := h1.CloseTime[j]
				n4 := 0
				for n4 < h4.Len() && h4.CloseTime[n4] <= ct {
					n4++
				}
				f4 := slice(h4, max(0, n4-p.Window4h()), n4)
				s := FlowSignal(f1, f4, p)
				w, ok := want[ct]
				switch {
				case s == nil && ok:
					t.Errorf("%s %s @%d: no signal, Python had %+v", c.Name, c.Symbol, ct, w)
				case s != nil && !ok:
					t.Errorf("%s %s @%d: signal %+v, Python had none", c.Name, c.Symbol, ct, *s)
				case s != nil:
					got++
					sameSignal(t, c.Name+" "+c.Symbol, s, w)
				}
			}
		}
		total += got
		if got != len(c.Signals) {
			t.Errorf("%s %s: %d signals, Python %d", c.Name, c.Symbol, got, len(c.Signals))
		}
	}
	if total < 200 {
		t.Fatalf("only %d signals compared", total)
	}
	t.Logf("%d cases, %d signals identical to Python", len(ref.Cases), total)
}

func TestRolling4h(t *testing.T) {
	hist := Bars{OpenTime: []int64{0, 4}, CloseTime: []int64{3, 7}, Open: []float64{1, 2}, High: []float64{2, 3},
		Low: []float64{0.5, 1.5}, Close: []float64{2, 2.5}, Volume: []float64{10, 20}}
	small := Bars{OpenTime: []int64{5, 6, 7}, CloseTime: []int64{5, 6, 7}, Open: []float64{2.4, 2.6, 2.7},
		High: []float64{2.7, 2.9, 2.8}, Low: []float64{2.3, 2.5, 2.6}, Close: []float64{2.6, 2.7, 2.65},
		Volume: []float64{1, 2, 3}}
	b, ok := Rolling4h(hist, small, 3)
	if !ok || b.Len() != 2 || b.Open[1] != 2.4 || b.High[1] != 2.9 || b.Low[1] != 2.3 || b.Close[1] != 2.65 ||
		b.Volume[1] != 6 || b.CloseTime[1] != 7 {
		t.Fatalf("rolling: %+v", b)
	}
	if _, ok := Rolling4h(hist, small, 4); ok {
		t.Fatal("too few small bars must give no frame")
	}
}
