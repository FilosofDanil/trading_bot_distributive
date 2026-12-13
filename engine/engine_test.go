package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testDefs = []ParamDef{
	{Key: "pivot_k", Type: Int, Default: 3, Min: 1, Max: 30},
	{Key: "stop_atr", Type: Float, Default: 0.75, Min: 0.05, Max: 10},
	{Key: "setup", Type: Enum, Default: "bounce", Choices: []string{"bounce", "breakout"}},
	{Key: "symbols", Type: Symbols, Default: []string{"ETHUSDT", "SOLUSDT"}, Group: "risk"},
	{Key: "trail", Type: Bool, Default: false},
}

func TestExpandAndParse(t *testing.T) {
	v, err := Expand(testDefs, nil, map[string]string{"pivot_k": "6", "symbols": "eth, doge", "trail": "да"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Int("pivot_k") != 6 || v.Float("stop_atr") != 0.75 || v.Str("setup") != "bounce" || !v.Bool("trail") ||
		strings.Join(v.List("symbols"), ",") != "ETHUSDT,DOGEUSDT" {
		t.Fatalf("expanded: %#v", v)
	}
	for in, want := range map[string]string{
		"pivot_k=0":     "вне диапазона",
		"pivot_k=2.5":   "целое",
		"setup=scalp":   "одно из",
		"nope=1":        "нет параметра nope",
		"stop_atr=abc":  "нужно число",
		"symbols=eth/x": "не похож",
	} {
		_, set, err := ParseArgs(in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Expand(testDefs, nil, set); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", in, err, want)
		}
	}
	// an edit starts from the previous revision, a JSON round trip keeps the types
	raw, _ := json.Marshal(v)
	var back Values
	_ = json.Unmarshal(raw, &back)
	v2, err := Expand(testDefs, back, map[string]string{"stop_atr": "1"})
	if err != nil || v2.Int("pivot_k") != 6 || v2.Float("stop_atr") != 1 || len(v2.List("symbols")) != 2 {
		t.Fatalf("edit: %#v %v", v2, err)
	}
	if _, _, err := ParseArgs("a=1 a=2"); err == nil {
		t.Fatal("a duplicate key must be an error")
	}
}

func TestRegistryRevisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bots.json")
	r, err := OpenRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.Create(Spec{Name: "sb1", Kind: "k", Mode: Paper, Capital: 100}, 0, "")
	if err != nil || a.Rev != 1 {
		t.Fatal(a, err)
	}
	if _, err := r.Create(Spec{Name: "sb1", Kind: "k"}, 0, ""); err == nil {
		t.Fatal("two active bots with one name")
	}
	b, err := r.Create(Spec{Name: "sb1", Kind: "k", Mode: Paper, Capital: 200}, a.Rev, "edit")
	if err != nil || b.Rev != 2 {
		t.Fatal(b, err)
	}
	r2, _ := OpenRegistry(path) // persisted
	h := r2.History("sb1")
	if len(h) != 2 || h[0].Active() || h[0].ReplacedBy != 2 || h[0].Capital != 100 || !h[1].Active() {
		t.Fatalf("history: %+v", h)
	}
	if got, _ := r2.Get("sb1"); got.Rev != 2 {
		t.Fatal("active revision", got)
	}
	if _, err := r2.Retire("sb1", "bye"); err != nil {
		t.Fatal(err)
	}
	if len(r2.Active()) != 0 || len(r2.History("sb1")) != 2 {
		t.Fatal("retire keeps the history and leaves no active bot")
	}
}

func TestEventsSeq(t *testing.T) {
	e := &Events{Base: SeqBase(2)}
	a := e.Add("info", "a", false)
	e.Add("info", "b", true)
	if a.Seq != SeqBase(2)+1 {
		t.Fatal(a.Seq)
	}
	if got := e.Since(a.Seq, 10); len(got) != 1 || got[0].Msg != "b" {
		t.Fatal(got)
	}
	if got := e.Since(-1, 1); len(got) != 1 || got[0].Msg != "b" {
		t.Fatal(got)
	}
	if SeqBase(3) <= e.Next {
		t.Fatal("a newer revision must number above an older one")
	}
}

// fakeBot is an in-process bot for the manager tests.
type fakeBot struct {
	mu      sync.Mutex
	name    string
	desired string
	flat    int
	ev      Events
}

func (f *fakeBot) Strategy() Strategy {
	f.mu.Lock()
	defer f.mu.Unlock()
	return Strategy{ID: "inner", Name: "fake", Mode: "paper", State: f.desired, Desired: f.desired, Capital0: 100, Equity: 101}
}
func (f *fakeBot) SetDesired(d string, _ int64, _ string) Strategy {
	f.mu.Lock()
	f.desired = d
	f.mu.Unlock()
	return f.Strategy()
}
func (f *fakeBot) RunNow() error                     { return nil }
func (f *fakeBot) Flatten(int64) error               { f.mu.Lock(); f.flat++; f.mu.Unlock(); return nil }
func (f *fakeBot) Plan() any                         { return map[string]any{"text": []string{"plan"}} }
func (f *fakeBot) Positions() any                    { return []any{} }
func (f *fakeBot) Report() any                       { return map[string]any{"text": []string{"r"}} }
func (f *fakeBot) Events(since int64, n int) []Event { return f.ev.Since(since, n) }
func (f *fakeBot) Trades(int) any                    { return []any{} }

type fakeInst struct {
	b *fakeBot
	h http.Handler
}

func (i *fakeInst) Handler() http.Handler { return i.h }
func (i *fakeInst) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func fakeKind(started *sync.Map) *Kind {
	return &Kind{Name: "fake.kind", Title: "Fake", Version: "1", Params: testDefs, Modes: []Mode{Paper}, Max: 3,
		Start: func(ctx context.Context, env Env) (Instance, error) {
			b := &fakeBot{name: env.Spec.Name, desired: "running"}
			started.Store(env.Spec.Name+"#"+env.Spec.Params.Str("setup"), b)
			if _, err := os.Stat(env.Dir); err != nil {
				return nil, err
			}
			return &fakeInst{b: b, h: BotHandler(b)}, nil
		}}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func call(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Control-Token", token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestManagerLifecycle(t *testing.T) {
	root := t.TempDir()
	var started sync.Map
	m, err := New(Config{Root: root, Version: "t", Token: func() string { return "tok" }, Reserved: []string{"bounce.density"}},
		fakeKind(&started))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)

	out := m.cmdNew(1, "sb.one fake.kind capital=250 pivot_k=5")
	if !strings.Contains(out[0], "Бот создан") || !strings.Contains(out[0], "pivot_k=5") {
		t.Fatal(out)
	}
	for _, bad := range []string{"sb.one fake.kind", "Bad! fake.kind", "bounce.density fake.kind", "x2 nokind",
		"sb.two fake.kind mode=live"} {
		if out := m.cmdNew(1, bad); !strings.Contains(out[0], "⚠️") {
			t.Errorf("%s: %v", bad, out)
		}
	}
	waitFor(t, func() bool { st, ok := m.Status("sb.one"); return ok && st == "" })

	h := m.Handler()
	if rec := call(h, "GET", "/v1/strategies", "bad", ""); rec.Code != 401 {
		t.Fatal("token", rec.Code)
	}
	rec := call(h, "GET", "/v1/strategies", "tok", "")
	var list []Strategy
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].ID != "sb.one" ||
		list[0].Rev != 1 || list[0].Kind != "fake.kind" || list[0].Equity != 101 {
		t.Fatalf("list %s %v", rec.Body, err)
	}
	if rec := call(h, "POST", "/v1/strategies/sb.one/pause", "tok", `{"by":1}`); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"desired":"paused"`) {
		t.Fatal("pause", rec.Code, rec.Body)
	}
	if rec := call(h, "GET", "/v1/strategies/nobot/plan", "tok", ""); rec.Code != 404 {
		t.Fatal("unknown bot", rec.Code)
	}

	// clone, then edit: a new revision, the old one flattened and retired
	if out := m.cmdClone(1, "sb.one sb.two mode=paper pivot_k=7"); !strings.Contains(out[0], "Копия создана") {
		t.Fatal(out)
	}
	v1, _ := started.Load("sb.one#bounce")
	out = m.cmdEdit(1, "sb.one mode=paper stop_atr=1.5")
	if !strings.Contains(out[0], "stop_atr 0.75 → 1.5") {
		t.Fatal(out)
	}
	if v1.(*fakeBot).flat != 1 {
		t.Fatal("the old revision must be flattened before it is retired")
	}
	if out := m.cmdEdit(1, "sb.one stop_atr=1.5"); !strings.Contains(out[0], "ничего не изменилось") {
		t.Fatal(out)
	}
	cur, _ := m.reg.Get("sb.one")
	if cur.Rev != 3 || cur.Params.Float("stop_atr") != 1.5 || cur.Params.Int("pivot_k") != 5 || cur.Capital != 250 {
		t.Fatalf("edited spec %+v", cur)
	}
	waitFor(t, func() bool { _, err := os.Stat(filepath.Join(root, "sb.one.r3")); return err == nil })
	spec := strings.Join(m.cmdSpec("sb.one"), "\n")
	if !strings.Contains(spec, "r1 ·") || !strings.Contains(spec, "• <code>stop_atr=1.5</code>") {
		t.Fatal(spec)
	}
	if out := m.cmdDel("sb.two"); !strings.Contains(out[0], "Подтверди") {
		t.Fatal(out)
	}
	if out := m.cmdDel("sb.two да"); !strings.Contains(out[0], "выведен") {
		t.Fatal(out)
	}
	if got := m.Strategies(); len(got) != 1 || got[0].ID != "sb.one" {
		t.Fatalf("after delete: %+v", got)
	}
	if !strings.Contains(m.cmdList()[0], "sb.one") || !strings.Contains(m.cmdKinds()[0], "fake.kind") ||
		!strings.Contains(strings.Join(m.cmdKind("fake.kind"), ""), "pivot_k=3") {
		t.Fatal("texts")
	}

	// a restart brings the active bots back
	cancel()
	m.Wait(5 * time.Second)
	m2, _ := New(Config{Root: root, Token: func() string { return "tok" }}, fakeKind(&started))
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	m2.Start(ctx2)
	waitFor(t, func() bool { st, ok := m2.Status("sb.one"); return ok && st == "" })
	if got := m2.Strategies(); len(got) != 1 || got[0].Rev != 3 {
		t.Fatalf("restart: %+v", got)
	}
}

func TestKindParamMayNotShadowACommonSetting(t *testing.T) {
	k := &Kind{Name: "bad", Params: []ParamDef{{Key: "capital", Type: Float, Default: 1.0}}}
	if _, err := New(Config{Root: t.TempDir()}, k); err == nil || !strings.Contains(err.Error(), "capital") {
		t.Fatal(err)
	}
}

func TestPanicRestarts(t *testing.T) {
	var n int32
	var mu sync.Mutex
	k := &Kind{Name: "boom", Modes: []Mode{Paper}, Start: func(ctx context.Context, env Env) (Instance, error) {
		mu.Lock()
		n++
		mu.Unlock()
		panic("bad day")
	}}
	m, _ := New(Config{Root: t.TempDir(), Token: func() string { return "x" }}, k)
	var alerts []string
	m.SetNotify(func(s string) { mu.Lock(); alerts = append(alerts, s); mu.Unlock() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	if _, _, err := m.Create(CreateReq{Name: "b1", Kind: "boom"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return n >= 1 && len(alerts) >= 1 })
	st, _ := m.Status("b1")
	if !strings.Contains(st, "panic: bad day") || !strings.Contains(alerts[0], "упал") {
		t.Fatal(st, alerts)
	}
	got := m.Strategies()
	if len(got) != 1 || got[0].State != "error" || got[0].LastError == nil {
		t.Fatalf("a crashed bot shows as error: %+v", got)
	}
}

func TestChildProxyRewrite(t *testing.T) {
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Control-Token") != "ct" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v1/strategies":
			_, _ = w.Write([]byte(`[{"id":"bounce.density","mode":"paper","equity":99}]`))
		case r.URL.Path == "/v1/strategies/bounce.density/events":
			if r.URL.Query().Get("since") != "5" {
				t.Errorf("since %q", r.URL.Query().Get("since"))
			}
			_, _ = w.Write([]byte(`[{"seq":6,"msg":"x"}]`))
		case r.URL.Path == "/v1/strategies/bounce.density/pause":
			_, _ = w.Write([]byte(`{"ok":true,"strategy":{"id":"bounce.density","desired":"paused"}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer child.Close()
	p := &childProc{name: "db.tight", inner: "bounce.density", base: child.URL, token: "ct", seqBase: SeqBase(4),
		http: child.Client()}
	h := p.Handler()
	if rec := call(h, "GET", "/v1/strategies", "", ""); !strings.Contains(rec.Body.String(), `"id":"db.tight"`) {
		t.Fatal(rec.Body)
	}
	rec := call(h, "GET", "/v1/strategies/db.tight/events?since="+itoa(SeqBase(4)+5), "", "")
	var evs []Event
	if err := json.Unmarshal(rec.Body.Bytes(), &evs); err != nil || len(evs) != 1 || evs[0].Seq != SeqBase(4)+6 {
		t.Fatalf("events %s %v", rec.Body, err)
	}
	if rec := call(h, "POST", "/v1/strategies/db.tight/pause", "", "{}"); !strings.Contains(rec.Body.String(), `"id":"db.tight"`) {
		t.Fatal(rec.Body)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
