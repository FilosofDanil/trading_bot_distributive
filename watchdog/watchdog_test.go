package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fixture struct {
	t    *testing.T
	now  time.Time
	w    *Watchdog
	msgs []string
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	cfg := Config{
		SilenceAfter: 3 * time.Minute, RepeatEvery: 15 * time.Minute, GraceAfterStart: 3 * time.Minute,
		ByeGrace: 5 * time.Minute, GuardStale: 5 * time.Minute, DupWindow: 2 * time.Minute,
	}
	f.w = NewWatchdog(cfg, func() time.Time { return f.now }, func(s string) { f.msgs = append(f.msgs, s) })
	return f
}

func (f *fixture) advance(d time.Duration) { f.now = f.now.Add(d); f.w.Tick() }

func (f *fixture) take() []string { m := f.msgs; f.msgs = nil; return m }

func (f *fixture) expect(substr string) {
	f.t.Helper()
	m := f.take()
	if len(m) != 1 || !strings.Contains(m[0], substr) || !strings.HasPrefix(m[0], prefix) {
		f.t.Fatalf("want one message containing %q, got %q", substr, m)
	}
}

func (f *fixture) none() {
	f.t.Helper()
	if m := f.take(); len(m) != 0 {
		f.t.Fatalf("want no messages, got %q", m)
	}
}

func TestSilenceAfterSeenPing(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a"})
	f.advance(2 * time.Minute)
	f.none()
	f.advance(2 * time.Minute)
	f.expect("🔴 trader молчит 4 мин (последний пинг 12:00 UTC)")
}

func TestNoAlertInsideGrace(t *testing.T) {
	f := newFixture(t)
	f.advance(2 * time.Minute)
	f.none()
}

func TestAlertAfterGraceWithoutPings(t *testing.T) {
	f := newFixture(t)
	f.advance(4 * time.Minute)
	f.expect("от trader не было ни одного пинга за 4 мин после запуска watchdog")
}

func TestRepeatAndRecovery(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a"})
	f.advance(4 * time.Minute)
	f.expect("🔴 trader молчит")
	f.advance(10 * time.Minute)
	f.none()
	f.advance(6 * time.Minute)
	f.expect("🔴 trader молчит")
	f.w.HandlePing(Ping{Boot: "a"})
	f.expect("🟢 trader снова на связи, простой ~20 мин")
	if strings.Contains(f.msgs0(), "перезапуск") {
		t.Fatal("unexpected restart suffix")
	}
}

func (f *fixture) msgs0() string { return strings.Join(f.msgs, "|") }

func TestRecoveryWithRestartSuffix(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a"})
	f.advance(4 * time.Minute)
	f.take()
	f.w.HandlePing(Ping{Boot: "b"})
	f.expect("простой ~4 мин (перезапуск)")
}

func TestByeSuppressesThenAlerts(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a", Bye: "shutdown"})
	f.advance(4 * time.Minute)
	f.none()
	f.advance(2 * time.Minute)
	f.expect("не вернулся после остановки")
}

func TestRestartNotices(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a"})
	f.none() // first ping ever: no notice
	f.now = f.now.Add(30 * time.Second)
	f.w.HandlePing(Ping{Boot: "a", Bye: "shutdown"})
	f.now = f.now.Add(20 * time.Second)
	f.w.HandlePing(Ping{Boot: "b"})
	f.expect("ℹ️ trader перезапущен штатно (деплой/рестарт), простой 20 с")
	f.now = f.now.Add(10 * time.Minute)
	f.w.HandlePing(Ping{Boot: "b"}) // refresh
	f.take()
	f.now = f.now.Add(40 * time.Second)
	f.w.HandlePing(Ping{Boot: "c"})
	m := f.take()
	if len(m) == 0 || !strings.Contains(m[0], "без штатной остановки (простой 40 с)") {
		t.Fatalf("got %q", m)
	}
}

func TestGuardStaleRepeatRecovery(t *testing.T) {
	f := newFixture(t)
	stale := &Guard{Accounts: 1, LastOKAgeS: 600, LastError: "boom"}
	f.w.HandlePing(Ping{Boot: "a", Guard: stale})
	f.expect("🟠 риск-гард слепой: последняя успешная проверка счёта 10 мин назад: boom")
	f.advance(time.Minute)
	f.w.HandlePing(Ping{Boot: "a", Guard: stale})
	f.none()
	f.now = f.now.Add(15 * time.Minute)
	f.w.HandlePing(Ping{Boot: "a", Guard: stale})
	f.expect("🟠 риск-гард слепой")
	f.w.HandlePing(Ping{Boot: "a", Guard: &Guard{Accounts: 1, LastOKAgeS: 5}})
	f.expect("🟢 риск-гард снова видит счёт")
}

