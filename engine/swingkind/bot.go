package swingkind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"engine"
	"engine/market"
	"engine/paper"
	"engine/swing"
)

type flavor int

const (
	flavorBounce flavor = iota // swing.bounce: rolling 4h candle every 5 min
	flavorFlow                 // swing.breakout: every 1h close
)

const (
	settle   = 5 * time.Second // wait after a close so the other intervals' closes of the same moment are in
	staleMs  = 15 * 60_000     // never enter on a bar that closed longer ago than this (Python STALE_MS)
	smallN   = 48              // 5m bars in the rolling 4h candle
	hour     = int64(3_600_000)
	fourHour = 4 * hour
)

// scan is the last decision on a symbol (for /plan).
type scan struct {
	At    int64         `json:"at"`
	Close float64       `json:"close"`
	Sig   *swing.Signal `json:"sig,omitempty"`
	Note  string        `json:"note,omitempty"`
}

// saved is state.json of a bot revision.
type saved struct {
	Version   string            `json:"version"`
	Hash      string            `json:"hash"`
	Desired   string            `json:"desired"`
	DesiredBy int64             `json:"desired_by"`
	DesiredAt time.Time         `json:"desired_at"`
	Started   time.Time         `json:"started"`
	Account   *paper.Account    `json:"account"`
	Events    *engine.Events    `json:"events"`
	Seen      map[string]string `json:"seen"`
	Scans     map[string]scan   `json:"scans"`
}

// Bot is one swing bot.
type Bot struct {
	spec   engine.Spec
	path   string
	hub    *market.Hub
	notify string
	flavor flavor
	bp     swing.BounceParams
	fp     swing.FlowParams
	syms   []string
	costs  paper.Costs
	v      engine.Values

	mu      sync.Mutex
	st      saved
	rules   map[string]market.Rules
	due     map[string]int64 // symbol -> when to decide (ms), after a close + settle
	dirty   bool
	lastErr string
	lastRun int64
	runNow  chan struct{}
	api     http.Handler
}

func start(f flavor) func(ctx context.Context, env engine.Env) (engine.Instance, error) {
	return func(ctx context.Context, env engine.Env) (engine.Instance, error) {
		return newBot(f, env)
	}
}

func newBot(f flavor, env engine.Env) (*Bot, error) {
	s := env.Spec
	v := s.Params
	b := &Bot{spec: s, path: filepath.Join(env.Dir, "state.json"), hub: env.Hub, notify: s.Notify, flavor: f, v: v,
		syms: v.List("symbols"), due: map[string]int64{}, runNow: make(chan struct{}, 1),
		costs: paper.Costs{Taker: v.Float("fee_taker") / 100, Maker: v.Float("fee_maker") / 100,
			Slip: v.Float("slippage") / 100, LatencyMs: int64(v.Int("latency_ms"))}}
	if f == flavorBounce {
		b.bp = bounceParams(v)
	} else {
		b.fp = flowParams(v)
	}
	if err := b.load(); err != nil {
		return nil, err
	}
	b.api = engine.BotHandler(b)
	return b, nil
}

func (b *Bot) load() error {
	raw, err := os.ReadFile(b.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		b.st = saved{Version: Version, Hash: b.spec.Hash, Desired: "running", Started: time.Now().UTC(),
			Account: paper.New(b.spec.Capital), Events: &engine.Events{Base: engine.SeqBase(b.spec.Rev)}}
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(raw, &b.st); err != nil {
			return fmt.Errorf("%s: %w", b.path, err)
		}
	}
	if b.st.Account == nil {
		b.st.Account = paper.New(b.spec.Capital)
	}
	b.st.Account.Fix()
	if b.st.Events == nil {
		b.st.Events = &engine.Events{}
	}
	if b.st.Events.Base == 0 {
		b.st.Events.Base = engine.SeqBase(b.spec.Rev)
	}
	if b.st.Seen == nil {
		b.st.Seen = map[string]string{}
	}
	if b.st.Scans == nil {
		b.st.Scans = map[string]scan{}
	}
	if b.st.Desired == "" {
		b.st.Desired = "running"
	}
	return nil
}

