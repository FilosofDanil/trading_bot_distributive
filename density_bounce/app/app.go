// Package app is the density-bounce runner as a library. main.go serves it on its own port (the standalone
// service); the trader service runs it in one process with control and calls Handler in memory.
//
// Settings come through Getenv, so trader can give this runner its own names (BOUNCE_MODE, ...) next to the other
// bots: MODE, STATE_FILE, LIVE_STATE_FILE, CAPITAL / PAPER_CAPITAL, NOTIFY_TRADES, PARAMS and the risk limits of
// trader.LoadRisk (NOTIONAL, LEVERAGE, MAX_OPEN, DAY_LOSS, TOTAL_LOSS, MAX_CONSEC_LOSSES, FEE_REBATE, ...). The
// internal packages still read their own variables from the process: BINANCE_*, KEY_FROM_CONTROL, CONTROL_TOKEN,
// WATCH, SIM_LAG.
package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"densitybounce/internal/api"
	"densitybounce/internal/keys"
	"densitybounce/internal/live"
	"densitybounce/internal/meta"
	"densitybounce/internal/pyfmt"
	"densitybounce/internal/runner"
	"densitybounce/internal/setup"
	"densitybounce/internal/state"
	"densitybounce/internal/trader"
)

// Getenv reads one setting ("" = not set).
type Getenv func(key string) string

// OSEnv reads the process environment (the standalone runner).
func OSEnv(k string) string { return os.Getenv(k) }

// Service is a built runner and its control API (docs/runner_api.md).
type Service struct {
	Runner  *runner.Runner
	Handler http.Handler
}

func firstEnv(env Getenv, def string, keys ...string) string {
	for _, k := range keys {
		if v := env(k); v != "" {
			return v
		}
	}
	return def
}

// New builds the runner (params, risk limits, state, key, live checks) and its API handler. Nothing runs until Run.
func New(env Getenv) (*Service, error) {
	r, err := build(env)
	if err != nil {
		return nil, err
	}
	return &Service{Runner: r, Handler: api.New(r, api.EnvToken(), nil)}, nil
}

func build(env Getenv) (*runner.Runner, error) {
	mode := strings.ToLower(strings.TrimSpace(firstEnv(env, "paper", "MODE")))
	if mode != "paper" && mode != "live" {
		return nil, fmt.Errorf("MODE='%s': use paper or live", mode)
	}
	if err := setup.LoadParams(env("PARAMS")); err != nil {
		return nil, fmt.Errorf("PARAMS: %v", err)
	}
	if err := trader.LoadRisk(env); err != nil {
		return nil, err
	}
	capital, err := strconv.ParseFloat(strings.TrimSpace(firstEnv(env, "100", "CAPITAL", "PAPER_CAPITAL")), 64)
	if err != nil {
		return nil, fmt.Errorf("CAPITAL: could not convert string to float: %q", firstEnv(env, "100", "CAPITAL", "PAPER_CAPITAL"))
	}
	notify := strings.ToLower(strings.TrimSpace(firstEnv(env, "closes", "NOTIFY_TRADES")))
	if mode == "paper" {
		store, err := state.Open(firstEnv(env, "/data/bounce_state.json", "STATE_FILE"), capital)
		if err != nil {
			return nil, err
		}
		store.SetLastError("") // an earlier run's error (another mode) is not this run's state
		return runner.New(store, "paper", notify, "", nil), nil
	}

	// live: its own state file (the paper record stays as it was); not STATE_FILE: the image sets it to the paper record
	store, err := state.Open(firstEnv(env, "/data/bounce_live_state.json", "LIVE_STATE_FILE"), capital)
	if err != nil {
		return nil, err
	}
	d := store.Snapshot()
	if d.Totals.N == 0 && len(d.Slots) == 0 && d.Capital0 != capital {
		_ = store.Set("capital0", capital) // nothing traded yet: CAPITAL may still change
	}
	store.SetLastError("") // the checks below set it again if live stays off
	if why := keys.FromControl(12, 10*time.Second); why != "" {
		// not notify: the reason is the strategy's last_error, which control already alerts once
		store.Event("error", fmt.Sprintf("%s: live trading is OFF - no Binance key from control: %s", meta.StrategyID, why), false)
		return runner.New(store, "live-blocked", notify, why, nil), nil
	}
	rest, err := live.RestFromEnv()
	if err != nil {
		return nil, err
	}
	problems, cerr := live.Check(rest)
	if cerr != nil {
		problems = []string{fmt.Sprintf("account check failed (%v)", cerr)}
	}
	if len(problems) > 0 {
		joined := strings.Join(problems, "; ")
		store.Event("error", fmt.Sprintf("%s: live trading is OFF - %s", meta.StrategyID, joined), false)
		return runner.New(store, "live-blocked", notify, joined, nil), nil
	}
	return runner.New(store, "live", notify, "", rest), nil
}