func TestGuardNoAccountsIgnored(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a", Guard: &Guard{Accounts: 0, LastOKAgeS: 9999}})
	f.none()
}

func TestDuplicateBoots(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a"})
	f.now = f.now.Add(30 * time.Second)
	f.w.HandlePing(Ping{Boot: "b"})
	f.expect("без штатной остановки") // so far it looks like a crash restart, not two copies
	f.now = f.now.Add(30 * time.Second)
	f.w.HandlePing(Ping{Boot: "a"}) // the old boot is still alive after b appeared
	f.expect("🔴 работают две копии trader одновременно (boot a, b)")
	f.now = f.now.Add(30 * time.Second)
	f.w.HandlePing(Ping{Boot: "b"})
	f.w.HandlePing(Ping{Boot: "a"})
	f.none() // rate limited, and alternating known boots are not restarts
}

func TestCrashRestartIsNotADuplicate(t *testing.T) {
	f := newFixture(t)
	f.w.HandlePing(Ping{Boot: "a"})
	f.now = f.now.Add(10 * time.Second)
	f.w.HandlePing(Ping{Boot: "b"}) // a crashed without a bye; b is its replacement
	f.take()
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(time.Minute)
		f.w.HandlePing(Ping{Boot: "b"})
		f.w.Tick()
	}
	f.none()
}

func TestPingHTTPAuthAndValidation(t *testing.T) {
	f := newFixture(t)
	srv := httptest.NewServer(newMux(f.w, "secret"))
	defer srv.Close()
	do := func(token, body string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/ping", strings.NewReader(body))
		if token != "" {
			req.Header.Set("X-Ping-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := do("wrong", `{"boot":"a"}`); c != 401 {
		t.Fatalf("bad token: %d", c)
	}
	if c := do("", `{"boot":"a"}`); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c := do("secret", `{"version":"x"}`); c != 400 {
		t.Fatalf("missing boot: %d", c)
	}
	if c := do("secret", `{bad`); c != 400 {
		t.Fatalf("bad json: %d", c)
	}
	if c := do("secret", `{"boot":"a"}`); c != 200 {
		t.Fatalf("ok: %d", c)
	}
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz: %v", err)
	}
	resp.Body.Close()
}

type fakeTG struct {
	mu     sync.Mutex
	texts  []string
	chats  []string
	paths  []string
	fail   int // number of initial 429 responses
	served int
}

func (f *fakeTG) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	f.paths = append(f.paths, r.URL.Path)
	if f.served < f.fail {
		f.served++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"parameters":{"retry_after":7}}`))
		return
	}
	f.texts = append(f.texts, r.PostForm.Get("text"))
	f.chats = append(f.chats, r.PostForm.Get("chat_id"))
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func TestTelegramSendsToAllChats(t *testing.T) {
	ft := &fakeTG{}
	srv := httptest.NewServer(ft)
	defer srv.Close()
	tg := NewTelegram(srv.URL, "TOKEN123", []int64{1, 2})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tg.Run(ctx)
	tg.Enqueue(prefix + "запущен")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ft.mu.Lock()
		n := len(ft.texts)
		ft.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if len(ft.texts) != 2 || ft.chats[0] != "1" || ft.chats[1] != "2" || ft.texts[0] != prefix+"запущен" {
		t.Fatalf("texts=%q chats=%q", ft.texts, ft.chats)
	}
	if ft.paths[0] != "/botTOKEN123/sendMessage" {
		t.Fatalf("path %q", ft.paths[0])
	}
}

func TestTelegram429RetryAfterHonoured(t *testing.T) {
	ft := &fakeTG{fail: 1}
	srv := httptest.NewServer(ft)
	defer srv.Close()
	tg := NewTelegram(srv.URL, "TOKEN123", []int64{1})
	var slept []time.Duration
	tg.sleep = func(d time.Duration) { slept = append(slept, d) }
	if err := tg.sendOne(1, "hi"); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 1 || slept[0] != 7*time.Second {
		t.Fatalf("slept %v", slept)
	}
	if len(ft.texts) != 1 {
		t.Fatalf("texts %q", ft.texts)
	}
}

func TestTelegramErrorRedactsToken(t *testing.T) {
	tg := NewTelegram("http://127.0.0.1:1", "SECRETTOKEN", []int64{1})
	tg.sleep = func(time.Duration) {}
	err := tg.sendOne(1, "x")
	if err == nil || strings.Contains(tg.redact(err.Error()), "SECRETTOKEN") {
		t.Fatalf("err=%v", err)
	}
}
