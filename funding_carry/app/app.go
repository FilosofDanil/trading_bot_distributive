// Package app is the funding-carry runner as a library. main.go serves it on its own port (the standalone service);
// the trader service runs it in one process with control and calls Handler in memory.
//
// Settings come through Env, so trader can give this runner its own names (CARRY_MODE, ...) next to the other bots:
// MODE (paper | live), CARRY_CAPITAL (500; used only when the state file is created), RUN_AFTER_MIN (5), STATE_FILE
// (/data/carry_state.json), LIVE_STATE_FILE (/data/carry_live_state.json), MAX_COINS (3). The internal packages still
// read their own variables from the process: BINANCE_*, KEY_FROM_CONTROL, CONTROL_TOKEN, LIQ_*, BINANCE_*_URL.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"fundingcarry/internal/api"
	"fundingcarry/internal/carry"
	"fundingcarry/internal/exchange"
	"fundingcarry/internal/keys"
	"fundingcarry/internal/live"
	"fundingcarry/internal/pyx"
	"fundingcarry/internal/runner"
	"fundingcarry/internal/state"
	"fundingcarry/internal/strategy"
)

// Env reads one setting; ok=false when it is not set (an empty value still overrides the default).
type Env func(key string) (string, bool)

// OSEnv reads the process environment (the standalone runner).
func OSEnv(k string) (string, bool) { return os.LookupEnv(k) }

func get(env Env, k, def string) string {
	if v, ok := env(k); ok {
		return v
	}
	return def
}

// Service is a built runner and its control API (docs/runner_api.md).
type Service struct {
	Runner  *runner.Runner
	Handler http.Handler
}

// New builds the runner (state, key, live checks) and its API handler. Nothing runs until Run.
func New(env Env) (*Service, error) {
	rn, err := NewRunner(env)
	if err != nil {
		return nil, err
	}
	return &Service{Runner: rn, Handler: api.NewHandler(rn, api.EnvToken())}, nil
}

// NewRunner builds the runner for MODE: the paper record, or the live book with the key from control.
func NewRunner(env Env) (*runner.Runner, error) {
	mode := strings.ToLower(strings.TrimSpace(get(env, "MODE", "paper")))
	if mode != "paper" && mode != "live" {
		return nil, fmt.Errorf("MODE=%s: use paper or live", pyx.Repr(mode))
	}
	capital, err := strconv.ParseFloat(strings.TrimSpace(get(env, "CARRY_CAPITAL", "500")), 64)
	if err != nil {
		return nil, fmt.Errorf("CARRY_CAPITAL: %w", err)
	}
	runAfter, err := strconv.Atoi(strings.TrimSpace(get(env, "RUN_AFTER_MIN", "5")))
	if err != nil {
		return nil, fmt.Errorf("RUN_AFTER_MIN: %w", err)
	}
	if raw := strings.TrimSpace(get(env, "PARAMS", "")); raw != "" {
		if err := applyParams(raw); err != nil {
			return nil, fmt.Errorf("PARAMS: %w", err)
		}
	}
	if mode == "paper" {
		if v, ok := env("MAX_COINS"); ok && strings.TrimSpace(v) != "" { // unset: paper keeps its own default
			k, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, fmt.Errorf("MAX_COINS: %w", err)
			}
			strategy.P.K = k
		}
		store, err := state.New(get(env, "STATE_FILE", "/data/carry_state.json"), capital)
		if err != nil {
			return nil, err
		}
		return runner.New(store, runAfter, mode, nil), nil
	}

	// live: its own state file (the paper record stays as it was), at most MAX_COINS pairs
	k, err := strconv.Atoi(strings.TrimSpace(get(env, "MAX_COINS", "3")))
	if err != nil {
		return nil, fmt.Errorf("MAX_COINS: %w", err)
	}
	strategy.P.K = k
	// not STATE_FILE: the image sets it to the paper record
	store, err := state.New(get(env, "LIVE_STATE_FILE", "/data/carry_live_state.json"), capital)
	if err != nil {
		return nil, err
	}
	if err := store.Update(func(d *state.Data) { // nothing traded yet: CARRY_CAPITAL may still change
		if d.Held.Len() == 0 && len(d.Closed) == 0 && len(d.Daily) == 0 && d.Capital0 != capital {
			d.Capital0, d.Capital = capital, capital
		}
	}); err != nil {
		return nil, err
	}
	if why := keys.FromControl(12, 10*time.Second); why != "" {
		store.Event("error", fmt.Sprintf("%s: live trading is OFF - no Binance key from control: %s", carry.StrategyID, why), true)
		return runner.New(store, runAfter, "live-blocked", nil), nil
	}
	ex, err := exchange.FromEnv()
	if err != nil {
		return nil, err
	}
	missing, err := ex.CheckPermissions()
	if err != nil {
		missing = []string{fmt.Sprintf("cannot read the key's permissions (%s)", pyx.Describe(err))}
	}
	transfers := true // optional: without it each wallet pays its own leg
	var rest []string
	for _, m := range missing {
		if m == "universal transfer" {
			transfers = false
		} else {
			rest = append(rest, m)
		}
	}
	if len(rest) > 0 {
		store.Event("error", fmt.Sprintf("%s: live trading is OFF - the Binance key lacks: %s. %s", carry.StrategyID,
			strings.Join(rest, ", "), permissionHint(rest)), true)
		return runner.New(store, runAfter, "live-blocked", nil), nil
	}
	if !transfers {
		store.Event("info", fmt.Sprintf("%s: the key has no Universal Transfer - no USDT is moved between wallets. "+
			"Keep about %.0f USDT on spot (spot legs) and %.0f USDT on futures (isolated margin 2x each short); "+
			"margin top-ups come from futures only.", carry.StrategyID, capital/3, capital*2/3), true)
	}
	lv := live.New(ex, store, live.ProtectFromEnv(), transfers)
	if err := lv.Reconcile(); err != nil {
		return nil, err
	}
	return runner.New(store, runAfter, "live", lv), nil
}