// Defaults are the strategy parameters (PARAMS keys) and the risk settings (env names) with their values after
// applying params (a PARAMS JSON, "" = none) and env: what a new bot of this kind starts from.
func Defaults(params string, env Getenv) (map[string]any, map[string]float64, error) {
	saveP, saveR := setup.P, trader.RISK
	defer func() { setup.P, trader.RISK = saveP, saveR }()
	setup.P, trader.RISK = setup.Default(), trader.DefaultRisk()
	if err := setup.LoadParams(params); err != nil {
		return nil, nil, fmt.Errorf("PARAMS: %v", err)
	}
	if env != nil {
		if err := trader.LoadRisk(env); err != nil {
			return nil, nil, err
		}
	}
	r := trader.RISK
	risk := map[string]float64{"NOTIONAL": r.Notional, "RISK_USD": r.RiskUSD, "MAX_OPEN": float64(r.MaxOpen),
		"DAY_LOSS": r.DayLoss, "DAY_LOSS_R": r.DayLossR, "TOTAL_LOSS": r.TotalLoss, "MAX_CONSEC_LOSSES": float64(r.MaxConsec),
		"MAX_TRADES_DAY": float64(r.MaxTradesDay), "LEVERAGE": float64(r.Leverage), "FEE_REBATE": r.FeeRebate}
	return setup.Values(setup.P), risk, nil
}

// Run starts the market loop and blocks until ctx ends; then it stops the loop and saves the state. Open live
// trades keep their exchange-side stop and take; the next start reconciles them.
func (s *Service) Run(ctx context.Context) error {
	r := s.Runner
	d := r.Store.Snapshot()
	p := setup.P
	r.Store.Event("info", fmt.Sprintf("%s v%s started: mode %s, %s, %d trades so far (%s USDT); %s USDT a stop, <= %s USDT/trade, "+
		"approach >= %s/%ss, move >= %s/%smin, density >= %s s of the flow, entry %s s after the touch, market < %s, "+
		"stop max(%s, %s x ATR), %s at +%sR, take %s of the move", meta.StrategyID, meta.Version, r.Mode, d.Desired,
		d.Totals.N, pyfmt.FS(d.Totals.PNL, 4), pyfmt.G(trader.RiskUSD()), pyfmt.G(trader.RISK.Notional),
		pyfmt.Pct(p.ApproachMin, 2), pyfmt.F(p.ApproachSecs, 0), pyfmt.Pct(p.MoveMin, 2), pyfmt.F(p.MoveSecs/60, 0),
		pyfmt.F(p.HoldMin, 0), pyfmt.F(p.ConfirmSecs, 0), pyfmt.Pct(p.MktMax, 1), pyfmt.Pct(p.StopBuf, 2), pyfmt.G(p.StopATR),
		pyfmt.Pct(p.TP1Part, 0), pyfmt.G(p.TP1R), pyfmt.Pct(p.TakeFrac, 0)), true)
	r.Start()
	<-ctx.Done()
	r.Stop()
	return r.Store.Save()
}
