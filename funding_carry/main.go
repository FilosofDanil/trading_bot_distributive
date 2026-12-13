// funding-carry runner (Go port of the Python `python -m carry`). The runner itself is package app; this binary
// serves it on its own port. In production it runs inside the trader service (trader/), not from this main.
//
//	funding_carry [serve]                              control API on :PORT + the daily paper / live cycle
//	funding_carry once [--day YYYY-MM-DD] [--preview]  one cycle now against STATE_FILE (local debugging)
//
// Environment: CONTROL_TOKEN (required to serve /v1/*), PORT (8080), STATE_FILE (/data/carry_state.json),
// CARRY_CAPITAL (capital in USDT, 500; used only when the state file is created), RUN_AFTER_MIN (5),
// MODE (paper | live). Live also reads BINANCE_API_KEY + BINANCE_API_SECRET or BINANCE_PRIVATE_KEY (Ed25519 PEM)
// or KEY_FROM_CONTROL (the key stored in control with /start, internal/keys),
// MAX_COINS (3), LIVE_STATE_FILE (/data/carry_live_state.json; STATE_FILE is the paper record), LIQ_TOPUP_DIST /
// LIQ_CLOSE_DIST / LIQ_CLOSE_RISE / LIQ_STOP_RISE (internal/live Protect).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fundingcarry/app"
	"fundingcarry/internal/api"
	"fundingcarry/internal/carry"
	"fundingcarry/internal/market"
)

const usage = `funding_carry [serve]                              control API on :PORT + the daily cycle
funding_carry once [--day YYYY-MM-DD] [--preview]  one cycle now against STATE_FILE (local debugging)`

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}

func serve() error {
	svc, err := app.New(app.OSEnv)
	if err != nil {
		return err
	}
	port := env("PORT", "8080")
	if api.EnvToken() == "" {
		fmt.Println("WARNING: CONTROL_TOKEN is empty - /v1/* answers 503 until it is set")
	}
	ln, err := net.Listen("tcp", ":"+port) // dual-stack: Railway private network (IPv6) + IPv4
	if err != nil {
		fmt.Printf("WARNING: cannot bind [::]:%s (%v), falling back to 0.0.0.0\n", port, err)
		if ln, err = net.Listen("tcp4", "0.0.0.0:"+port); err != nil {
			return err
		}
	}
	srv := &http.Server{Handler: svc.Handler, ReadHeaderTimeout: 30 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ran := make(chan error, 1)
	go func() { ran <- svc.Run(ctx) }()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	fmt.Printf("funding-carry: API on [::]:%s, state %s\n", port, svc.Runner.Store.Path)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	if err := <-ran; err != nil {
		return err
	}
	fmt.Println("funding-carry: stopped")
	return nil
}

func once(a []string) error {
	rn, err := app.NewRunner(app.OSEnv)
	if err != nil {
		return err
	}
	day := carry.NowMS() - carry.NowMS()%market.DayMS
	preview := false
	for i, x := range a {
		switch x {
		case "--preview":
			preview = true
		case "--day":
			if i+1 >= len(a) {
				return fmt.Errorf("--day needs YYYY-MM-DD")
			}
			t, err := time.Parse("2006-01-02", a[i+1])
			if err != nil {
				return err
			}
			day = t.UnixMilli()
		}
	}
	plan, err := rn.RunDay(day, preview)
	if err != nil {
		return err
	}
	out, err := json.Marshal(map[string]any{"day": plan.Day, "book": plan.Book, "open": plan.Open, "close": plan.Close,
		"pair_stopped": plan.PairStopped, "top": plan.Top, "candidates": plan.Candidates, "idle": plan.Idle})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func main() {
	a := os.Args[1:]
	cmd := "serve"
	if len(a) > 0 {
		cmd = a[0]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "once":
		err = once(a[1:])
	default:
		fail("%s", usage)
	}
	if err != nil {
		fail("%v", err)
	}
}
