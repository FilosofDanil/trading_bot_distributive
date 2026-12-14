package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"engine/market"
)

// Instance is a running bot.
type Instance interface {
	Handler() http.Handler         // runner API of this bot (strategy id = the bot's name)
	Run(ctx context.Context) error // blocks until ctx ends, then saves
}

// Env is what a kind gets to build a bot.
type Env struct {
	Spec   Spec
	Dir    string // state folder of this revision (created)
	Hub    *market.Hub
	Notify func(text string)
}

// Kind is a strategy model compiled into the binary.
type Kind struct {
	Name    string // "swing.bounce"
	Title   string // RU, one line
	Help    string // RU, a few lines: what it trades and how
	Version string
	Params  []ParamDef
	Modes   []Mode // modes a new bot of this kind may use
	Max     int    // at most this many active bots of the kind (0 = no limit)
	Start   func(ctx context.Context, env Env) (Instance, error)
}

func (k *Kind) allows(m Mode) bool {
	for _, x := range k.Modes {
		if x == m {
			return true
		}
	}
	return false
}

// Config of the manager.
type Config struct {
	Root     string // /data/engine
	Hub      *market.Hub
	Version  string
	Token    func() string // CONTROL_TOKEN (read late: control may generate it)
	Reserved []string      // names taken by the other runners (bounce.density, funding.carry, ...)
	MaxBots  int
}

type running struct {
	spec   Spec
	kind   *Kind
	inst   atomic.Pointer[Instance]
	status atomic.Pointer[string] // "" ok, else why it is not running
	cancel context.CancelFunc
	done   chan struct{}
}

// Manager owns the bots.
type Manager struct {
	cfg     Config
	kinds   map[string]*Kind
	order   []string
	reg     *Registry
	started time.Time
	notify  atomic.Pointer[func(string)]
	errs    Events

	mu   sync.Mutex
	ctx  context.Context
	bots map[string]*running
}

// New opens the registry; nothing runs until Start.
func New(cfg Config, kinds ...*Kind) (*Manager, error) {
	if cfg.MaxBots == 0 {
		cfg.MaxBots = 20
	}
	reg, err := OpenRegistry(filepath.Join(cfg.Root, "bots.json"))
	if err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, kinds: map[string]*Kind{}, reg: reg, started: time.Now(), bots: map[string]*running{}}
	m.errs.Keep = 20
	for _, k := range kinds {
		for _, d := range k.Params {
			for _, c := range commonDefs {
				if d.Key == c.Key {
					return nil, fmt.Errorf("kind %s: parameter %q is a common setting of every bot", k.Name, d.Key)
				}
			}
		}
		m.kinds[k.Name] = k
		m.order = append(m.order, k.Name)
	}
	return m, nil
}

// Kinds in registration order.
func (m *Manager) Kinds() []*Kind {
	out := make([]*Kind, 0, len(m.order))
	for _, n := range m.order {
		out = append(out, m.kinds[n])
	}
	return out
}

// SetNotify sets where alerts go (control's Telegram).
func (m *Manager) SetNotify(f func(string)) { m.notify.Store(&f) }

func (m *Manager) alert(text string) {
	if f := m.notify.Load(); f != nil {
		(*f)(text)
	}
}

// Start launches every active bot; they stop when ctx ends.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.ctx = ctx
	m.mu.Unlock()
	specs := m.reg.Active()
	for _, s := range specs {
		m.launch(s)
	}
	log.Printf("engine: %d bot(s) started, %d kind(s): %s", len(specs), len(m.order), strings.Join(m.order, ", "))
}

// Wait blocks until every bot has stopped (after ctx ended) or the timeout passes.
func (m *Manager) Wait(timeout time.Duration) {
	m.mu.Lock()
	var dones []chan struct{}
	for _, r := range m.bots {
		dones = append(dones, r.done)
	}
	m.mu.Unlock()
	deadline := time.After(timeout)
	for _, d := range dones {
		select {
		case <-d:
		case <-deadline:
			log.Print("engine: bots did not stop in time")
			return
		}
	}
}

func (m *Manager) launch(s Spec) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil {
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	r := &running{spec: s, kind: m.kinds[s.Kind], cancel: cancel, done: make(chan struct{})}
	st := "запускается"
	r.status.Store(&st)
	m.bots[s.Name] = r
	go m.supervise(ctx, r)
}

