// Package app is control as a library: the Telegram bot, the risk guard, the runner registry, the daily snapshot of
// the state volume and the watchdog heartbeat. control/main.go runs it alone; the trader service runs it together
// with the trading bots in one process (Options.Runners: their API handlers are called in memory).
//
// Environment (besides internal/config): WATCHDOG_URL (e.g. http://watchdog.railway.internal:8080; empty = no
// heartbeat), WATCHDOG_TOKEN (X-Ping-Token; defaults to CONTROL_TOKEN), BACKUP_AT (UTC time of the daily snapshot,
// 03:00), BACKUP (off = no snapshots).
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"control/internal/backup"
	"control/internal/bot"
	"control/internal/config"
	"control/internal/guard"
	"control/internal/heartbeat"
	"control/internal/keyserver"
	"control/internal/runners"
	"control/internal/store"
)

// Runner is a trading bot that lives in this process: its control API (docs/runner_api.md) as an http.Handler.
type Runner struct {
	Name    string // registry name: /bot <name>, "funding", "bounce"
	Handler http.Handler
}

type Options struct {
	EnvFile   string // local .env (ignored when absent)
	CheckOnly bool   // validate config and the Telegram token, then return
	Version   string // in the heartbeat ("trader 1.0.0")

	Runners     []Runner  // in-process runners (added to the ones in RUNNERS)
	KeyLoopback string    // serve the stored Binance key on this loopback address only (127.0.0.1:8090)
	Commands    []Command // extra Telegram commands (trader: the engine's /newbot, /editbot, ...)

	// Started is called (in its own goroutine) once Telegram, the store, the guard and the key server are up.
	Started func(h *Handle)
}

// Command is an extra Telegram command of the embedding service. Run gets the chat (= the user in a private chat)
// and the text after the command; every returned string is sent as one HTML message.
type Command struct {
	Name, EN, RU string
	Run          func(ctx context.Context, chatID int64, args string) []string
}

// Handle lets the embedding service talk to the owner.
type Handle struct{ b *bot.Bot }

// NotifyAll sends an HTML message to every allowed user.
func (h *Handle) NotifyAll(text string) { h.b.NotifyAll(text) }

