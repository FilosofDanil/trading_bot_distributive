// Package heartbeat pings the watchdog service once a minute over the private network. The ping carries a short
// health summary (is the risk guard seeing the account, are the bots answering), so the watchdog can alert through
// the same Telegram bot when this process dies, hangs or goes blind. It also works the other way: when the watchdog
// stops acknowledging, this process says so in Telegram.
package heartbeat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

type Guard struct {
	Accounts   int    `json:"accounts"`
	LastOKAgeS int64  `json:"last_ok_age_s"`
	LastError  string `json:"last_error"`
}

type Bot struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
}

// Payload is the body of POST /ping (watchdog/README.md).
type Payload struct {
	Boot      string `json:"boot"`
	Version   string `json:"version"`
	UptimeS   int64  `json:"uptime_s"`
	Bye       string `json:"bye,omitempty"`
	Guard     *Guard `json:"guard,omitempty"`
	Bots      []Bot  `json:"bots,omitempty"`
	BackupAge int64  `json:"backup_age_s"`
}

// Status fills the health part of a ping (guard, bots, backup age).
type Status func() (g *Guard, bots []Bot, backupAgeS int64)

type Pinger struct {
	URL      string // http://watchdog.railway.internal:8080
	Token    string // X-Ping-Token
	Version  string
	Every    time.Duration
	AckAlarm time.Duration // no ack for this long -> Notify (5 min)
	Status   Status
	Notify   func(text string)
	HTTP     *http.Client
	Now      func() time.Time

	boot  string
	start time.Time

	mu      sync.Mutex
	lastAck time.Time
	alerted bool
}

func NewBoot() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (p *Pinger) init() {
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.HTTP == nil {
		p.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if p.Every == 0 {
		p.Every = time.Minute
	}
	if p.AckAlarm == 0 {
		p.AckAlarm = 5 * time.Minute
	}
	if p.boot == "" {
		p.boot = NewBoot()
		p.start = p.Now()
		p.lastAck = p.start
	}
}

// Boot is this process's id in the pings.
func (p *Pinger) Boot() string { p.init(); return p.boot }

// LastAck is when the watchdog last acknowledged a ping.
func (p *Pinger) LastAck() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastAck
}

func (p *Pinger) payload(bye string) Payload {
	pl := Payload{Boot: p.boot, Version: p.Version, UptimeS: int64(p.Now().Sub(p.start) / time.Second), Bye: bye}
	if p.Status != nil {
		pl.Guard, pl.Bots, pl.BackupAge = p.Status()
	}
	return pl
}

func (p *Pinger) send(ctx context.Context, pl Payload) error {
	raw, err := json.Marshal(pl)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/ping", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Ping-Token", p.Token)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	return nil
}

// Once sends one ping and updates the ack bookkeeping (alert after AckAlarm without an ack, and the recovery).
func (p *Pinger) Once(ctx context.Context) error {
	p.init()
	err := p.send(ctx, p.payload(""))
	now := p.Now()
	p.mu.Lock()
	var msg string
	if err == nil {
		p.lastAck = now
		if p.alerted {
			p.alerted = false
			msg = "🐕 watchdog снова принимает пинги."
		}
	} else if !p.alerted && now.Sub(p.lastAck) >= p.AckAlarm {
		p.alerted = true
		msg = fmt.Sprintf("🐕 watchdog не отвечает %d мин: если trader упадёт, тревоги не будет. Ошибка: %v",
			int(now.Sub(p.lastAck)/time.Minute), err)
	}
	p.mu.Unlock()
	if msg != "" {
		log.Printf("heartbeat: telegram: %s", msg)
		if p.Notify != nil {
			p.Notify(msg)
		}
	}
	return err
}

// Run pings at once and then every Every until ctx ends; then it sends a "bye" so a planned stop is not an alarm.
func (p *Pinger) Run(ctx context.Context) {
	p.init()
	log.Printf("heartbeat: pinging %s every %s (boot %s)", p.URL, p.Every, p.boot)
	fails := 0
	tick := func() {
		if err := p.Once(ctx); err != nil && ctx.Err() == nil {
			fails++
			if fails == 1 || fails%10 == 0 {
				log.Printf("heartbeat: ping failed (%d in a row): %v", fails, err)
			}
		} else if err == nil {
			if fails > 0 {
				log.Printf("heartbeat: ping ok again after %d failure(s)", fails)
			}
			fails = 0
		}
	}
	tick()
	t := time.NewTicker(p.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			bctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := p.send(bctx, p.payload("shutdown")); err != nil {
				log.Printf("heartbeat: bye: %v", err)
			} else {
				log.Print("heartbeat: bye sent")
			}
			cancel()
			return
		case <-t.C:
			tick()
		}
	}
}