// supervise builds and runs one bot: a failed start is retried, a panic restarts it with a backoff (at most 5
// times an hour, then it stays stopped until the next deploy or an edit).
func (m *Manager) supervise(ctx context.Context, r *running) {
	defer close(r.done)
	s := r.spec
	if r.kind == nil {
		msg := fmt.Sprintf("вид %s не скомпилирован в этой версии", s.Kind)
		r.status.Store(&msg)
		return
	}
	dir := s.Dir(m.cfg.Root)
	var crashes []time.Time
	backoff := 10 * time.Second
	for ctx.Err() == nil {
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					buf := make([]byte, 4096)
					buf = buf[:runtime.Stack(buf, false)]
					log.Printf("engine: %s panic: %v\n%s", s.Name, p, buf)
					err = fmt.Errorf("panic: %v", p)
				}
			}()
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			inst, err := r.kind.Start(ctx, Env{Spec: s, Dir: dir, Hub: m.cfg.Hub, Notify: m.alert})
			if err != nil {
				return fmt.Errorf("не запустился: %w", err)
			}
			r.inst.Store(&inst)
			ok := ""
			r.status.Store(&ok)
			return inst.Run(ctx)
		}()
		r.inst.Store(nil)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = fmt.Errorf("остановился сам")
		}
		msg := err.Error()
		r.status.Store(&msg)
		m.errs.Add("error", s.Name+": "+msg, false)
		now := time.Now()
		crashes = append(crashes, now)
		for len(crashes) > 0 && now.Sub(crashes[0]) > time.Hour {
			crashes = crashes[1:]
		}
		if len(crashes) > 5 {
			stop := msg + " — 5 перезапусков за час, бот остановлен до правки или деплоя"
			r.status.Store(&stop)
			m.alert(fmt.Sprintf("💥 engine: бот <b>%s</b> остановлен: %s", esc(s.Name), esc(msg)))
			return
		}
		if strings.HasPrefix(msg, "panic") {
			m.alert(fmt.Sprintf("💥 engine: бот <b>%s</b> упал (%s), перезапуск через %s", esc(s.Name), esc(msg), backoff))
		}
		log.Printf("engine: %s: %s (retry in %s)", s.Name, msg, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
}

// stop ends one bot and waits for it to save.
func (m *Manager) stop(name string, timeout time.Duration) {
	m.mu.Lock()
	r := m.bots[name]
	delete(m.bots, name)
	m.mu.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(timeout):
		log.Printf("engine: %s did not stop within %s", name, timeout)
	}
}

func (m *Manager) get(name string) *running {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bots[name]
}

func (m *Manager) names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.bots))
	for n := range m.bots {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ---- runner API of the whole engine (one control runner, every bot a strategy)

// Handler is the runner API of the engine.
func (m *Manager) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			writeJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		tok := ""
		if m.cfg.Token != nil {
			tok = m.cfg.Token()
		}
		if tok == "" {
			writeJSON(w, 503, map[string]string{"error": "CONTROL_TOKEN is not set"})
			return
		}
		if r.Header.Get("X-Control-Token") != tok {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case len(parts) == 2 && parts[0] == "v1" && parts[1] == "health":
			writeJSON(w, 200, m.health())
		case len(parts) == 2 && parts[0] == "v1" && parts[1] == "strategies":
			writeJSON(w, 200, m.Strategies())
		case len(parts) >= 4 && parts[0] == "v1" && parts[1] == "strategies":
			b := m.get(parts[2])
			if b == nil {
				writeJSON(w, 404, map[string]string{"error": "no bot " + parts[2]})
				return
			}
			ip := b.inst.Load()
			if ip == nil {
				writeJSON(w, 503, map[string]string{"error": "bot is not running: " + *b.status.Load()})
				return
			}
			(*ip).Handler().ServeHTTP(w, r)
		default:
			writeJSON(w, 404, map[string]string{"error": "not found"})
		}
	})
}

// Strategies lists every bot (a bot that is not running shows as state "error" with the reason).
func (m *Manager) Strategies() []Strategy {
	var out []Strategy
	for _, n := range m.names() {
		b := m.get(n)
		if b == nil {
			continue
		}
		out = append(out, m.strategyOf(b))
	}
	if out == nil {
		out = []Strategy{}
	}
	return out
}