// Run runs control until ctx ends.
func Run(ctx context.Context, o Options) error {
	cfg, err := config.Load(o.EnvFile)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	var api *tgbotapi.BotAPI
	for attempt := 1; ; attempt++ { // ride out short network outages at startup
		if api, err = tgbotapi.NewBotAPI(cfg.BotToken); err == nil {
			break
		}
		if attempt == 5 {
			return fmt.Errorf("telegram: %w", err)
		}
		log.Printf("telegram: %v (retry %d/5)", err, attempt)
		time.Sleep(time.Duration(attempt) * 3 * time.Second)
	}
	log.Printf("telegram: authorized as @%s", api.Self.UserName)
	if o.CheckOnly {
		return nil
	}

	st, err := store.Open(cfg.StateFile, cfg.EncryptionKey)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	b := bot.New(api, st, bot.Options{
		AllowedUserIDs:   cfg.AllowedUserIDs,
		AllowedUsernames: cfg.AllowedUsernames,
		DefaultLang:      cfg.DefaultLang,
		PresetKey:        cfg.PresetKey,
		PresetSecret:     cfg.PresetSecret,
	})
	if !cfg.HasAllowlist() {
		log.Print("WARNING: ALLOWED_USER_IDS is empty - anyone who finds the bot can use it")
	}
	if cfg.PresetKey != "" {
		log.Print("binance: using preset API keys from the environment for /start")
	}
	g := guard.New(guard.Options{
		FapiURL:  cfg.FapiURL,
		SapiURL:  cfg.SapiURL,
		WsURL:    cfg.WsURL,
		Interval: cfg.CheckInterval,
		Location: cfg.Location,
		Rules: guard.Rules{
			AlertPct:        cfg.AlertLossPct,
			BlockPct:        cfg.BlockLossPct,
			BlockFor:        cfg.BlockDuration,
			Period:          cfg.Period,
			AlertResetAfter: cfg.AlertResetAfter,
		},
		Exempt:    b.CarrySymbols,
		OnBlock:   b.OnGuardBlock,
		OnUnblock: b.OnGuardUnblock,
	}, st, b)
	b.SetGuard(g)

	// the in-process runners check the same token as over the network (their api reads CONTROL_TOKEN)
	if len(o.Runners) > 0 && cfg.ControlToken == "" {
		cfg.ControlToken = randomHex(32)
		if err := os.Setenv("CONTROL_TOKEN", cfg.ControlToken); err != nil {
			return err
		}
	}
	clients := make([]*runners.Client, 0, len(cfg.Runners)+len(o.Runners))
	for _, r := range cfg.Runners {
		clients = append(clients, runners.NewClient(r.Name, r.URL, cfg.ControlToken))
	}
	for _, r := range o.Runners {
		clients = append(clients, runners.NewInProcess(r.Name, r.Handler, cfg.ControlToken))
	}
	var reg *runners.Registry
	if len(clients) > 0 {
		reg = runners.NewRegistry(clients, cfg.RunnerPollInterval, cfg.DefaultLang, b)
		b.SetRunners(reg)
	}

	var bk *backup.Backup
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("BACKUP")), "off") && len(cfg.AllowedUserIDs) > 0 {
		at, err := parseClock(envOr("BACKUP_AT", "03:00"))
		if err != nil {
			return fmt.Errorf("BACKUP_AT: %w", err)
		}
		dir := filepath.Dir(cfg.StateFile)
		bk = backup.New(backup.Config{Dir: dir, StateFile: filepath.Join(dir, "backup_state.json"),
			Chats: sortedIDs(cfg.AllowedUserIDs), At: at, Sender: tgSender{api}})
		b.AddCommand("backup", bot.Command{EN: "Snapshot of the state now (the only one kept)",
			RU: "Снимок состояния сейчас (хранится только последний)",
			Run: func(ctx context.Context, chatID int64, lang, args string) {
				b.Reply(chatID, lang, "🗄 Делаю снимок /data…")
				if _, err := bk.Make(ctx, "/backup"); err != nil {
					b.Reply(chatID, lang, "⚠️ Снимок не сделан: "+guard.Escape(err.Error()))
				}
			}})
	}
	for _, c := range o.Commands {
		c := c
		b.AddCommand(c.Name, bot.Command{EN: c.EN, RU: c.RU, Run: func(ctx context.Context, chatID int64, lang, args string) {
			for _, t := range c.Run(ctx, chatID, args) {
				b.Reply(chatID, lang, t)
			}
		}})
	}
	b.RegisterCommands()

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	if reg != nil {
		go reg.Run(ctx)
		log.Printf("runners: %d configured (%d in this process), poll every %s", len(clients), len(o.Runners), cfg.RunnerPollInterval)
	}
	switch {
	case o.KeyLoopback != "":
		if cfg.KeyServerPort > 0 {
			log.Printf("keyserver: KEY_SERVER_PORT=%d ignored: the key is served on loopback only", cfg.KeyServerPort)
		}
		ln, err := net.Listen("tcp", o.KeyLoopback)
		if err != nil {
			return fmt.Errorf("keyserver: %w", err)
		}
		if ip := ln.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
			ln.Close()
			return fmt.Errorf("keyserver: %s is not a loopback address", o.KeyLoopback)
		}
		srv := &http.Server{Handler: keyserver.Handler(st, cfg.ControlToken), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			<-ctx.Done()
			_ = srv.Close()
		}()
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("keyserver: %v", err)
			}
		}()
		log.Printf("keyserver: the stored Binance key is served to the in-process bots on %s only", ln.Addr())
	case cfg.KeyServerPort > 0:
		go func() {
			if err := keyserver.Serve(ctx, cfg.KeyServerPort, keyserver.Handler(st, cfg.ControlToken)); err != nil {
				log.Printf("keyserver: %v", err)
			}
		}()
		log.Printf("keyserver: serving the stored Binance key to runners on [::]:%d (X-Control-Token)", cfg.KeyServerPort)
	}

	start := time.Now()
	if bk != nil {
		go bk.Run(ctx, func(err error) {
			b.NotifyAll("⚠️ Снимок /data не сделан: " + guard.Escape(err.Error()))
		})
		log.Printf("backup: one snapshot of %s kept, daily at %s UTC and on /backup", filepath.Dir(cfg.StateFile), envOr("BACKUP_AT", "03:00"))
	}
	hbDone := make(chan struct{}) // closed when the heartbeat has sent its bye
	if url := strings.TrimRight(strings.TrimSpace(os.Getenv("WATCHDOG_URL")), "/"); url == "" {
		close(hbDone)
	} else {
		token := strings.TrimSpace(os.Getenv("WATCHDOG_TOKEN"))
		if token == "" {
			token = cfg.ControlToken
		}
		p := &heartbeat.Pinger{URL: url, Token: token, Version: o.Version, Notify: b.NotifyAll,
			Status: func() (*heartbeat.Guard, []heartbeat.Bot, int64) {
				return guardHealth(st, g, start), botHealth(reg), backupAge(bk)
			}}
		go func() { p.Run(ctx); close(hbDone) }()
	}

	go g.Run(ctx)
	log.Printf("control: checking %d active account(s) every %s (alert %.0f%%, block %.0f%% for %s)",
		len(st.Active()), cfg.CheckInterval, cfg.AlertLossPct, cfg.BlockLossPct, cfg.BlockDuration)
	if o.Started != nil {
		go o.Started(&Handle{b: b})
	}
	b.Run(ctx)
	stop()
	select { // a planned stop must reach the watchdog as a bye, not as a crash
	case <-hbDone:
	case <-time.After(4 * time.Second):
	}
	log.Print("control: stopped")
	return nil
}