// ParamDefaults are the strategy parameters a carry bot of the engine starts from (PARAMS keys).
func ParamDefaults() map[string]float64 {
	p := strategy.P
	return map[string]float64{"k": float64(p.K), "kmin": float64(p.Kmin), "min_f8": p.MinF8, "exit_f8": p.ExitF8,
		"lookback": float64(p.Lookback), "buffer": p.Buffer, "calm": p.Calm, "band": p.Band, "margin": p.Margin,
		"delist_days": float64(p.DelistDays), "pair_stop": p.PairStop}
}

// applyParams sets strategy.P from a PARAMS JSON object (keys of ParamDefaults; unknown keys are an error).
func applyParams(raw string) error {
	var m map[string]float64
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return err
	}
	p := &strategy.P
	for k, v := range m {
		switch k {
		case "k":
			p.K = int(v)
		case "kmin":
			p.Kmin = int(v)
		case "min_f8":
			p.MinF8 = v
		case "exit_f8":
			p.ExitF8 = v
		case "lookback":
			p.Lookback = int(v)
		case "buffer":
			p.Buffer = v
		case "calm":
			p.Calm = v
		case "band":
			p.Band = v
		case "margin":
			p.Margin = v
		case "delist_days":
			p.DelistDays = int(v)
		case "pair_stop":
			p.PairStop = v
		default:
			return fmt.Errorf("unknown key %q", k)
		}
	}
	return nil
}

// permissionHint says what to do about the missing permissions (the read-only HMAC note only when trading itself is off).
func permissionHint(missing []string) string {
	for _, m := range missing {
		if m == "spot trading" || m == "futures" {
			return "An HMAC key without an IP whitelist is read-only; use a self-generated Ed25519 key " +
				"(BINANCE_PRIVATE_KEY) or an IP-restricted key on a static IP."
		}
	}
	return "Fix the key's restrictions in Binance API Management, then restart the runner."
}

// Run starts the daily cycle (and the live liquidation watch) and blocks until ctx ends; then it waits for a running
// cycle so the state is never left half-written, and saves.
func (s *Service) Run(ctx context.Context) error {
	rn := s.Runner
	st := rn.Store.Snapshot()
	rn.Store.Event("info", fmt.Sprintf("%s v%s started: mode %s, equity %.2f USDT, %d pair(s), %s", carry.StrategyID,
		carry.Version, rn.Mode, st.Capital, st.Held.Len(), st.Desired), true)
	stop := make(chan struct{})
	go rn.Loop(stop)
	if rn.Live != nil {
		go rn.Watch(stop, live.WatchEveryS*time.Second)
		p := rn.Live.P
		rn.Store.Event("info", fmt.Sprintf("%s: LIVE with liquidation guard every 30 s: add margin when the liquidation is < %s away, "+
			"close the pair at perp +%s or liquidation < %s away, exchange stop at +%s", carry.StrategyID,
			pyx.Pct0(p.TopupDist, false), pyx.Pct0(p.CloseRise, false), pyx.Pct0(p.CloseDist, false), pyx.Pct0(p.StopRise, false)), true)
	}
	<-ctx.Done()
	close(stop)
	deadline := time.Now().Add(25 * time.Second)
	for rn.IsBusy() && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	return rn.Store.Save()
}