func (m *Manager) strategyOf(b *running) Strategy {
	s := b.spec
	title := s.Kind
	if b.kind != nil {
		title = b.kind.Title
	}
	base := Strategy{ID: s.Name, Name: title, Mode: string(s.Mode), State: "error", Desired: "running",
		Book: []string{}, Capital0: s.Capital, Equity: s.Capital, Kind: s.Kind, Rev: s.Rev}
	ip := b.inst.Load()
	if ip == nil {
		why := *b.status.Load()
		if why == "запускается" {
			base.State = "busy"
		}
		base.LastError = Str(why)
		return base
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/strategies", nil)
	(*ip).Handler().ServeHTTP(rec, req)
	var list []Strategy
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list) == 0 {
		base.LastError = Str(fmt.Sprintf("bot API answered HTTP %d: %.200s", rec.Code, bytes.TrimSpace(rec.Body.Bytes())))
		return base
	}
	st := list[0]
	st.ID, st.Kind, st.Rev = s.Name, s.Kind, s.Rev
	if st.Book == nil {
		st.Book = []string{}
	}
	return st
}

func (m *Manager) health() map[string]any {
	hs := market.Status{OK: true}
	if m.cfg.Hub != nil {
		hs = m.cfg.Hub.Status()
	}
	var bErr *string
	if !hs.OK {
		bErr = Str(hs.Error)
	}
	errs := []map[string]string{}
	for _, e := range m.errs.Errors(5) {
		errs = append(errs, map[string]string{"ts": e.TS, "msg": e.Msg})
	}
	return map[string]any{"runner": "engine", "version": m.cfg.Version, "uptime_s": int64(time.Since(m.started).Seconds()),
		"mode": "paper", "now": time.Now().UTC().Format(time.RFC3339),
		"binance": map[string]any{"ok": hs.OK, "latency_ms": 0, "error": bErr}, "rss_mb": rssMB(),
		"busy": false, "errors": errs, "streams": hs.Streams, "ws_msgs": hs.Msgs}
}

