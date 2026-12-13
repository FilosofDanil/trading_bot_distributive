// Package market is the shared Binance USD-M market data of every bot in the engine: one combined websocket for
// all kline streams (ref-counted subscriptions: bots with the same symbols share them), closed candles kept in
// bounded series, REST backfill at subscribe and after gaps, exchange rules and funding rates with caches.
package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	DefaultREST = "https://fapi.binance.com"
	// Binance routes USD-M market streams (kline, aggTrade, markPrice) under /market now; the legacy /stream still
	// accepts the subscription but sent no kline at all in a live test on 2026-12-13. It stays as the fallback.
	DefaultWS = "wss://fstream.binance.com/market/stream"
	LegacyWS  = "wss://fstream.binance.com/stream"
)

// IntervalMs is the length of the supported kline intervals.
var IntervalMs = map[string]int64{"1m": 60_000, "5m": 300_000, "15m": 900_000, "1h": 3_600_000, "4h": 14_400_000,
	"1d": 86_400_000}

// Candle is one kline.
type Candle struct {
	OpenTime, CloseTime                      int64
	Open, High, Low, Close, Volume, TakerBuy float64
}

// Tick is the live price of a symbol (from the kline updates, ~4 a second while it trades). High and Low are the
// extremes of the forming bar of the tick interval so far: a stop between two updates is still seen.
type Tick struct {
	Sym       string
	At        int64 // local receive time, ms
	Price     float64
	High, Low float64
	BarOpen   int64
}

// Event goes to a subscriber: a closed candle or a tick.
type Event struct {
	Sym, Interval string
	Closed        *Candle
	Tick          *Tick
}

// Rules are the exchange filters of a symbol.
type Rules struct {
	Tick, Step, MinQty, MinNotional float64
	Trading                         bool
}

type key struct{ sym, iv string }

func (k key) stream() string { return strings.ToLower(k.sym) + "@kline_" + k.iv }

type series struct {
	bars []Candle // closed, oldest first, at most keep
	keep int
	cur  Candle // forming bar (from the stream)
}

// Sub is one bot's subscription.
type Sub struct {
	C    chan Event
	hub  *Hub
	keys []key
	syms map[string]bool
	ivs  map[string]bool
	once sync.Once
}

// Hub owns the market data.
type Hub struct {
	REST string
	WS   []string // tried in turn
	HTTP *http.Client
	Now  func() time.Time

	mu       sync.Mutex
	series   map[key]*series
	refs     map[key]int
	subs     map[*Sub]bool
	changed  chan struct{}
	rules    map[string]Rules
	rulesAt  time.Time
	rulesMu  sync.Mutex
	msgs     int64
	lastMsg  time.Time
	connOK   bool
	lastErr  string
	conns    int
	backfill chan key
}

// New makes a hub on the public Binance endpoints (ENGINE_REST / ENGINE_WS may override them in main).
func New() *Hub {
	return &Hub{REST: DefaultREST, WS: []string{DefaultWS, LegacyWS}, HTTP: &http.Client{Timeout: 20 * time.Second},
		Now: time.Now, series: map[key]*series{}, refs: map[key]int{}, subs: map[*Sub]bool{},
		changed: make(chan struct{}, 1), backfill: make(chan key, 256)}
}

// Subscribe registers syms x intervals, backfills history (keep closed bars per series) and returns the event
// channel. Unknown intervals are an error.
func (h *Hub) Subscribe(ctx context.Context, syms, intervals []string, keep int) (*Sub, error) {
	s := &Sub{C: make(chan Event, 512), hub: h, syms: map[string]bool{}, ivs: map[string]bool{}}
	for _, iv := range intervals {
		if _, ok := IntervalMs[iv]; !ok {
			return nil, fmt.Errorf("interval %q is not supported", iv)
		}
		s.ivs[iv] = true
	}
	for _, sym := range syms {
		s.syms[sym] = true
		for _, iv := range intervals {
			s.keys = append(s.keys, key{sym, iv})
		}
	}
	var fresh []key
	h.mu.Lock()
	for _, k := range s.keys {
		h.refs[k]++
		se := h.series[k]
		if se == nil {
			se = &series{keep: keep}
			h.series[k] = se
		}
		if se.keep < keep {
			se.keep = keep
		}
		if len(se.bars) < min(keep, 1499) {
			fresh = append(fresh, k)
		}
	}
	h.subs[s] = true
	h.mu.Unlock()
	h.kick()
	// backfill in parallel (4 at a time: the REST weight stays far below the limit)
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	errs := make(chan error, len(fresh))
	for _, k := range fresh {
		wg.Add(1)
		go func(k key) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := h.load(ctx, k); err != nil {
				errs <- fmt.Errorf("%s %s: %w", k.sym, k.iv, err)
			}
		}(k)
	}
	wg.Wait()
	close(errs)
	var all []string
	for err := range errs {
		all = append(all, err.Error())
	}
	if len(all) > 0 {
		s.Close()
		return nil, errors.New(strings.Join(all, "; "))
	}
	return s, nil
}

