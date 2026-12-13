package paper

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"engine/market"
)

var costs = Costs{Taker: 0.0005, Maker: 0.0002, Slip: 0.0002, LatencyMs: 500}

func tick(at int64, price, hi, lo float64, bar int64) market.Tick {
	return market.Tick{Sym: "ETHUSDT", At: at, Price: price, High: hi, Low: lo, BarOpen: bar}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func openLong(t *testing.T) *Account {
	t.Helper()
	a := New(100)
	a.Place(Order{Sym: "ETHUSDT", Side: "long", Qty: 0.01, Stop: 990, Take: 1020, HoldMs: 3_600_000, At: 1000}, 1000, costs)
	if f := a.OnTick(tick(1200, 1000, 1001, 999, 0), costs); len(f) != 0 {
		t.Fatal("filled before the latency", f)
	}
	f := a.OnTick(tick(1600, 1001, 1001, 999, 0), costs)
	if len(f) != 1 || f[0].Kind != "open" {
		t.Fatal(f)
	}
	p := a.Positions[0]
	if !approx(p.Entry, 1001*1.0002) || !approx(p.Fees, p.Entry*0.01*0.0005) || p.Deadline != 1600+3_600_000 {
		t.Fatalf("entry %+v", p)
	}
	return a
}

func TestEntryLatencySlipFee(t *testing.T) { openLong(t) }

func TestStopOnAWickBetweenUpdates(t *testing.T) {
	a := openLong(t)
	// the price is back above the stop, but the bar's low went through it since the last update
	f := a.OnTick(tick(2000, 995, 1001, 989, 0), costs)
	if len(f) != 1 || f[0].Trade.Why != "stop" {
		t.Fatal(f)
	}
	tr := f[0].Trade
	if !approx(tr.Exit, 990*(1-0.0002)) {
		t.Fatalf("a wick fills at the stop less the slippage, got %v", tr.Exit)
	}
	want := (tr.Exit-tr.Entry)*0.01 - (tr.Entry*0.01*0.0005 + tr.Exit*0.01*0.0005)
	if !approx(tr.PnL, want) || tr.R >= -1 {
		t.Fatalf("pnl %v want %v, R %v", tr.PnL, want, tr.R)
	}
	if !approx(a.Equity(), 100+tr.PnL) || len(a.Positions) != 0 {
		t.Fatal("equity", a.Equity())
	}
}

func TestGapThroughTheStopFillsAtThePrice(t *testing.T) {
	a := openLong(t)
	f := a.OnTick(tick(2000, 980, 1001, 980, 0), costs)
	if len(f) != 1 || !approx(f[0].Trade.Exit, 980*(1-0.0002)) {
		t.Fatal(f)
	}
}

func TestTakeIsAMakerLimit(t *testing.T) {
	a := openLong(t)
	if f := a.OnTick(tick(2000, 1020, 1020, 999, 0), costs); len(f) != 0 {
		t.Fatal("touching the take is not a fill", f)
	}
	f := a.OnTick(tick(2100, 1020.5, 1020.5, 999, 0), costs)
	if len(f) != 1 || f[0].Trade.Why != "take" || f[0].Trade.Exit != 1020 {
		t.Fatal(f)
	}
	tr := f[0].Trade
	if !approx(tr.Fees, tr.Entry*0.01*0.0005+1020*0.01*0.0002) {
		t.Fatal("fees", tr.Fees)
	}
}

func TestTimeStopAndNewBar(t *testing.T) {
	a := openLong(t)
	// a new bar: its extremes came after the previous update (within stop/take: nothing)
	if f := a.OnTick(tick(3000, 1005, 1010, 995, 60_000), costs); len(f) != 0 {
		t.Fatal(f)
	}
	f := a.OnTick(tick(1600+3_600_000, 1004, 1010, 995, 60_000), costs)
	if len(f) != 1 || f[0].Trade.Why != "time" || !approx(f[0].Trade.Exit, 1004*(1-0.0002)) {
		t.Fatal(f)
	}
}

func TestSkipWhenThePriceRanAway(t *testing.T) {
	a := New(100)
	a.Place(Order{Sym: "ETHUSDT", Side: "short", Qty: 1, Stop: 1010, Take: 990, At: 0}, 1000, costs)
	f := a.OnTick(tick(600, 1011, 1011, 1000, 0), costs)
	if len(f) != 1 || f[0].Kind != "skip" || len(a.Pending) != 0 || len(a.Positions) != 0 {
		t.Fatal(f)
	}
	a.Place(Order{Sym: "ETHUSDT", Side: "short", Qty: 1, Stop: 1010, Take: 990, At: 0, ExpireMs: 1000}, 1000, costs)
	if f := a.OnTick(tick(5000, 1000, 1000, 1000, 0), costs); len(f) != 1 || !strings.Contains(f[0].Detail, "expired") {
		t.Fatal(f)
	}
}

func TestShortFundingAndPersistence(t *testing.T) {
	a := New(100)
	a.Place(Order{Sym: "ETHUSDT", Side: "short", Qty: 0.1, Stop: 1100, Take: 900, At: 0}, 1000, costs)
	a.OnTick(tick(600, 1000, 1000, 1000, 0), costs)
	paid := a.ApplyFunding(10_000, map[string]market.Premium{"ETHUSDT": {Mark: 1000, Rate: 0.0001}})
	if !approx(paid, 0.01) { // a short receives a positive rate: 0.1 x 1000 x 0.0001
		t.Fatal(paid)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var b Account
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	b.Fix()
	f := b.CloseAll(20_000, "flatten", costs)
	if len(f) != 1 || len(b.Positions) != 0 {
		t.Fatal(f)
	}
	if !approx(f[0].Trade.Funding, 0.01) {
		t.Fatal("funding travels with the position", f[0].Trade)
	}
	s := b.Stats(0)
	if s.N != 1 || !approx(s.Funding, 0.01) {
		t.Fatalf("%+v", s)
	}
}

func TestSize(t *testing.T) {
	r := market.Rules{Step: 0.001, MinQty: 0.001, MinNotional: 20}
	q, err := Size(12, 3000, r, 100)
	if err != nil || !approx(q, 0.007) { // 12 USDT is under the 20 USDT minimum: one step above it
		t.Fatal(q, err)
	}
	q, err = Size(50, 3000, r, 100)
	if err != nil || !approx(q, 0.016) {
		t.Fatal(q, err)
	}
	if _, err := Size(12, 3000, r, 15); err == nil {
		t.Fatal("the minimum above the cap must be an error")
	}
}

func TestDrawdownAndDaily(t *testing.T) {
	a := openLong(t)
	a.OnTick(tick(2000, 980, 1001, 980, 0), costs)
	if a.MaxDD <= 0 || len(a.Daily) != 1 {
		t.Fatal(a.MaxDD, a.Daily)
	}
}
