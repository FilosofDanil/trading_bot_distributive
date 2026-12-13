// Package paper is the simulated futures account of a bot: entries at the live price after a latency, slippage and
// taker fees; stops that fire on the price or on a wick between two updates and fill at the worse of the stop and
// the price (a gap costs what it costs); takes as resting limits (maker fee); time stops; the real funding rate every
// 8 h; the exchange lot step and minimum notional. No orders are ever sent.
package paper

import (
	"fmt"
	"math"
	"sort"
	"time"

	"engine/market"
)

// Costs model the exchange.
type Costs struct {
	Taker     float64 // fraction (0.0005 = 0.05 %)
	Maker     float64
	Slip      float64 // fraction of the price lost on every market fill
	LatencyMs int64   // a market order fills at the first price this long after the decision
}

// Order is an entry the strategy asks for.
type Order struct {
	Sym, Side  string // long | short
	Qty        float64
	Stop, Take float64
	HoldMs     int64 // time stop after the fill (0 = none)
	Setup      string
	Reason     string
	At         int64 // decision time, ms
	ExpireMs   int64 // drop the order when it has not filled by then (0 = 60 s after At)
}

// Position is an open position.
type Position struct {
	ID       int64   `json:"id"`
	Sym      string  `json:"sym"`
	Side     string  `json:"side"`
	Qty      float64 `json:"qty"`
	Entry    float64 `json:"entry"`
	Stop     float64 `json:"stop"`
	Take     float64 `json:"take"`
	Opened   int64   `json:"opened"`
	Deadline int64   `json:"deadline,omitempty"`
	Fees     float64 `json:"fees"`
	Funding  float64 `json:"funding"`
	Setup    string  `json:"setup,omitempty"`
	Reason   string  `json:"reason,omitempty"`
	Signal   float64 `json:"signal"` // the price the decision saw
}

// Trade is a closed position.
type Trade struct {
	Position
	Exit   float64 `json:"exit"`
	Closed int64   `json:"closed"`
	Why    string  `json:"why"` // stop | take | time | flatten | retire
	Gross  float64 `json:"gross"`
	PnL    float64 `json:"pnl"` // net: gross - fees + funding
	R      float64 `json:"r"`
}

// Fill is what happened on a tick (for the bot's events).
type Fill struct {
	Kind   string // open | close | skip
	Pos    Position
	Trade  *Trade
	Detail string
}

// Account is the whole simulated book; it is the persisted state.
type Account struct {
	Capital0  float64            `json:"capital0"`
	Realized  float64            `json:"realized"` // net PnL of closed trades + funding of open ones already paid
	Positions []*Position        `json:"positions"`
	Pending   []*PendingOrder    `json:"pending"`
	Trades    []Trade            `json:"trades"`
	Daily     map[string]float64 `json:"daily"` // UTC day -> equity at its end (the last update of the day)
	Peak      float64            `json:"peak"`
	MaxDD     float64            `json:"max_dd"` // fraction, on the equity marks
	NextID    int64              `json:"next_id"`
	FundingAt int64              `json:"funding_at"` // last funding time applied
	last      map[string]market.Tick
}

// PendingOrder is an entry waiting for its first price.
type PendingOrder struct {
	Order
	NotBefore int64   `json:"not_before"`
	Expire    int64   `json:"expire"`
	Ref       float64 `json:"ref"` // the price the decision saw
}

func New(capital float64) *Account {
	return &Account{Capital0: capital, Daily: map[string]float64{}, Peak: capital, NextID: 1}
}

// Fix fills the maps after a load.
func (a *Account) Fix() {
	if a.Daily == nil {
		a.Daily = map[string]float64{}
	}
	if a.NextID == 0 {
		a.NextID = 1
	}
	if a.Peak == 0 {
		a.Peak = a.Capital0
	}
}

func dir(side string) float64 {
	if side == "short" {
		return -1
	}
	return 1
}

// Busy reports whether sym has a position or a pending entry.
func (a *Account) Busy(sym string) bool {
	for _, p := range a.Positions {
		if p.Sym == sym {
			return true
		}
	}
	for _, o := range a.Pending {
		if o.Sym == sym {
			return true
		}
	}
	return false
}

// Open counts positions + pending entries.
func (a *Account) Open() int { return len(a.Positions) + len(a.Pending) }

// Exposure is the notional of positions + pending entries at their reference prices.
func (a *Account) Exposure() float64 {
	n := 0.0
	for _, p := range a.Positions {
		n += p.Qty * p.Entry
	}
	for _, o := range a.Pending {
		n += o.Qty * o.Ref
	}
	return n
}

// LastClosed is when sym last closed a trade (0 = never).
func (a *Account) LastClosed(sym string) int64 {
	for i := len(a.Trades) - 1; i >= 0; i-- {
		if a.Trades[i].Sym == sym {
			return a.Trades[i].Closed
		}
	}
	return 0
}