// Close drops the subscription; series nobody reads any more are freed.
func (s *Sub) Close() {
	s.once.Do(func() {
		h := s.hub
		h.mu.Lock()
		delete(h.subs, s)
		for _, k := range s.keys {
			if h.refs[k]--; h.refs[k] <= 0 {
				delete(h.refs, k)
				delete(h.series, k)
			}
		}
		h.mu.Unlock()
		h.kick()
	})
}

func (h *Hub) kick() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// Bars returns a copy of the last n closed candles of a series (fewer when the series is shorter).
func (h *Hub) Bars(sym, iv string, n int) []Candle {
	h.mu.Lock()
	defer h.mu.Unlock()
	se := h.series[key{sym, iv}]
	if se == nil {
		return nil
	}
	b := se.bars
	if n < len(b) {
		b = b[len(b)-n:]
	}
	return append([]Candle(nil), b...)
}

// Last is the newest price seen for sym on any series (0 when none).
func (h *Hub) Last(sym string) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	best := int64(0)
	price := 0.0
	for k, se := range h.series {
		if k.sym == sym && se.cur.Close > 0 && se.cur.OpenTime >= best {
			best, price = se.cur.OpenTime, se.cur.Close
		}
	}
	return price
}

// Status is the connection state for /v1/health.
type Status struct {
	OK      bool      `json:"ok"`
	Streams int       `json:"streams"`
	Msgs    int64     `json:"msgs"`
	LastMsg time.Time `json:"last_msg"`
	Error   string    `json:"error,omitempty"`
}

func (h *Hub) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return Status{OK: h.connOK || len(h.refs) == 0, Streams: len(h.refs), Msgs: h.msgs, LastMsg: h.lastMsg,
		Error: h.lastErr}
}

// load fetches the history of one series and merges it.
func (h *Hub) load(ctx context.Context, k key) error {
	h.mu.Lock()
	se := h.series[k]
	if se == nil {
		h.mu.Unlock()
		return nil
	}
	limit := min(se.keep+2, 1500)
	h.mu.Unlock()
	bars, err := h.Klines(ctx, k.sym, k.iv, limit)
	if err != nil {
		return err
	}
	now := h.Now().UnixMilli()
	closed := bars[:0]
	for _, c := range bars {
		if c.CloseTime < now {
			closed = append(closed, c)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if se = h.series[k]; se != nil {
		se.merge(closed)
	}
	return nil
}

func (se *series) merge(add []Candle) {
	if len(add) == 0 {
		return
	}
	m := make(map[int64]Candle, len(se.bars)+len(add))
	for _, c := range se.bars {
		m[c.OpenTime] = c
	}
	for _, c := range add {
		m[c.OpenTime] = c
	}
	out := make([]Candle, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OpenTime < out[j].OpenTime })
	if len(out) > se.keep {
		out = out[len(out)-se.keep:]
	}
	se.bars = out
}

// push appends a closed candle; it reports a gap (the previous bar is missing).
func (se *series) push(c Candle, ms int64) (gap bool) {
	n := len(se.bars)
	if n > 0 {
		last := se.bars[n-1].OpenTime
		if c.OpenTime <= last {
			if c.OpenTime == last {
				se.bars[n-1] = c
			}
			return false
		}
		gap = c.OpenTime != last+ms
	}
	se.bars = append(se.bars, c)
	if len(se.bars) > se.keep {
		se.bars = append(se.bars[:0:0], se.bars[len(se.bars)-se.keep:]...)
	}
	return gap
}

// Run keeps the websocket connected with the current set of streams until ctx ends.
func (h *Hub) Run(ctx context.Context) {
	go h.backfiller(ctx)
	backoff := time.Second
	try := 0
	for ctx.Err() == nil {
		select { // the stream set is read right now: older change notices are already in it
		case <-h.changed:
		default:
		}
		streams := h.streams()
		if len(streams) == 0 {
			h.setConn(false, "")
			select {
			case <-ctx.Done():
				return
			case <-h.changed:
			}
			continue
		}
		base := h.WS[try%len(h.WS)]
		got, err := h.session(ctx, base, streams)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errResubscribe) {
			backoff = time.Second
			continue
		}
		h.setConn(false, fmt.Sprint(err))
		if got {
			backoff = time.Second
		} else {
			try++ // nothing came on this endpoint: try the other one next
		}
		log.Printf("market: ws %s: %v (reconnect in %s)", base, err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff + time.Duration(rand.Int63n(int64(time.Second)))):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

var errResubscribe = errors.New("stream set changed")

func (h *Hub) streams() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.refs))
	for k := range h.refs {
		out = append(out, k.stream())
	}
	sort.Strings(out)
	return out
}

