package heartbeat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPingPayloadAckAlarmAndBye(t *testing.T) {
	var mu sync.Mutex
	var got []Payload
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("X-Ping-Token") != "tok" || r.URL.Path != "/ping" {
			w.WriteHeader(401)
			return
		}
		if down {
			w.WriteHeader(503)
			return
		}
		var p Payload
		_ = json.NewDecoder(r.Body).Decode(&p)
		got = append(got, p)
		_, _ = w.Write([]byte(`{"ack":true}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var notes []string
	p := &Pinger{URL: srv.URL, Token: "tok", Version: "trader test", Now: func() time.Time { return now },
		Status: func() (*Guard, []Bot, int64) {
			return &Guard{Accounts: 1, LastOKAgeS: 8}, []Bot{{Name: "bounce", OK: true}}, 60
		},
		Notify: func(s string) { notes = append(notes, s) }}
	ctx := context.Background()
	if err := p.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Boot == "" || got[0].Guard.LastOKAgeS != 8 || got[0].Bots[0].Name != "bounce" || got[0].BackupAge != 60 {
		t.Fatalf("payload %+v", got)
	}
	// watchdog down: no alarm before 5 min, one alarm after, one recovery
	mu.Lock()
	down = true
	mu.Unlock()
	now = now.Add(4 * time.Minute)
	_ = p.Once(ctx)
	if len(notes) != 0 {
		t.Fatalf("too early: %v", notes)
	}
	now = now.Add(2 * time.Minute)
	_ = p.Once(ctx)
	_ = p.Once(ctx)
	if len(notes) != 1 || !strings.Contains(notes[0], "не отвечает 6 мин") {
		t.Fatalf("alarm: %v", notes)
	}
	mu.Lock()
	down = false
	mu.Unlock()
	_ = p.Once(ctx)
	if len(notes) != 2 || !strings.Contains(notes[1], "снова") {
		t.Fatalf("recovery: %v", notes)
	}
	// Run sends a bye when ctx ends
	p.Every = time.Hour
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { p.Run(rctx); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if last := got[len(got)-1]; last.Bye != "shutdown" || last.Boot != got[0].Boot {
		t.Fatalf("bye: %+v", last)
	}
}
