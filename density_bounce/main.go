// density-bounce runner (bounce/__main__.py). The runner itself is package app; this binary serves it on its own
// port. In production it runs inside the trader service (trader/), not from this main.
//
//	bounce [serve]   control API on :PORT + the live market loop
//	bounce check     live mode: read-only check of the key / account, sends no order
//
// Environment: CONTROL_TOKEN (required to serve /v1/*), PORT (8080), MODE (paper | live), STATE_FILE
// (/data/bounce_state.json, paper), LIVE_STATE_FILE (/data/bounce_live_state.json), CAPITAL (100; PAPER_CAPITAL also
// works: the record's starting equity, used only when the state file is created), NOTIFY_TRADES (closes | all |
// none), WATCH (16 symbols), NOTIONAL (10 USDT per trade), LEVERAGE (2), MAX_OPEN (2), DAY_LOSS (1), TOTAL_LOSS (5),
// MAX_CONSEC_LOSSES (6), MAX_TRADES_DAY (60), PARAMS (JSON object over setup.P). Live also reads BINANCE_API_KEY +
// BINANCE_API_SECRET (HMAC) or BINANCE_PRIVATE_KEY (Ed25519 PEM), or KEY_FROM_CONTROL.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"densitybounce/app"
	"densitybounce/internal/api"
	"densitybounce/internal/live"
)

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}

func listen(port string) net.Listener {
	ln, err := net.Listen("tcp", ":"+port) // dual-stack: IPv6 for the Railway private network, IPv4 for local runs
	if err != nil {
		fmt.Printf("WARNING: cannot bind [::]:%s (%v), falling back to 0.0.0.0\n", port, err)
		if ln, err = net.Listen("tcp4", "0.0.0.0:"+port); err != nil {
			die("%v", err)
		}
	}
	return ln
}

func serve() {
	svc, err := app.New(app.OSEnv)
	if err != nil {
		die("%v", err)
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if api.EnvToken() == "" {
		fmt.Println("WARNING: CONTROL_TOKEN is empty - /v1/* answers 503 until it is set")
	}
	ln := listen(port)
	srv := &http.Server{Handler: svc.Handler, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ran := make(chan error, 1)
	go func() { ran <- svc.Run(ctx) }()
	fmt.Printf("density-bounce: API on [::]:%s, state %s\n", port, svc.Runner.Store.Path())

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			die("%v", err)
		}
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(sctx)
		cancel()
	}
	stop()
	if err := <-ran; err != nil {
		fmt.Printf("WARNING: state save: %v\n", err)
	}
	fmt.Println("density-bounce: stopped")
}

func check() {
	rest, err := live.RestFromEnv()
	if err != nil {
		die("%v", err)
	}
	problems, err := live.Check(rest)
	if err != nil {
		problems = []string{fmt.Sprintf("account check failed (%v)", err)}
	}
	if len(problems) == 0 {
		fmt.Println("live check: OK")
		return
	}
	fmt.Println("live check:\n- " + strings.Join(problems, "\n- "))
}

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		serve()
	case "check":
		check()
	default:
		die("usage: bounce [serve | check]")
	}
}