func (b *Bot) save() error {
	raw, err := json.Marshal(&b.st)
	if err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, b.path); err != nil {
		return err
	}
	b.dirty = false
	return nil
}

func (b *Bot) Handler() http.Handler { return b.api }

func (b *Bot) intervals() ([]string, int) {
	if b.flavor == flavorBounce {
		return []string{"5m", "4h"}, max(b.bp.Window(), smallN) + 5
	}
	return []string{"1h", "4h"}, max(b.fp.Window1h(), b.fp.Window4h()) + 5
}

func (b *Bot) event(level, msg string, notify bool) {
	b.st.Events.Add(level, msg, notify)
	b.dirty = true
	log.Printf("engine %s: %s", b.spec.Name, msg)
}

func (b *Bot) notifyCloses() bool { return b.notify == "closes" || b.notify == "all" }
func (b *Bot) notifyAll() bool    { return b.notify == "all" }

// Run subscribes to the market and trades the paper book until ctx ends.
func (b *Bot) Run(ctx context.Context) error {
	ivs, keep := b.intervals()
	sub, err := b.hub.Subscribe(ctx, b.syms, ivs, keep)
	if err != nil {
		b.mu.Lock()
		b.lastErr = "market data: " + err.Error()
		b.mu.Unlock()
		return fmt.Errorf("market data: %w", err)
	}
	defer sub.Close()
	rules, err := b.hub.Rules(ctx)
	if err != nil {
		return fmt.Errorf("exchange rules: %w", err)
	}
	b.mu.Lock()
	b.rules = rules
	b.lastErr = ""
	var bad []string
	for _, s := range b.syms {
		if r, ok := rules[s]; !ok || !r.Trading {
			bad = append(bad, s)
		}
	}
	if len(bad) > 0 {
		b.event("warn", "не торгуются на Binance USD-M, пропускаю: "+strings.Join(bad, ", "), true)
	}
	a := b.st.Account
	b.event("info", fmt.Sprintf("%s r%d (%s v%s) запущен: paper, капитал %.2f, equity %.2f, сделок %d, позиций %d; %s",
		b.spec.Name, b.spec.Rev, b.spec.Kind, Version, a.Capital0, a.Equity(), len(a.Trades), len(a.Positions), b.summary()), false)
	b.scanAll(time.Now().UnixMilli(), false) // like the Python loop: the first scan at once (stale bars are not entered)
	_ = b.save()
	b.mu.Unlock()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	saveT := time.NewTicker(20 * time.Second)
	defer saveT.Stop()
	fundT := time.NewTimer(time.Until(nextFunding(time.Now())))
	defer fundT.Stop()
	for {
		select {
		case <-ctx.Done():
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.save()
		case ev := <-sub.C:
			b.mu.Lock()
			b.onEvent(ev)
			b.mu.Unlock()
		case now := <-tick.C:
			b.mu.Lock()
			b.decideDue(now.UnixMilli())
			b.mu.Unlock()
		case <-b.runNow:
			b.mu.Lock()
			b.scanAll(time.Now().UnixMilli(), true)
			b.mu.Unlock()
		case <-fundT.C:
			b.funding(ctx)
			fundT.Reset(time.Until(nextFunding(time.Now())))
		case <-saveT.C:
			b.mu.Lock()
			if b.dirty {
				if err := b.save(); err != nil {
					b.lastErr = "save: " + err.Error()
				}
			}
			b.mu.Unlock()
		}
	}
}

func nextFunding(now time.Time) time.Time {
	t := now.UTC().Truncate(8 * time.Hour).Add(8 * time.Hour)
	return t.Add(5 * time.Second)
}