func (h *Hub) setConn(ok bool, err string) {
	h.mu.Lock()
	h.connOK = ok
	if err != "" || ok {
		h.lastErr = err
	}
	h.mu.Unlock()
}

type klineMsg struct {
	Stream string `json:"stream"`
	Data   struct {
		// encoding/json matches keys case-insensitively: every key of the message needs its own field, or "e"
		// (a string) lands in E and "L" (an int) in l, and the whole message fails
		Type string `json:"e"`
		E    int64  `json:"E"`
		S    string `json:"s"`
		K    struct {
			T  int64  `json:"t"`
			CT int64  `json:"T"`
			I  string `json:"i"`
			O  string `json:"o"`
			C  string `json:"c"`
			H  string `json:"h"`
			L  string `json:"l"`
			V  string `json:"v"`
			TB string `json:"V"`
			X  bool   `json:"x"`
			F  int64  `json:"f"`
			LT int64  `json:"L"`
			N  int64  `json:"n"`
			Q  string `json:"q"`
			QB string `json:"Q"`
			B  string `json:"B"`
			S  string `json:"s"`
		} `json:"k"`
	} `json:"data"`
}

func (h *Hub) session(ctx context.Context, base string, streams []string) (got bool, err error) {
	u := base + "?streams=" + strings.Join(streams, "/")
	d := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, _, err := d.DialContext(ctx, u, nil)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	h.mu.Lock()
	h.conns++
	h.mu.Unlock()
	stop := make(chan struct{})
	defer close(stop)
	resub := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-stop:
			return
		case <-h.changed:
			time.Sleep(time.Second) // several bots starting together: one reconnect
			close(resub)
		}
		conn.Close()
	}()
	// backfill whatever closed while we were away
	h.mu.Lock()
	for k := range h.refs {
		select {
		case h.backfill <- k:
		default:
		}
	}
	h.mu.Unlock()
	log.Printf("market: ws connected (%d streams)", len(streams))
	for {
		quiet := 90 * time.Second
		if !got {
			quiet = 20 * time.Second // a live endpoint sends klines within a second; silence = try the other one
		}
		_ = conn.SetReadDeadline(time.Now().Add(quiet))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			select {
			case <-resub:
				return got, errResubscribe
			default:
			}
			return got, err
		}
		var m klineMsg
		if err := json.Unmarshal(raw, &m); err != nil || m.Data.K.I == "" {
			continue
		}
		if !got {
			got = true
			h.setConn(true, "")
		}
		h.onKline(m)
	}
}

func num(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func (h *Hub) onKline(m klineMsg) {
	k := m.Data.K
	c := Candle{OpenTime: k.T, CloseTime: k.CT, Open: num(k.O), High: num(k.H), Low: num(k.L), Close: num(k.C),
		Volume: num(k.V), TakerBuy: num(k.TB)}
	sym := m.Data.S
	kk := key{sym, k.I}
	now := h.Now().UnixMilli()

	h.mu.Lock()
	h.msgs++
	h.lastMsg = h.Now()
	se := h.series[kk]
	if se == nil {
		h.mu.Unlock()
		return
	}
	se.cur = c
	gap := false
	if k.X {
		gap = se.push(c, IntervalMs[k.I])
	}
	// the tick source of a symbol is its shortest subscribed interval
	tickIv := ""
	for kx := range h.refs {
		if kx.sym == sym && (tickIv == "" || IntervalMs[kx.iv] < IntervalMs[tickIv]) {
			tickIv = kx.iv
		}
	}
	var targets []*Sub
	for s := range h.subs {
		if s.syms[sym] {
			targets = append(targets, s)
		}
	}
	h.mu.Unlock()
	if gap {
		select {
		case h.backfill <- kk:
		default:
		}
	}
	for _, s := range targets {
		if k.X && s.ivs[k.I] {
			cc := c
			select { // a closed bar is not dropped unless the bot is stuck for 5 s
			case s.C <- Event{Sym: sym, Interval: k.I, Closed: &cc}:
			case <-time.After(5 * time.Second):
				log.Printf("market: subscriber stuck, closed %s %s dropped", sym, k.I)
			}
		}
		if k.I == tickIv {
			t := &Tick{Sym: sym, At: now, Price: c.Close, High: c.High, Low: c.Low, BarOpen: c.OpenTime}
			select { // ticks: only the latest matters
			case s.C <- Event{Sym: sym, Interval: k.I, Tick: t}:
			default:
			}
		}
	}
}

func (h *Hub) backfiller(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case k := <-h.backfill:
			lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := h.load(lctx, k); err != nil && ctx.Err() == nil {
				log.Printf("market: backfill %s %s: %v", k.sym, k.iv, err)
			}
			cancel()
		}
	}
}