// Place queues an entry; it fills at the first tick at least LatencyMs after o.At.
func (a *Account) Place(o Order, ref float64, c Costs) {
	exp := o.ExpireMs
	if exp == 0 {
		exp = o.At + 60_000
	}
	a.Pending = append(a.Pending, &PendingOrder{Order: o, NotBefore: o.At + c.LatencyMs, Expire: exp, Ref: ref})
}

// Equity is capital + realized + the open positions at the last prices.
func (a *Account) Equity() float64 {
	e := a.Capital0 + a.Realized
	for _, p := range a.Positions {
		if t, ok := a.last[p.Sym]; ok {
			e += dir(p.Side) * (t.Price - p.Entry) * p.Qty
		}
		e -= p.Fees // entry fee is paid; it is in Realized only once the trade closes
	}
	return e
}

// Unrealized is the open PnL of one position at the last price.
func (a *Account) Unrealized(p *Position) float64 {
	t, ok := a.last[p.Sym]
	if !ok {
		return 0
	}
	return dir(p.Side)*(t.Price-p.Entry)*p.Qty - p.Fees + p.Funding
}

func roundStep(q, step float64) float64 {
	if step <= 0 {
		return q
	}
	return math.Floor(q/step+1e-9) * step
}

// Size is the quantity for a notional under the exchange rules: at least the minimum notional (rounded up a step),
// error when even that is above maxNotional.
func Size(notional, price float64, r market.Rules, maxNotional float64) (float64, error) {
	if price <= 0 {
		return 0, fmt.Errorf("no price")
	}
	q := roundStep(notional/price, r.Step)
	if q < r.MinQty {
		q = r.MinQty
	}
	if q*price < r.MinNotional {
		q = roundStep(r.MinNotional/price, r.Step) + r.Step
		if r.Step <= 0 {
			q = r.MinNotional / price
		}
	}
	if q <= 0 {
		return 0, fmt.Errorf("quantity rounds to 0")
	}
	if maxNotional > 0 && q*price > maxNotional*1.0001 {
		return 0, fmt.Errorf("the exchange minimum (%.2f USDT) is above the per-trade cap %.2f", q*price, maxNotional)
	}
	return q, nil
}

// OnTick moves the book on a price update.
func (a *Account) OnTick(t market.Tick, c Costs) []Fill {
	if a.last == nil {
		a.last = map[string]market.Tick{}
	}
	prev, seen := a.last[t.Sym]
	a.last[t.Sym] = t
	var fills []Fill

	// pending entries: a market order at the first price after the latency
	keep := a.Pending[:0]
	for _, o := range a.Pending {
		if o.Sym != t.Sym {
			keep = append(keep, o)
			continue
		}
		if t.At > o.Expire {
			fills = append(fills, Fill{Kind: "skip", Pos: Position{Sym: o.Sym, Side: o.Side, Setup: o.Setup},
				Detail: "no price before the order expired"})
			continue
		}
		if t.At < o.NotBefore {
			keep = append(keep, o)
			continue
		}
		d := dir(o.Side)
		px := t.Price * (1 + d*c.Slip)
		if d*(px-o.Stop) <= 0 || d*(o.Take-px) <= 0 {
			fills = append(fills, Fill{Kind: "skip", Pos: Position{Sym: o.Sym, Side: o.Side, Setup: o.Setup},
				Detail: fmt.Sprintf("price %.6g already beyond the stop %.6g or the take %.6g", px, o.Stop, o.Take)})
			continue
		}
		p := &Position{ID: a.NextID, Sym: o.Sym, Side: o.Side, Qty: o.Qty, Entry: px, Stop: o.Stop, Take: o.Take,
			Opened: t.At, Fees: px * o.Qty * c.Taker, Setup: o.Setup, Reason: o.Reason, Signal: o.Ref}
		if o.HoldMs > 0 {
			p.Deadline = t.At + o.HoldMs
		}
		a.NextID++
		a.Positions = append(a.Positions, p)
		fills = append(fills, Fill{Kind: "open", Pos: *p})
	}
	a.Pending = keep

	// exits: the range since the previous update of the same bar catches wicks between updates
	// (after a restart the first update counts with its price only: the bar's extremes may predate the book)
	hi, lo := t.Price, t.Price
	switch {
	case seen && prev.BarOpen == t.BarOpen:
		if t.High > prev.High {
			hi = math.Max(hi, t.High)
		}
		if t.Low < prev.Low {
			lo = math.Min(lo, t.Low)
		}
	case seen: // a new bar: its extremes so far all came after the previous update
		hi, lo = math.Max(hi, t.High), math.Min(lo, t.Low)
	}
	open := a.Positions[:0]
	for _, p := range a.Positions {
		if p.Sym != t.Sym || p.Opened == t.At {
			open = append(open, p)
			continue
		}
		d := dir(p.Side)
		var why string
		var px float64
		adverse, favour := lo, hi
		if d < 0 {
			adverse, favour = hi, lo
		}
		switch {
		case d*(adverse-p.Stop) <= 0: // stop first when both are inside the range (conservative)
			why = "stop"
			px = p.Stop
			if d*(t.Price-p.Stop) < 0 {
				px = t.Price // gapped through: fill at the price
			}
			px *= 1 - d*c.Slip
		case p.Take > 0 && d*(favour-p.Take) > 0: // a resting limit fills once price trades through it
			why = "take"
			px = p.Take
		case p.Deadline > 0 && t.At >= p.Deadline:
			why = "time"
			px = t.Price * (1 - d*c.Slip)
		}
		if why == "" {
			open = append(open, p)
			continue
		}
		fee := c.Taker
		if why == "take" {
			fee = c.Maker
		}
		tr := a.close(p, px, t.At, why, fee)
		fills = append(fills, Fill{Kind: "close", Pos: *p, Trade: tr})
	}
	a.Positions = open
	a.mark(t.At)
	return fills
}