// guardHealth: the oldest "last successful check" among the active accounts (since start when none yet).
func guardHealth(st *store.Store, g *guard.Guard, start time.Time) *heartbeat.Guard {
	active := st.Active()
	h := &heartbeat.Guard{Accounts: len(active)}
	lastOK, _ := g.Health()
	now := time.Now()
	for _, id := range active {
		t := lastOK[id]
		if t.IsZero() {
			t = start
		}
		if age := int64(now.Sub(t) / time.Second); age > h.LastOKAgeS {
			h.LastOKAgeS = age
			h.LastError = ""
			if u, ok := st.Get(id); ok {
				h.LastError = u.Last.Error
			}
		}
	}
	return h
}

func botHealth(reg *runners.Registry) []heartbeat.Bot {
	if reg.Empty() {
		return nil
	}
	var out []heartbeat.Bot
	for _, s := range reg.Snapshot() {
		out = append(out, heartbeat.Bot{Name: s.Name, OK: s.OK})
	}
	return out
}

func backupAge(bk *backup.Backup) int64 {
	if bk == nil {
		return -1
	}
	at := bk.Last().At
	if at.IsZero() {
		return -1
	}
	return int64(time.Since(at) / time.Second)
}

// tgSender uploads the snapshot as a stream from the file and deletes old snapshot messages.
type tgSender struct{ api *tgbotapi.BotAPI }

func (s tgSender) SendFile(chatID int64, path, name, caption string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	doc := tgbotapi.NewDocument(chatID, tgbotapi.FileReader{Name: name, Reader: f})
	doc.Caption = caption
	m, err := s.api.Send(doc)
	if err != nil {
		return 0, err
	}
	return m.MessageID, nil
}

func (s tgSender) Delete(chatID int64, msgID int) error {
	_, err := s.api.Request(tgbotapi.NewDeleteMessage(chatID, msgID))
	return err
}

func parseClock(s string) (time.Duration, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

func sortedIDs(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
