// trader: the one service of the project. Control (Telegram, risk guard, runner registry, state snapshot, watchdog
// heartbeat) and every trading bot run in this process:
//
//	control  ── in-memory http.RoundTripper ──► funding.carry, bounce.density (their /v1 API handlers)
//	   └── loopback-only key server (127.0.0.1:8090) ──► the bots read the stored Binance key at start
//
// Each module keeps its folder and its tests (control/, funding_carry/, density_bounce/); this module only wires
// them. Settings of the bots carry a prefix so they cannot collide: CARRY_MODE, CARRY_CAPITAL, CARRY_MAX_COINS, ...
// and BOUNCE_MODE, BOUNCE_CAPITAL, BOUNCE_NOTIONAL, ... (see README.md). BOTS lists the bots to run
// (funding,bounce). MIGRATE_FROM copies the old runner volumes once at the first start (migrate.go).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // IANA zones

	carryapp "fundingcarry/app"

	bounceapp "densitybounce/app"

	ctlapp "control/app"
)

const version = "trader 1.0.0"

const keyAddr = "127.0.0.1:8090"

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bots := enabledBots(os.Getenv("BOTS"))
	slots := map[string]*lazy{}
	var runners []ctlapp.Runner
	for _, name := range bots {
		slots[name] = newLazy("starting")
		runners = append(runners, ctlapp.Runner{Name: name, Handler: slots[name]})
	}
	var wg sync.WaitGroup
	err := ctlapp.Run(ctx, ctlapp.Options{
		Version:     version,
		Runners:     runners,
		KeyLoopback: keyAddr,
		Started: func(h *ctlapp.Handle) {
			startBots(ctx, h, bots, slots, &wg)
		},
	})
	stop()
	if err != nil {
		log.Printf("trader: control: %v", err)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select { // the bots save their state on the way out
	case <-done:
	case <-time.After(25 * time.Second):
		log.Print("trader: bots did not stop within 25 s")
	}
	log.Print("trader: stopped")
	if err != nil {
		os.Exit(1)
	}
}

func enabledBots(s string) []string {
	if strings.TrimSpace(s) == "" {
		s = "funding,bounce"
	}
	var out []string
	for _, b := range strings.Split(s, ",") {
		switch b = strings.TrimSpace(strings.ToLower(b)); b {
		case "":
		case "funding", "bounce":
			out = append(out, b)
		default:
			log.Printf("trader: BOTS: unknown bot %q (known: funding, bounce)", b)
		}
	}
	return out
}

// startBots copies the old volumes (once), then builds and runs every bot in its own goroutine.
func startBots(ctx context.Context, h *ctlapp.Handle, bots []string, slots map[string]*lazy, wg *sync.WaitGroup) {
	// the bots read the key from control over loopback, exactly as they did over the private network
	_ = os.Setenv("KEY_FROM_CONTROL", "http://"+keyAddr)
	if src := strings.TrimSpace(os.Getenv("MIGRATE_FROM")); src != "" {
		for _, s := range slots {
			s.fail("starting: copying the state of the old services")
		}
		dir := filepath.Dir(envOr("STATE_FILE", "/data/state.json"))
		token := envOr("MIGRATE_TOKEN", os.Getenv("CONTROL_TOKEN"))
		wait, _ := time.ParseDuration(envOr("MIGRATE_WAIT", "15m"))
		rep, err := migrate(ctx, strings.Split(src, ","), token, dir, wait)
		if err != nil {
			msg := fmt.Sprintf("bots not started: state copy failed: %v", err)
			log.Printf("trader: %s", msg)
			for _, s := range slots {
				s.fail(msg)
			}
			h.NotifyAll("⚠️ trader: боты не запущены — не удалось перенести состояние старых сервисов: " + escape(err.Error()))
			return
		}
		log.Printf("trader: migration: %s", rep)
		if rep.Copied > 0 || len(rep.Conflicts) > 0 {
			h.NotifyAll("📦 trader: состояние старых сервисов перенесено: " + escape(rep.String()))
		}
	}
	for _, name := range bots {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			runBot(ctx, h, name, slots[name])
		}(name)
	}
}

// service is what both bot apps provide.
type service interface {
	Run(ctx context.Context) error
}

func build(name string) (service, http.Handler, error) {
	switch name {
	case "funding":
		s, err := carryapp.New(carryEnv)
		if err != nil {
			return nil, nil, err
		}
		return s, s.Handler, nil
	case "bounce":
		s, err := bounceapp.New(bounceEnv)
		if err != nil {
			return nil, nil, err
		}
		return s, s.Handler, nil
	}
	return nil, nil, fmt.Errorf("unknown bot %q", name)
}

// runBot builds and runs one bot. A failure or a panic of one bot is reported and leaves the others, the risk
// guard and Telegram running. The bot is not restarted in place (its own goroutines may still be alive):
// a redeploy restarts it.
func runBot(ctx context.Context, h *ctlapp.Handle, name string, slot *lazy) {
	defer func() {
		if p := recover(); p != nil {
			msg := fmt.Sprintf("panic: %v", p)
			log.Printf("trader: bot %s: %s", name, msg)
			slot.fail("stopped: " + msg)
			h.NotifyAll(fmt.Sprintf("💥 trader: бот <b>%s</b> упал (%s). Остальные боты и риск-гард работают; "+
				"перезапуск — редеплой сервиса.", name, escape(msg)))
		}
	}()
	svc, handler, err := build(name)
	if err != nil {
		log.Printf("trader: bot %s: %v", name, err)
		slot.fail("not started: " + err.Error())
		h.NotifyAll(fmt.Sprintf("⚠️ trader: бот <b>%s</b> не запущен: %s", name, escape(err.Error())))
		return
	}
	slot.set(handler)
	log.Printf("trader: bot %s started", name)
	if err := svc.Run(ctx); err != nil {
		log.Printf("trader: bot %s: stop: %v", name, err)
	}
	log.Printf("trader: bot %s stopped", name)
}

// carryEnv: CARRY_CAPITAL keeps its name; every other setting of the carry app is read as CARRY_<name>.
func carryEnv(k string) (string, bool) {
	if strings.HasPrefix(k, "CARRY_") {
		return os.LookupEnv(k)
	}
	return os.LookupEnv("CARRY_" + k)
}

// bounceEnv: every setting of the bounce app is read as BOUNCE_<name>.
func bounceEnv(k string) string { return os.Getenv("BOUNCE_" + k) }

// lazy is a bot's API before the bot is built: 503 with the reason, then the real handler.
type lazy struct {
	h      atomic.Pointer[http.Handler]
	reason atomic.Pointer[string]
}

func newLazy(reason string) *lazy {
	l := &lazy{}
	l.reason.Store(&reason)
	return l
}

func (l *lazy) set(h http.Handler) { l.h.Store(&h) }

func (l *lazy) fail(reason string) {
	l.h.Store(nil)
	l.reason.Store(&reason)
}

func (l *lazy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := l.h.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": *l.reason.Load()})
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
