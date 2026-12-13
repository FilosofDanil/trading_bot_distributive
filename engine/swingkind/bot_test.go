package swingkind

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"engine"
	"engine/market"
	"engine/swing"
)

// The first DOGEUSDT signal of the Python reference with the live flow parameters (swing/testdata/reference.json):
// a long breakout at the close of the 1h bar ending 1781200799999.
const (
	sigClose  = int64(1781200799999)
	sigStop   = 0.08423734964505772
	sigTarget = 0.09159530070988457
)

func readCSV(t *testing.T, name string) [][]string {
	f, err := os.Open(filepath.Join("..", "swing", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// fakeREST serves the reference bars as Binance would at sigClose + 10 s.
func fakeREST(t *testing.T) *httptest.Server {
	bars := map[string][][]any{}
	for _, iv := range []string{"1h", "4h"} {
		rows := readCSV(t, "DOGEUSDT_"+iv+".csv")
		col := map[string]int{}
		for i, h := range rows[0] {
			col[h] = i
		}
		for _, r := range rows[1:] {
			ct, _ := strconv.ParseInt(strings.Split(r[col["close_time"]], ".")[0], 10, 64)
			if ct > sigClose+4*3_600_000 { // keep one forming bar after the cut
				break
			}
			tb := "0"
			if i, ok := col["taker_buy"]; ok {
				tb = r[i]
			}
			ot, _ := strconv.ParseInt(strings.Split(r[col["open_time"]], ".")[0], 10, 64)
			bars[iv] = append(bars[iv], []any{ot, r[col["open"]], r[col["high"]], r[col["low"]], r[col["close"]],
				r[col["volume"]], ct, "0", 0, tb})
		}
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fapi/v1/klines":
			b := bars[r.URL.Query().Get("interval")]
			// up to the first bar that is still forming at sigClose + 10 s
			end := 0
			for end < len(b) && b[end][0].(int64) <= sigClose {
				end++
			}
			n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			_ = json.NewEncoder(w).Encode(b[max(0, end-n):end])
		case "/fapi/v1/exchangeInfo":
			_, _ = w.Write([]byte(`{"symbols":[{"symbol":"DOGEUSDT","status":"TRADING","contractType":"PERPETUAL","filters":[
				{"filterType":"LOT_SIZE","stepSize":"1","minQty":"1"},{"filterType":"MIN_NOTIONAL","notional":"5"}]}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-12*math.Max(1, math.Abs(b)) }

func TestDefaultsAreThePythonLiveParams(t *testing.T) {
	v, err := engine.Expand(Bounce().Params, nil, nil)
	if err != nil || bounceParams(v) != swing.LiveBounce() || len(v.List("symbols")) != 12 {
		t.Fatalf("%+v %v", bounceParams(v), err)
	}
	v, err = engine.Expand(Breakout().Params, nil, nil)
	if err != nil || flowParams(v) != swing.LiveFlow() {
		t.Fatalf("%+v %v", flowParams(v), err)
	}
}

func TestBreakoutBotEndToEnd(t *testing.T) {
	srv := fakeREST(t)
	defer srv.Close()
	hub := market.New()
	hub.REST = srv.URL
	now := sigClose + 10_000
	hub.Now = func() time.Time { return time.UnixMilli(now) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	k := Breakout()
	params, err := engine.Expand(k.Params, nil, map[string]string{"symbols": "DOGEUSDT", "notional": "20"})
	if err != nil {
		t.Fatal(err)
	}
	spec := engine.Spec{Name: "sbk", Rev: 3, Kind: k.Name, Mode: engine.Paper, Capital: 100, Notify: "all", Params: params}
	dir := t.TempDir()
	b, err := newBot(flavorFlow, engine.Env{Spec: spec, Dir: dir, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	ivs, keep := b.intervals()
	sub, err := hub.Subscribe(ctx, b.syms, ivs, keep)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if b.rules, err = hub.Rules(ctx); err != nil {
		t.Fatal(err)
	}

	b.decide("DOGEUSDT", now, false)
	a := b.st.Account
	if len(a.Pending) != 1 {
		t.Fatalf("no order; scan %+v", b.st.Scans["DOGEUSDT"])
	}
	o := a.Pending[0]
	if o.Side != "long" || !near(o.Stop, sigStop) || !near(o.Take, sigTarget) || o.Qty != 230 || o.Setup != "breakout" ||
		o.HoldMs != 168*3_600_000 {
		t.Fatalf("order %+v", o)
	}
	b.decide("DOGEUSDT", now+1000, false) // the same setup again: no second order
	if len(a.Pending) != 1 {
		t.Fatal("a symbol with an entry pending must not get another one")
	}

	tk := func(at int64, px, hi, lo float64) {
		b.onEvent(market.Event{Sym: "DOGEUSDT", Interval: "1h",
			Tick: &market.Tick{Sym: "DOGEUSDT", At: at, Price: px, High: hi, Low: lo, BarOpen: sigClose + 1}})
	}
	tk(now+600, 0.0867, 0.0868, 0.0866)
	if len(a.Positions) != 1 || !near(a.Positions[0].Entry, 0.0867*1.0002) {
		t.Fatalf("open %+v", a.Positions)
	}
	tk(now+60_000, 0.0917, 0.0917, 0.0866) // through the take
	if len(a.Positions) != 0 || len(a.Trades) != 1 || a.Trades[0].Why != "take" || a.Trades[0].PnL <= 0 {
		t.Fatalf("trades %+v", a.Trades)
	}
	st := b.Strategy()
	if st.ID != "sbk" || st.Equity <= 100 || st.OpenPositions != 0 || st.Mode != "paper" {
		t.Fatalf("strategy %+v", st)
	}
	rep := b.Report().(map[string]any)
	if !strings.Contains(strings.Join(rep["text"].([]string), "\n"), "сделок 1") {
		t.Fatal(rep["text"])
	}
	evs := b.Events(-1, 50)
	var msgs []string
	for _, e := range evs {
		msgs = append(msgs, e.Msg)
		if e.Seq <= engine.SeqBase(3) {
			t.Fatal("event numbers start above the revision base", e.Seq)
		}
	}
	all := strings.Join(msgs, "\n")
	for _, want := range []string{"📝 сигнал — DOGEUSDT пробой лонг", "🟢 paper: открыт DOGEUSDT", "✅ paper: закрыт DOGEUSDT"} {
		if !strings.Contains(all, want) {
			t.Fatalf("no %q in\n%s", want, all)
		}
	}
	if plan := strings.Join(b.planText(), "\n"); !strings.Contains(plan, "DOGEUSDT") || !strings.Contains(plan, "пробой") {
		t.Fatal(plan)
	}

	// pause: a setup is seen but not entered; flatten closes and pauses
	b.SetDesired("paused", 1, "test")
	if why, _ := b.block("DOGEUSDT", &swing.Signal{Entry: 1, Stop: 0.9}, now); why != "пауза" {
		t.Fatal(why)
	}

	// the state survives a restart
	if err := b.save(); err != nil {
		t.Fatal(err)
	}
	b2, err := newBot(flavorFlow, engine.Env{Spec: spec, Dir: dir, Hub: hub})
	if err != nil || len(b2.st.Account.Trades) != 1 || b2.st.Desired != "paused" || b2.st.Events.Next != b.st.Events.Next {
		t.Fatalf("reload: %v %+v", err, b2.st)
	}
}
