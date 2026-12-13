package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func envDuration(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: invalid duration %q", name, v)
	}
	return d, nil
}

func parseChatIDs(s string) ([]int64, error) {
	var ids []int64
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid chat id %q", part)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// newMux wires the HTTP endpoints.
func newMux(w *Watchdog, pingToken string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte("ok"))
	})
	mux.HandleFunc("/ping", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Ping-Token")), []byte(pingToken)) != 1 {
			http.Error(rw, "unauthorized", http.StatusUnauthorized)
			return
		}
		var p Ping
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 64<<10)).Decode(&p); err != nil || p.Boot == "" {
			http.Error(rw, "bad request", http.StatusBadRequest)
			return
		}
		w.HandlePing(p)
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"ack":         true,
			"server_time": w.now().UTC().Format(time.RFC3339),
		})
	})
	return mux
}

func run() error {
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if token == "" {
		return errors.New("TELEGRAM_BOT_TOKEN is required")
	}
	pingToken := os.Getenv("PING_TOKEN")
	if pingToken == "" {
		return errors.New("PING_TOKEN is required")
	}
	raw := os.Getenv("ALERT_CHAT_IDS")
	if strings.TrimSpace(raw) == "" {
		raw = os.Getenv("ALLOWED_USER_IDS")
	}
	chats, err := parseChatIDs(raw)
	if err != nil {
		return err
	}
	if len(chats) == 0 {
		return errors.New("ALERT_CHAT_IDS (or ALLOWED_USER_IDS) must contain at least one chat id")
	}
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	api := strings.TrimSpace(os.Getenv("TELEGRAM_API_URL"))
	if api == "" {
		api = "https://api.telegram.org"
	}

	var cfg Config
	for _, d := range []struct {
		name string
		def  time.Duration
		dst  *time.Duration
	}{
		{"SILENCE_AFTER", 3 * time.Minute, &cfg.SilenceAfter},
		{"REPEAT_EVERY", 15 * time.Minute, &cfg.RepeatEvery},
		{"GRACE_AFTER_START", 3 * time.Minute, &cfg.GraceAfterStart},
		{"BYE_GRACE", 5 * time.Minute, &cfg.ByeGrace},
		{"GUARD_STALE", 5 * time.Minute, &cfg.GuardStale},
		{"DUP_WINDOW", 2 * time.Minute, &cfg.DupWindow},
	} {
		v, err := envDuration(d.name, d.def)
		if err != nil {
			return err
		}
		*d.dst = v
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	tg := NewTelegram(api, token, chats)
	go tg.Run(ctx)
	wd := NewWatchdog(cfg, time.Now, tg.Enqueue)
	tg.Enqueue(fmt.Sprintf("%sзапущен, жду пинг от trader раз в минуту (тревога после %d мин тишины).", prefix, mins(cfg.SilenceAfter)))

	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				wd.Tick()
			}
		}
	}()

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           newMux(wd, pingToken),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("watchdog listening on %s", srv.Addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		log.Printf("shutdown signal, stopping HTTP server")
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("watchdog: %v", err)
	}
}