// rssMB is the resident memory of the process (Linux), else the Go heap.
func rssMB() float64 {
	if raw, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(l, "VmRSS:") {
				f := strings.Fields(l)
				if len(f) >= 2 {
					kb, _ := strconv.ParseFloat(f[1], 64)
					return kb / 1024
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.Sys) / (1 << 20)
}

// ---- lifecycle

// common settings of every bot (not kind parameters)
var commonDefs = []ParamDef{
	{Key: "mode", Type: Enum, Default: "paper", Choices: []string{"paper", "live"}, Help: "paper — без ордеров, live — реальные ордера"},
	{Key: "capital", Type: Float, Default: 100.0, Min: 10, Max: 1_000_000, Help: "стартовый капитал бота, USDT"},
	{Key: "notify", Type: Enum, Default: "closes", Choices: []string{"none", "closes", "all"}, Help: "что слать в Telegram: ничего, закрытия сделок, всё (входы, сигналы)"},
}

const errUnchanged = "ничего не изменилось"

// CreateReq is /newbot, /clonebot, /editbot.
type CreateReq struct {
	Name   string
	Kind   string            // "" = keep (edit, clone)
	From   string            // clone: the source bot; edit: the bot itself
	Set    map[string]string // key=value (common and kind parameters)
	By     int64
	Edit   bool
	Reason string
}

// Create validates and starts a bot (new, clone or edit). It returns the new spec and the old one when edited.
func (m *Manager) Create(req CreateReq) (Spec, *Spec, error) {
	name := strings.ToLower(strings.TrimSpace(req.Name))
	if !nameRe.MatchString(name) {
		return Spec{}, nil, fmt.Errorf("имя %q: латиница в нижнем регистре, цифры, точка, дефис; 2–32 символа, первая — буква", req.Name)
	}
	var base *Spec
	if req.From != "" {
		b, ok := m.reg.Get(req.From)
		if !ok {
			return Spec{}, nil, fmt.Errorf("нет бота %s", req.From)
		}
		base = &b
	}
	if !req.Edit {
		if _, ok := m.reg.Get(name); ok {
			return Spec{}, nil, fmt.Errorf("бот %s уже есть (изменить: /editbot %s ключ=значение)", name, name)
		}
		for _, r := range m.cfg.Reserved {
			if strings.EqualFold(r, name) {
				return Spec{}, nil, fmt.Errorf("имя %s занято другим раннером", name)
			}
		}
		if len(m.reg.Active()) >= m.cfg.MaxBots {
			return Spec{}, nil, fmt.Errorf("уже %d ботов — это предел (ENGINE_MAX_BOTS)", m.cfg.MaxBots)
		}
	}
	kindName := req.Kind
	if kindName == "" && base != nil {
		kindName = base.Kind
	}
	k := m.kinds[kindName]
	if k == nil {
		return Spec{}, nil, fmt.Errorf("нет вида %q (виды: %s)", kindName, strings.Join(m.order, ", "))
	}
	if base != nil && base.Kind != k.Name {
		return Spec{}, nil, fmt.Errorf("вид бота менять нельзя: создай нового (/newbot)")
	}
	// common settings
	set := map[string]string{}
	common := map[string]string{}
	for key, v := range req.Set {
		isCommon := false
		for _, d := range commonDefs {
			if d.Key == key {
				isCommon = true
			}
		}
		if isCommon {
			common[key] = v
		} else {
			set[key] = v
		}
	}
	cbase := Values{}
	if base != nil {
		cbase = Values{"mode": string(base.Mode), "capital": base.Capital, "notify": base.Notify}
	}
	cv, err := Expand(commonDefs, cbase, common)
	if err != nil {
		return Spec{}, nil, err
	}
	mode := Mode(cv.Str("mode"))
	if !k.allows(mode) {
		return Spec{}, nil, fmt.Errorf("режим %s для вида %s пока недоступен: исполнение ордеров этого вида не подключено "+
			"(live торгуют bounce.density и funding.carry, их настройки — переменные Railway)", mode, k.Name)
	}
	var pbase Values
	if base != nil {
		pbase = base.Params
	}
	params, err := Expand(k.Params, pbase, set)
	if err != nil {
		return Spec{}, nil, err
	}
	if k.Max > 0 && !req.Edit {
		n := 0
		for _, s := range m.reg.Active() {
			if s.Kind == k.Name {
				n++
			}
		}
		if n >= k.Max {
			return Spec{}, nil, fmt.Errorf("ботов вида %s уже %d — предел для этого вида (каждый — отдельный процесс)", k.Name, k.Max)
		}
	}
	s := Spec{Name: name, Kind: k.Name, Mode: mode, Capital: cv.Float("capital"), Notify: cv.Str("notify"), Params: params,
		Code: k.Version, Created: time.Now().UTC(), CreatedBy: req.By, Note: req.Reason}
	s.Hash = specHash(s.Kind, s.Mode, s.Capital, s.Params)
	oldRev := 0
	var old *Spec
	if req.Edit {
		if base == nil {
			return Spec{}, nil, fmt.Errorf("нет бота %s", name)
		}
		if base.Hash == s.Hash && base.Notify == s.Notify {
			return Spec{}, nil, errors.New(errUnchanged)
		}
		old, oldRev = base, base.Rev
		m.flattenAndStop(name)
	}
	s, err = m.reg.Create(s, oldRev, "заменён ревизией (правка)")
	if err != nil {
		if req.Edit { // the old revision is still the active one: bring it back
			m.launch(*old)
		}
		return Spec{}, nil, err
	}
	m.launch(s)
	return s, old, nil
}

// Retire stops a bot for good (its history stays on /data).
func (m *Manager) Retire(name, why string) (Spec, error) {
	if _, ok := m.reg.Get(name); !ok {
		return Spec{}, fmt.Errorf("нет бота %s", name)
	}
	m.flattenAndStop(name)
	return m.reg.Retire(name, why)
}

// flattenAndStop closes the paper book of a bot (so its record ends with real exits) and stops it.
func (m *Manager) flattenAndStop(name string) {
	if b := m.get(name); b != nil {
		if ip := b.inst.Load(); ip != nil {
			req := httptest.NewRequest(http.MethodPost, "/v1/strategies/"+name+"/flatten",
				strings.NewReader(`{"confirm": true, "by": 0}`))
			rec := httptest.NewRecorder()
			(*ip).Handler().ServeHTTP(rec, req)
			if rec.Code == 200 {
				time.Sleep(2 * time.Second) // child runners close in the background
			}
		}
	}
	m.stop(name, 30*time.Second)
}

// Registry is the bot registry (read only for callers).
func (m *Manager) Registry() *Registry { return m.reg }

// Kind by name.
func (m *Manager) Kind(name string) *Kind { return m.kinds[name] }

// Status of a running bot: "" ok, else why not.
func (m *Manager) Status(name string) (string, bool) {
	b := m.get(name)
	if b == nil {
		return "", false
	}
	if b.inst.Load() != nil {
		return "", true
	}
	return *b.status.Load(), true
}

func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