func (h *Hub) get(ctx context.Context, path string, q url.Values, out any) error {
	u := h.REST + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d: %.200s", path, resp.StatusCode, body)
	}
	return json.Unmarshal(body, out)
}

// Klines is GET /fapi/v1/klines (the forming bar included).
func (h *Hub) Klines(ctx context.Context, sym, iv string, limit int) ([]Candle, error) {
	var rows [][]any
	q := url.Values{"symbol": {sym}, "interval": {iv}, "limit": {strconv.Itoa(limit)}}
	if err := h.get(ctx, "/fapi/v1/klines", q, &rows); err != nil {
		return nil, err
	}
	out := make([]Candle, 0, len(rows))
	for _, r := range rows {
		if len(r) < 10 {
			continue
		}
		f := func(i int) float64 {
			switch v := r[i].(type) {
			case string:
				return num(v)
			case float64:
				return v
			}
			return math.NaN()
		}
		out = append(out, Candle{OpenTime: int64(f(0)), Open: f(1), High: f(2), Low: f(3), Close: f(4),
			Volume: f(5), CloseTime: int64(f(6)), TakerBuy: f(9)})
	}
	return out, nil
}

// Rules returns the exchange filters of every USDT perpetual (cached for 6 h).
func (h *Hub) Rules(ctx context.Context) (map[string]Rules, error) {
	h.rulesMu.Lock()
	defer h.rulesMu.Unlock()
	if h.rules != nil && h.Now().Sub(h.rulesAt) < 6*time.Hour {
		return h.rules, nil
	}
	var info struct {
		Symbols []struct {
			Symbol       string `json:"symbol"`
			Status       string `json:"status"`
			ContractType string `json:"contractType"`
			Filters      []struct {
				Type     string `json:"filterType"`
				TickSize string `json:"tickSize"`
				StepSize string `json:"stepSize"`
				MinQty   string `json:"minQty"`
				Notional string `json:"notional"`
			} `json:"filters"`
		} `json:"symbols"`
	}
	if err := h.get(ctx, "/fapi/v1/exchangeInfo", nil, &info); err != nil {
		if h.rules != nil {
			return h.rules, nil // stale rules beat none
		}
		return nil, err
	}
	out := map[string]Rules{}
	for _, s := range info.Symbols {
		r := Rules{Trading: s.Status == "TRADING" && s.ContractType == "PERPETUAL"}
		for _, f := range s.Filters {
			switch f.Type {
			case "PRICE_FILTER":
				r.Tick = num(f.TickSize)
			case "LOT_SIZE":
				r.Step, r.MinQty = num(f.StepSize), num(f.MinQty)
			case "MIN_NOTIONAL":
				r.MinNotional = num(f.Notional)
			}
		}
		out[s.Symbol] = r
	}
	h.rules, h.rulesAt = out, h.Now()
	return out, nil
}

// Premium is the mark price and the funding rate due at the next funding time.
type Premium struct {
	Mark, Rate  float64
	NextFunding int64
}

// Premiums is GET /fapi/v1/premiumIndex for the given symbols (one call each, weight 1).
func (h *Hub) Premiums(ctx context.Context, syms []string) (map[string]Premium, error) {
	out := map[string]Premium{}
	for _, s := range syms {
		var p struct {
			Mark string `json:"markPrice"`
			Rate string `json:"lastFundingRate"`
			Next int64  `json:"nextFundingTime"`
		}
		if err := h.get(ctx, "/fapi/v1/premiumIndex", url.Values{"symbol": {s}}, &p); err != nil {
			return out, err
		}
		out[s] = Premium{Mark: num(p.Mark), Rate: num(p.Rate), NextFunding: p.Next}
	}
	return out, nil
}