func (a *Account) close(p *Position, px float64, at int64, why string, feeRate float64) *Trade {
	d := dir(p.Side)
	gross := d * (px - p.Entry) * p.Qty
	fees := p.Fees + px*p.Qty*feeRate
	pnl := gross - fees + p.Funding
	risk := math.Abs(p.Entry-p.Stop) * p.Qty
	r := 0.0
	if risk > 0 {
		r = pnl / risk
	}
	pp := *p
	pp.Fees = fees
	tr := Trade{Position: pp, Exit: px, Closed: at, Why: why, Gross: gross, PnL: pnl, R: r}
	a.Trades = append(a.Trades, tr)
	a.Realized += gross - fees // funding was added to Realized when it was paid
	return &a.Trades[len(a.Trades)-1]
}

// CloseAll closes every position at the last price (market, taker) and drops the pending entries.
func (a *Account) CloseAll(at int64, why string, c Costs) []Fill {
	var fills []Fill
	for _, p := range a.Positions {
		t, ok := a.last[p.Sym]
		px := p.Entry
		if ok {
			px = t.Price
		}
		px *= 1 - dir(p.Side)*c.Slip
		tr := a.close(p, px, at, why, c.Taker)
		fills = append(fills, Fill{Kind: "close", Pos: *p, Trade: tr})
	}
	a.Positions = nil
	a.Pending = nil
	a.mark(at)
	return fills
}

// ApplyFunding charges one funding payment: longs pay a positive rate, shorts receive it.
func (a *Account) ApplyFunding(at int64, prem map[string]market.Premium) float64 {
	total := 0.0
	for _, p := range a.Positions {
		pr, ok := prem[p.Sym]
		if !ok || pr.Mark <= 0 {
			continue
		}
		pay := -dir(p.Side) * pr.Rate * pr.Mark * p.Qty
		p.Funding += pay
		a.Realized += pay
		total += pay
	}
	a.FundingAt = at
	a.mark(at)
	return total
}

func (a *Account) mark(at int64) {
	e := a.Equity()
	if a.Daily == nil {
		a.Daily = map[string]float64{}
	}
	a.Daily[time.UnixMilli(at).UTC().Format("2006-01-02")] = e
	if len(a.Daily) > 400 {
		days := make([]string, 0, len(a.Daily))
		for d := range a.Daily {
			days = append(days, d)
		}
		sort.Strings(days)
		for _, d := range days[:len(days)-400] {
			delete(a.Daily, d)
		}
	}
	if e > a.Peak {
		a.Peak = e
	}
	if a.Peak > 0 {
		a.MaxDD = math.Max(a.MaxDD, (a.Peak-e)/a.Peak)
	}
}

// Stats summarise the closed trades.
type Stats struct {
	N, Wins            int
	Net, Fees, Funding float64
	GrossWin, GrossLos float64
	PF, WinRate, AvgR  float64
	AvgHoldH           float64
	Worst              int // longest losing streak
}

func (a *Account) Stats(since int64) Stats {
	var s Stats
	streak := 0
	sumR, hold := 0.0, 0.0
	for _, t := range a.Trades {
		if t.Closed < since {
			continue
		}
		s.N++
		s.Net += t.PnL
		s.Fees += t.Fees
		s.Funding += t.Funding
		sumR += t.R
		hold += float64(t.Closed-t.Opened) / 3.6e6
		if t.PnL > 0 {
			s.Wins++
			s.GrossWin += t.PnL
			streak = 0
		} else {
			s.GrossLos -= t.PnL
			streak++
			s.Worst = max(s.Worst, streak)
		}
	}
	if s.N > 0 {
		s.WinRate = float64(s.Wins) / float64(s.N)
		s.AvgR = sumR / float64(s.N)
		s.AvgHoldH = hold / float64(s.N)
	}
	switch {
	case s.GrossLos > 0:
		s.PF = s.GrossWin / s.GrossLos
	case s.GrossWin > 0:
		s.PF = math.Inf(1)
	}
	return s
}