func (b *Bot) funding(ctx context.Context) {
	b.mu.Lock()
	var syms []string
	for _, p := range b.st.Account.Positions {
		syms = append(syms, p.Sym)
	}
	b.mu.Unlock()
	if len(syms) == 0 {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	prem, err := b.hub.Premiums(fctx, syms)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil && len(prem) == 0 {
		b.event("warn", "funding не учтён: "+err.Error(), false)
		return
	}
	paid := b.st.Account.ApplyFunding(time.Now().UnixMilli(), prem)
	b.event("info", fmt.Sprintf("funding по %d позициям: %+.4f USDT", len(prem), paid), false)
}

func (b *Bot) onEvent(ev market.Event) {
	if ev.Tick != nil {
		fills := b.st.Account.OnTick(*ev.Tick, b.costs)
		b.onFills(fills)
		return
	}
	if ev.Closed == nil {
		return
	}
	if (b.flavor == flavorBounce && ev.Interval == "5m") || (b.flavor == flavorFlow && ev.Interval == "1h") {
		b.due[ev.Sym] = time.Now().Add(settle).UnixMilli()
	}
}

func (b *Bot) decideDue(now int64) {
	for sym, at := range b.due {
		if now >= at {
			delete(b.due, sym)
			b.decide(sym, now, false)
			b.lastRun = now
		}
	}
}

func (b *Bot) scanAll(now int64, report bool) {
	for _, s := range b.syms {
		b.decide(s, now, true)
	}
	b.lastRun = now
	if report {
		b.event("info", strings.Join(b.planText(), "\n"), true)
	}
}

func toBars(cs []market.Candle) swing.Bars {
	var b swing.Bars
	for _, c := range cs {
		b.OpenTime = append(b.OpenTime, c.OpenTime)
		b.CloseTime = append(b.CloseTime, c.CloseTime)
		b.Open = append(b.Open, c.Open)
		b.High = append(b.High, c.High)
		b.Low = append(b.Low, c.Low)
		b.Close = append(b.Close, c.Close)
		b.Volume = append(b.Volume, c.Volume)
		b.TakerBuy = append(b.TakerBuy, c.TakerBuy)
	}
	return b
}

// decide runs the strategy on the newest closed bars of sym (manual: /run, never enters on stale data either).
func (b *Bot) decide(sym string, now int64, manual bool) {
	if r, ok := b.rules[sym]; !ok || !r.Trading {
		return
	}
	var sig *swing.Signal
	var closeTime int64
	var last float64
	var hold int64
	setup := ""
	if b.flavor == flavorBounce {
		small := toBars(b.hub.Bars(sym, "5m", smallN))
		hist := toBars(b.hub.Bars(sym, "4h", b.bp.Window()))
		if small.Len() < smallN || hist.Len() < 2 {
			b.st.Scans[sym] = scan{At: now, Note: "мало истории"}
			return
		}
		closeTime, last = small.CloseTime[small.Len()-1], small.Close[small.Len()-1]
		if frame, ok := swing.Rolling4h(hist, small, smallN); ok {
			sig = swing.BounceSignal(frame, b.bp)
		}
		hold, setup = int64(b.bp.MaxHoldBars)*fourHour, b.bp.Mode
	} else {
		h1 := toBars(b.hub.Bars(sym, "1h", b.fp.Window1h()))
		all4 := b.hub.Bars(sym, "4h", b.fp.Window4h()+3)
		if h1.Len() < 2 || len(all4) < 2 {
			b.st.Scans[sym] = scan{At: now, Note: "мало истории"}
			return
		}
		closeTime, last = h1.CloseTime[h1.Len()-1], h1.Close[h1.Len()-1]
		var c4 []market.Candle
		for _, c := range all4 {
			if c.CloseTime <= closeTime {
				c4 = append(c4, c)
			}
		}
		h4 := toBars(c4).Tail(b.fp.Window4h())
		sig = swing.FlowSignal(h1, h4, b.fp)
		hold = int64(b.fp.MaxHoldBars) * hour
		if sig != nil {
			setup = sig.Kind
		}
	}
	sc := scan{At: closeTime, Close: last, Sig: sig}
	if sig == nil {
		delete(b.st.Seen, sym)
		b.st.Scans[sym] = sc
		return
	}
	key := fmt.Sprintf("%s %.10g", sig.Side, sig.Level)
	fresh := b.st.Seen[sym] != key
	b.st.Seen[sym] = key
	why, qty := b.block(sym, sig, now)
	if why == "" && now-closeTime > staleMs {
		why = fmt.Sprintf("бар закрылся %d мин назад — не вхожу", (now-closeTime)/60_000)
	}
	sc.Note = why
	b.st.Scans[sym] = sc
	desc := fmt.Sprintf("%s %s %s: уровень %.6g ×%d, вход ~%.6g, стоп %.6g, тейк %.6g, RR %.2f", sym, setupName(setup),
		side(sig.Side), sig.Level, sig.Touches, sig.Entry, sig.Stop, sig.Target, sig.RR)
	if why != "" {
		if fresh && !manual {
			b.event("info", "сетап без входа — "+desc+" ("+why+")", b.notifyAll())
		}
		return
	}
	b.st.Account.Place(paper.Order{Sym: sym, Side: sig.Side, Qty: qty, Stop: sig.Stop, Take: sig.Target, HoldMs: hold,
		Setup: setup, Reason: desc, At: now}, sig.Entry, b.costs)
	b.event("info", "📝 сигнал — "+desc+fmt.Sprintf(", объём %.6g (≈%.2f USDT)", qty, qty*sig.Entry), b.notifyAll())
}

func setupName(s string) string {
	switch s {
	case "bounce":
		return "отскок"
	case "breakout":
		return "пробой"
	case "fakeout":
		return "закол"
	}
	return s
}

func side(s string) string {
	if s == "long" {
		return "лонг"
	}
	return "шорт"
}

// block says why sig must not be entered ("" = enter) and sizes it.
func (b *Bot) block(sym string, sig *swing.Signal, now int64) (string, float64) {
	a := b.st.Account
	v := b.v
	eq := a.Equity()
	switch {
	case b.st.Desired == "paused":
		return "пауза", 0
	case eq <= a.Capital0*(1-v.Float("halt_dd_pct")/100):
		return fmt.Sprintf("просадка ≥ %.0f%% — новые входы остановлены", v.Float("halt_dd_pct")), 0
	case a.Busy(sym):
		return "уже в позиции", 0
	case v.Float("cooldown_h") > 0 && a.LastClosed(sym) > 0 && float64(now-a.LastClosed(sym)) < v.Float("cooldown_h")*3.6e6:
		return "пауза после сделки по символу", 0
	case a.Open() >= v.Int("max_open"):
		return fmt.Sprintf("уже %d позиций — предел", a.Open()), 0
	}
	notional := v.Float("notional")
	if notional <= 0 {
		risk := math.Abs(sig.Entry - sig.Stop)
		if risk <= 0 || v.Float("risk_pct") <= 0 {
			return "размер: notional=0 и risk_pct=0", 0
		}
		notional = eq * v.Float("risk_pct") / 100 / risk * sig.Entry
	}
	capTrade := eq * v.Float("leverage")
	qty, err := paper.Size(notional, sig.Entry, b.rules[sym], capTrade)
	if err != nil {
		return err.Error(), 0
	}
	total := v.Float("max_total")
	if total <= 0 || total > capTrade {
		total = capTrade
	}
	if a.Exposure()+qty*sig.Entry > total*1.0001 {
		return fmt.Sprintf("общий номинал превысил бы %.2f USDT", total), 0
	}
	return "", qty
}

func (b *Bot) onFills(fills []paper.Fill) {
	for _, f := range fills {
		p := f.Pos
		switch f.Kind {
		case "open":
			b.event("info", fmt.Sprintf("🟢 paper: открыт %s %s %.6g @ %.6g (сигнал %.6g) · стоп %.6g · тейк %.6g",
				p.Sym, side(p.Side), p.Qty, p.Entry, p.Signal, p.Stop, p.Take), b.notifyAll())
		case "close":
			t := f.Trade
			icon := "✅"
			if t.PnL <= 0 {
				icon = "❌"
			}
			b.event("info", fmt.Sprintf("%s paper: закрыт %s %s @ %.6g (%s) · %+.2f USDT (%+.2fR) · держал %s",
				icon, p.Sym, side(p.Side), t.Exit, whyName(t.Why), t.PnL, t.R, hours(t.Closed-t.Opened)), b.notifyCloses())
		case "skip":
			b.event("info", fmt.Sprintf("вход %s %s отменён: %s", p.Sym, side(p.Side), f.Detail), b.notifyAll())
		}
	}
}

func whyName(w string) string {
	switch w {
	case "stop":
		return "стоп"
	case "take":
		return "тейк"
	case "time":
		return "по времени"
	case "flatten":
		return "закрыт вручную"
	}
	return w
}

func hours(ms int64) string {
	h := float64(ms) / 3.6e6
	if h < 1 {
		return fmt.Sprintf("%.0f мин", h*60)
	}
	if h < 48 {
		return fmt.Sprintf("%.1f ч", h)
	}
	return fmt.Sprintf("%.1f дн", h/24)
}

func (b *Bot) summary() string {
	v := b.v
	size := fmt.Sprintf("%.2f USDT на сделку", v.Float("notional"))
	if v.Float("notional") <= 0 {
		size = fmt.Sprintf("риск %.2f%% капитала", v.Float("risk_pct"))
	}
	what := ""
	if b.flavor == flavorBounce {
		what = fmt.Sprintf("setup %s, trend %d, pivot %d, stop %.2g ATR, rr ≥ %.2g", b.bp.Mode, b.bp.TrendBars, b.bp.PivotK,
			b.bp.StopATR, b.bp.RRMin)
	} else {
		what = fmt.Sprintf("setups %s, vol_k %.2g, rr %.2g, pivot %d", b.fp.Setups, b.fp.VolK, b.fp.RR, b.fp.PivotK)
	}
	return fmt.Sprintf("%s; %d символов; %s, ≤ %d поз.; издержки taker %.3g%% maker %.3g%% slip %.3g%%, задержка %d мс",
		what, len(b.syms), size, v.Int("max_open"), v.Float("fee_taker"), v.Float("fee_maker"), v.Float("slippage"),
		v.Int("latency_ms"))
}

// ---- runner API

func (b *Bot) Strategy() engine.Strategy {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.st.Account
	eq := a.Equity()
	today := time.Now().UTC().Format("2006-01-02")
	prev := a.Capital0
	days := make([]string, 0, len(a.Daily))
	for d := range a.Daily {
		if d < today {
			days = append(days, d)
		}
	}
	if len(days) > 0 {
		sort.Strings(days)
		prev = a.Daily[days[len(days)-1]]
	}
	var held []string
	for _, p := range a.Positions {
		held = append(held, p.Sym)
	}
	state := b.st.Desired
	if b.lastErr != "" {
		state = "error"
	}
	var lastAt, nextAt *string
	if b.lastRun > 0 {
		lastAt = engine.Str(time.UnixMilli(b.lastRun).UTC().Format(time.RFC3339))
	}
	step := 5 * time.Minute
	if b.flavor == flavorFlow {
		step = time.Hour
	}
	nextAt = engine.Str(time.Now().UTC().Truncate(step).Add(step).Format(time.RFC3339))
	title := "Swing bounce (" + b.bp.Mode + ")"
	if b.flavor == flavorFlow {
		title = "Swing breakout (" + b.fp.Setups + ")"
	}
	return engine.Strategy{ID: b.spec.Name, Name: title, Mode: "paper", State: state, Desired: b.st.Desired,
		OpenPositions: len(a.Positions), Book: []string{}, Symbols: held, Capital0: a.Capital0, Equity: eq,
		PnlTotal: eq - a.Capital0, PnlToday: eq - prev, LastRunAt: lastAt, NextRunAt: nextAt, LastError: engine.Str(b.lastErr)}
}

func (b *Bot) SetDesired(d string, by int64, reason string) engine.Strategy {
	b.mu.Lock()
	if b.st.Desired != d {
		b.st.Desired, b.st.DesiredBy, b.st.DesiredAt = d, by, time.Now().UTC()
		what := "▶️ запущен: новые входы разрешены"
		if d == "paused" {
			what = "⏸ на паузе: новых входов нет, открытые позиции ведутся до стопа/тейка"
		}
		b.event("info", what, true)
		_ = b.save()
	}
	b.mu.Unlock()
	return b.Strategy()
}

func (b *Bot) RunNow() error {
	select {
	case b.runNow <- struct{}{}:
		return nil
	default:
		return errors.New("busy")
	}
}

func (b *Bot) Flatten(by int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Desired, b.st.DesiredBy, b.st.DesiredAt = "paused", by, time.Now().UTC()
	fills := b.st.Account.CloseAll(time.Now().UnixMilli(), "flatten", b.costs)
	b.onFills(fills)
	b.event("info", fmt.Sprintf("⏹ закрыто вручную: %d позиций по рынку, бот на паузе", len(fills)), true)
	return b.save()
}

func (b *Bot) planText() []string {
	a := b.st.Account
	lines := []string{fmt.Sprintf("%s · %s · equity %.2f · позиций %d · ожидают входа %d", b.spec.Kind, b.st.Desired,
		a.Equity(), len(a.Positions), len(a.Pending))}
	syms := append([]string(nil), b.syms...)
	sort.Strings(syms)
	for _, s := range syms {
		sc, ok := b.st.Scans[s]
		if !ok {
			lines = append(lines, fmt.Sprintf("%-9s ещё не считали", s))
			continue
		}
		at := time.UnixMilli(sc.At).UTC().Format("15:04")
		switch {
		case sc.Sig != nil:
			l := fmt.Sprintf("%-9s %s %s %s ур %.6g×%d стоп %.6g тейк %.6g RR %.2f", s, at, setupName(sc.Sig.Kind+b.bp.Mode),
				side(sc.Sig.Side), sc.Sig.Level, sc.Sig.Touches, sc.Sig.Stop, sc.Sig.Target, sc.Sig.RR)
			if b.flavor == flavorFlow {
				l = fmt.Sprintf("%-9s %s %s %s ур %.6g×%d стоп %.6g тейк %.6g", s, at, setupName(sc.Sig.Kind),
					side(sc.Sig.Side), sc.Sig.Level, sc.Sig.Touches, sc.Sig.Stop, sc.Sig.Target)
			}
			if sc.Note != "" {
				l += " — " + sc.Note
			}
			lines = append(lines, l)
		case sc.Note != "":
			lines = append(lines, fmt.Sprintf("%-9s %s %s", s, at, sc.Note))
		default:
			lines = append(lines, fmt.Sprintf("%-9s %s %.6g нет сетапа", s, at, sc.Close))
		}
	}
	lines = append(lines, b.summary())
	return lines
}

func (b *Bot) Plan() any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return map[string]any{"day": time.Now().UTC().Format("2006-01-02"), "preview": true, "accepted": false,
		"paused": b.st.Desired == "paused", "equity": b.st.Account.Equity(), "book": []string{}, "text": b.planText(),
		"computed_at": time.Now().UTC().Format(time.RFC3339)}
}

