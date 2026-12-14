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
	seed := os.Getenv("ENGINE_BOTS") // the production set by default
	if seed == "" {
		seed = strings.Join([]string{
			"sb.live swing.bounce capital=200",
			"sb.brk swing.bounce setup=breakout trend_bars=0 pivot_k=6 notional=0 risk_pct=1",
			"sbk.flow swing.breakout capital=200",
			"sbk.both swing.breakout setups=both symbols=ETH,SOL,DOGE",
			"db.wide density.bounce capital=100 watch=10",
			"fc.k3 funding.carry capital=500 k=3",
		}, ";")
	}
	rep := m.Seed(seed)
	for _, l := range rep {
		t.Log(l)
		if !strings.Contains(l, "создан") || strings.Contains(l, "не создан") {
			t.Fatal(rep)
		}
	}
	if len(rep) != len(engine.ParseSeed(seed)) {
		t.Fatal(rep)
	}
	var ids []string
	for _, l := range engine.ParseSeed(seed) {
		ids = append(ids, l.Name)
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
	if len(list) != len(ids) {
		t.Fatalf("%d bots", len(list))
	}
	for _, id := range ids {
		t.Logf("plan %s: %.1500s", id, get("/v1/strategies/"+id+"/plan"))
		t.Logf("events %s: %.1500s", id, get("/v1/strategies/"+id+"/events?n=5"))
	}
	if st := hub.Status(); !st.OK || st.Msgs == 0 {
		t.Fatalf("market hub: %+v", st)
	}
	cancel()
	m.Wait(30 * time.Second)
}
