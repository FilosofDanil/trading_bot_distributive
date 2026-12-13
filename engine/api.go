package engine

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Strategy is GET /v1/strategies (docs/runner_api.md).
type Strategy struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Mode          string   `json:"mode"`
	State         string   `json:"state"`
	Desired       string   `json:"desired"`
	OpenPositions int      `json:"open_positions"`
	Book          []string `json:"book"`
	Symbols       []string `json:"symbols,omitempty"`
	Capital0      float64  `json:"capital0"`
	Equity        float64  `json:"equity"`
	PnlTotal      float64  `json:"pnl_total"`
	PnlToday      float64  `json:"pnl_today"`
	LastRunDay    *string  `json:"last_run_day"`
	LastRunAt     *string  `json:"last_run_at"`
	NextRunAt     *string  `json:"next_run_at"`
	LastError     *string  `json:"last_error"`
	Kind          string   `json:"kind,omitempty"`
	Rev           int      `json:"rev,omitempty"`
}

// Event is one line of a bot's journal.
type Event struct {
	Seq    int64  `json:"seq"`
	TS     string `json:"ts"`
	Level  string `json:"level"`
	Msg    string `json:"msg"`
	Notify bool   `json:"notify"`
}

// SeqBase keeps event numbers growing across the revisions of one name (control remembers the last seq per id).
func SeqBase(rev int) int64 { return int64(rev) * 1_000_000_000_000 }

// Events is a bounded journal; it is part of a bot's saved state.
type Events struct {
	mu   sync.Mutex
	Base int64   `json:"base"`
	Next int64   `json:"next"`
	List []Event `json:"list"`
	Keep int     `json:"-"`
}

// Add appends an event and returns it.
func (e *Events) Add(level, msg string, notify bool) Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Next <= e.Base {
		e.Next = e.Base + 1
	}
	ev := Event{Seq: e.Next, TS: time.Now().UTC().Format(time.RFC3339), Level: level, Msg: msg, Notify: notify}
	e.Next++
	e.List = append(e.List, ev)
	keep := e.Keep
	if keep == 0 {
		keep = 300
	}
	if len(e.List) > keep {
		e.List = append(e.List[:0:0], e.List[len(e.List)-keep:]...)
	}
	return ev
}

// Since is /events: seq > since (oldest first), or the last n when since < 0.
func (e *Events) Since(since int64, n int) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n <= 0 {
		n = 20
	}
	n = min(n, 200)
	out := []Event{}
	if since < 0 {
		l := e.List
		if len(l) > n {
			l = l[len(l)-n:]
		}
		return append(out, l...)
	}
	for _, ev := range e.List {
		if ev.Seq > since {
			out = append(out, ev)
			if len(out) == n {
				break
			}
		}
	}
	return out
}

// Errors are the last k error events (for /v1/health).
func (e *Events) Errors(k int) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Event
	for i := len(e.List) - 1; i >= 0 && len(out) < k; i-- {
		if e.List[i].Level == "error" {
			out = append(out, e.List[i])
		}
	}
	return out
}

// BotAPI is what an in-process bot answers; BotHandler turns it into the runner API.
type BotAPI interface {
	Strategy() Strategy
	SetDesired(desired string, by int64, reason string) Strategy
	RunNow() error
	Flatten(by int64) error
	Plan() any
	Positions() any
	Report() any
	Events(since int64, n int) []Event
	Trades(n int) any
}

// BotHandler serves /v1/strategies[/<id>/<op>] for one bot (the manager has already checked the token and routed by
// name; the id in the path is not checked again).
func BotHandler(b BotAPI) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) == 2 && parts[0] == "v1" && parts[1] == "strategies" {
			writeJSON(w, 200, []Strategy{b.Strategy()})
			return
		}
		if len(parts) != 4 || parts[0] != "v1" || parts[1] != "strategies" {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		op := parts[3]
		var body struct {
			By      int64  `json:"by"`
			Reason  string `json:"reason"`
			Confirm bool   `json:"confirm"`
		}
		if r.Method == http.MethodPost && r.Body != nil {
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body)
		}
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && (op == "pause" || op == "resume"):
			d := "running"
			if op == "pause" {
				d = "paused"
			}
			writeJSON(w, 200, map[string]any{"ok": true, "strategy": b.SetDesired(d, body.By, body.Reason)})
		case r.Method == http.MethodPost && op == "run":
			if err := b.RunNow(); err != nil {
				writeJSON(w, 409, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "started": true, "preview": true})
		case r.Method == http.MethodPost && op == "flatten":
			if !body.Confirm {
				writeJSON(w, 400, map[string]string{"error": `"confirm": true required`})
				return
			}
			if err := b.Flatten(body.By); err != nil {
				writeJSON(w, 409, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true})
		case r.Method == http.MethodGet && op == "plan":
			writeJSON(w, 200, b.Plan())
		case r.Method == http.MethodGet && op == "positions":
			writeJSON(w, 200, b.Positions())
		case r.Method == http.MethodGet && op == "report":
			writeJSON(w, 200, b.Report())
		case r.Method == http.MethodGet && op == "trades":
			n, _ := strconv.Atoi(q.Get("n"))
			writeJSON(w, 200, b.Trades(n))
		case r.Method == http.MethodGet && op == "events":
			since := int64(-1)
			if s := q.Get("since"); s != "" {
				since, _ = strconv.ParseInt(s, 10, 64)
			}
			n, _ := strconv.Atoi(q.Get("n"))
			writeJSON(w, 200, b.Events(since, n))
		default:
			writeJSON(w, 404, map[string]string{"error": "not found"})
		}
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Str is a pointer to a copy of s (nil for "").
func Str(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