func (b *Bot) Positions() any {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.st.Account
	out := []map[string]any{}
	now := time.Now().UnixMilli()
	for _, p := range a.Positions {
		u := a.Unrealized(p)
		out = append(out, map[string]any{"symbol": p.Sym, "n": p.Qty * p.Entry, "opened": time.UnixMilli(p.Opened).UTC().Format("2006-01-02"),
			"days": int((now - p.Opened) / 86_400_000), "funding": p.Funding, "fees": -p.Fees, "pnl": u,
			"text": fmt.Sprintf("%-9s %s %.6g @ %.6g стоп %.6g тейк %.6g %+.2f USDT %s", p.Sym, side(p.Side), p.Qty, p.Entry,
				p.Stop, p.Take, u, hours(now-p.Opened))})
	}
	for _, o := range a.Pending {
		out = append(out, map[string]any{"symbol": o.Sym, "n": o.Qty * o.Ref, "pnl": 0.0,
			"text": fmt.Sprintf("%-9s %s %.6g ждёт входа (≈%.6g)", o.Sym, side(o.Side), o.Qty, o.Ref)})
	}
	return out
}

func (b *Bot) Report() any {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.st.Account
	eq := a.Equity()
	days := make([]string, 0, len(a.Daily))
	for d := range a.Daily {
		days = append(days, d)
	}
	sort.Strings(days)
	start := b.st.Started.UTC().Format("2006-01-02")
	n := int(time.Since(b.st.Started).Hours()/24) + 1
	curve := [][2]any{}
	for _, d := range days[max(0, len(days)-60):] {
		curve = append(curve, [2]any{d, a.Daily[d]})
	}
	ret := (eq/a.Capital0 - 1) * 100
	annual := 0.0
	if n >= 7 {
		annual = ret * 365 / float64(n)
	}
	s := a.Stats(0)
	pf := "—"
	if s.PF > 0 && !math.IsInf(s.PF, 0) {
		pf = fmt.Sprintf("%.2f", s.PF)
	} else if math.IsInf(s.PF, 1) {
		pf = "∞"
	}
	text := []string{
		fmt.Sprintf("сделок %d · win %.0f%% · PF %s · средний %+.2fR", s.N, s.WinRate*100, pf, s.AvgR),
		fmt.Sprintf("net %+.2f USDT · комиссии %.2f · funding %+.4f · худшая серия %d", s.Net, s.Fees, s.Funding, s.Worst),
		fmt.Sprintf("средняя позиция %s · открыто сейчас %d", hours(int64(s.AvgHoldH*3.6e6)), len(a.Positions)),
	}
	by := map[string][2]float64{}
	for _, t := range a.Trades {
		x := by[t.Setup]
		x[0]++
		x[1] += t.PnL
		by[t.Setup] = x
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		text = append(text, fmt.Sprintf("%s: %d сделок, %+.2f USDT", setupName(k), int(by[k][0]), by[k][1]))
	}
	if s.N > 0 && s.N < 30 {
		text = append(text, "мало данных: меньше 30 сделок")
	}
	last := a.Trades[max(0, len(a.Trades)-5):]
	for i := len(last) - 1; i >= 0; i-- {
		t := last[i]
		text = append(text, fmt.Sprintf("%s %-9s %s %s %+.2f (%+.2fR)", time.UnixMilli(t.Closed).UTC().Format("02.01 15:04"),
			t.Sym, side(t.Side), whyName(t.Why), t.PnL, t.R))
	}
	return map[string]any{"start": start, "days": n, "capital0": a.Capital0, "equity": eq, "return_pct": ret,
		"annual_pct": annual, "max_dd_pct": a.MaxDD * 100, "funding": s.Funding, "basis": 0.0, "fees": -s.Fees,
		"active_days": len(days), "curve": curve, "text": text}
}

func (b *Bot) Events(since int64, n int) []engine.Event { return b.st.Events.Since(since, n) }

func (b *Bot) Trades(n int) any {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 {
		n = 20
	}
	t := b.st.Account.Trades
	return t[max(0, len(t)-n):]
}
