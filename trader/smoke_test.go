package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"engine"
	"engine/market"
	"engine/swingkind"
)

// TestMain lets the test binary act as `trader child …` (the engine starts child bots with os.Executable()).
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "child" {
		if err := runChild(context.Background(), os.Args[2]); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestEngineSmoke runs one bot of every kind on the real Binance market data (public endpoints only, paper) for
// ENGINE_SMOKE seconds. Skipped unless ENGINE_SMOKE is set.
func TestEngineSmoke(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("ENGINE_SMOKE"))
	if secs <= 0 {
		t.Skip("ENGINE_SMOKE=<seconds> runs it against Binance")
	}
	hub := market.New()
	dk, err := densityKind()
	if err != nil {
		t.Fatal(err)
	}
	m, err := engine.New(engine.Config{Root: t.TempDir(), Hub: hub, Version: "smoke", Token: func() string { return "t" }},
		swingkind.Bounce(), swingkind.Breakout(), dk, carryKind())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.Run(ctx)
	m.Start(ctx)
	for _, c := range []string{
		"sb.live swing.bounce capital=200",
		"sb.trend0 swing.bounce trend_bars=0 pivot_k=6 setup=breakout notional=0 risk_pct=1",
		"sbk.both swing.breakout setups=both symbols=ETH,SOL,DOGE",
		"db.paper density.bounce capital=100 watch=6",
		"fc.paper funding.carry capital=500 k=3",
	} {
		out := m.Commands()[3].Run(ctx, 1, c) // /newbot
		t.Log(out[0])
		if strings.Contains(out[0], "⚠️") {
			t.Fatal(out)
		}
	}
	time.Sleep(time.Duration(secs) * time.Second)
	h := m.Handler()
	get := func(path string) string {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Control-Token", "t")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	t.Log("health:", get("/v1/health"))
	var list []engine.Strategy
	if err := json.Unmarshal([]byte(get("/v1/strategies")), &list); err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		le := ""
		if s.LastError != nil {
			le = *s.LastError
		}
		t.Logf("%s: state %s mode %s equity %.2f open %d err %q", s.ID, s.State, s.Mode, s.Equity, s.OpenPositions, le)
		if s.State == "error" || (s.State == "busy" && s.Kind != "funding.carry") { // carry is busy in its first run
			t.Errorf("%s is not running: %s", s.ID, le)
		}
	}
	if len(list) != 5 {
		t.Fatalf("%d bots", len(list))
	}
	for _, id := range []string{"sb.live", "sb.trend0", "sbk.both", "db.paper", "fc.paper"} {
		t.Logf("plan %s: %.1500s", id, get("/v1/strategies/"+id+"/plan"))
		t.Logf("events %s: %.1500s", id, get("/v1/strategies/"+id+"/events?n=5"))
	}
	if st := hub.Status(); !st.OK || st.Msgs == 0 {
		t.Fatalf("market hub: %+v", st)
	}
	cancel()
	m.Wait(30 * time.Second)
}
