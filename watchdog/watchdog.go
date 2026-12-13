package main

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

const prefix = "🐕 watchdog: "

// Config holds the watchdog timing rules.
type Config struct {
	SilenceAfter    time.Duration
	RepeatEvery     time.Duration
	GraceAfterStart time.Duration
	ByeGrace        time.Duration
	GuardStale      time.Duration
	DupWindow       time.Duration
}

// Guard is the risk guard section of a ping.
type Guard struct {
	Accounts   int    `json:"accounts"`
	LastOKAgeS int64  `json:"last_ok_age_s"`
	LastError  string `json:"last_error"`
}

// BotStatus is one bot entry of a ping.
type BotStatus struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
}

// Ping is the body the trader sends every minute.
type Ping struct {
	Boot      string      `json:"boot"`
	Version   string      `json:"version"`
	UptimeS   int64       `json:"uptime_s"`
	Bye       string      `json:"bye"`
	Guard     *Guard      `json:"guard"`
	Bots      []BotStatus `json:"bots"`
	BackupAge int64       `json:"backup_age_s"`
}

type bootInfo struct {
	firstSeen time.Time
	lastSeen  time.Time
	bye       bool
}

// Watchdog is the state machine. All methods are safe for concurrent use.
type Watchdog struct {
	cfg    Config
	now    func() time.Time
	notify func(string)

	mu               sync.Mutex
	start            time.Time
	seen             bool
	lastPing         time.Time
	lastBoot         string
	lastBye          bool
	silenceAlerted   bool
	lastSilenceAlert time.Time
	guardAlerted     bool
	lastGuardAlert   time.Time
	lastGuard        *Guard
	lastDupAlert     time.Time
	dupAlerted       bool
	boots            map[string]*bootInfo
}

// NewWatchdog creates the state machine; notify must not block.
func NewWatchdog(cfg Config, now func() time.Time, notify func(string)) *Watchdog {
	return &Watchdog{cfg: cfg, now: now, notify: notify, start: now(), boots: map[string]*bootInfo{}}
}

func (w *Watchdog) send(text string) {
	log.Printf("alert: %s", text)
	w.notify(prefix + text)
}

func mins(d time.Duration) int { return int(d / time.Minute) }

// HandlePing processes one ping from the trader.
func (w *Watchdog) HandlePing(p Ping) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()

	prevSeen, prevLast, prevBoot, prevBye := w.seen, w.lastPing, w.lastBoot, w.lastBye
	_, known := w.boots[p.Boot]
	newBoot := p.Boot != prevBoot && !known // two live copies alternating are reported by evalDup, not as restarts
	if !known {
		log.Printf("first ping of boot %s (version %q)", p.Boot, p.Version)
		w.boots[p.Boot] = &bootInfo{firstSeen: now}
	}
	bi := w.boots[p.Boot]
	bi.lastSeen = now
	bi.bye = p.Bye != ""

	downFrom := prevLast
	if !prevSeen {
		downFrom = w.start
	}
	down := now.Sub(downFrom)

	switch {
	case w.silenceAlerted:
		suffix := ""
		if newBoot && prevSeen {
			suffix = " (перезапуск)"
		}
		log.Printf("transition: silent -> alive")
		w.send(fmt.Sprintf("🟢 trader снова на связи, простой ~%d мин%s", mins(down), suffix))
		w.silenceAlerted = false
	case prevSeen && newBoot:
		if prevBye {
			w.send(fmt.Sprintf("ℹ️ trader перезапущен штатно (деплой/рестарт), простой %d с", int(down.Seconds())))
		} else {
			w.send(fmt.Sprintf("ℹ️ trader перезапустился без штатной остановки (простой %d с)", int(down.Seconds())))
		}
	}

	w.seen = true
	w.lastPing = now
	w.lastBoot = p.Boot
	w.lastBye = p.Bye != ""
	if p.Bye != "" {
		log.Printf("trader says bye: %s", p.Bye)
	}
	w.lastGuard = p.Guard
	w.evalGuard(now)
	w.evalDup(now)
}

// Tick is called every few seconds to detect silence and repeat alerts.
func (w *Watchdog) Tick() {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	w.evalSilence(now)
	if w.seen && now.Sub(w.lastPing) <= w.cfg.SilenceAfter {
		w.evalGuard(now)
	}
	w.evalDup(now)
}

func (w *Watchdog) evalSilence(now time.Time) {
	if !w.seen {
		up := now.Sub(w.start)
		if up > w.cfg.GraceAfterStart && w.dueSilence(now) {
			w.markSilence(now)
			w.send(fmt.Sprintf("🔴 от trader не было ни одного пинга за %d мин после запуска watchdog", mins(up)))
		}
		return
	}
	quiet := now.Sub(w.lastPing)
	if quiet <= w.cfg.SilenceAfter {
		return
	}
	if w.lastBye && quiet < w.cfg.ByeGrace {
		return
	}
	if !w.dueSilence(now) {
		return
	}
	w.markSilence(now)
	if w.lastBye {
		w.send(fmt.Sprintf("🔴 trader не вернулся после остановки: тишина %d мин (последний пинг %s UTC)",
			mins(quiet), w.lastPing.UTC().Format("15:04")))
		return
	}
	w.send(fmt.Sprintf("🔴 trader молчит %d мин (последний пинг %s UTC)", mins(quiet), w.lastPing.UTC().Format("15:04")))
}

func (w *Watchdog) dueSilence(now time.Time) bool {
	return !w.silenceAlerted || now.Sub(w.lastSilenceAlert) >= w.cfg.RepeatEvery
}

func (w *Watchdog) markSilence(now time.Time) {
	if !w.silenceAlerted {
		log.Printf("transition: alive -> silent")
	}
	w.silenceAlerted = true
	w.lastSilenceAlert = now
}

func (w *Watchdog) evalGuard(now time.Time) {
	g := w.lastGuard
	stale := g != nil && g.Accounts > 0 && time.Duration(g.LastOKAgeS)*time.Second > w.cfg.GuardStale
	if stale {
		if w.guardAlerted && now.Sub(w.lastGuardAlert) < w.cfg.RepeatEvery {
			return
		}
		if !w.guardAlerted {
			log.Printf("transition: guard ok -> blind")
		}
		w.guardAlerted = true
		w.lastGuardAlert = now
		msg := fmt.Sprintf("🟠 риск-гард слепой: последняя успешная проверка счёта %d мин назад", g.LastOKAgeS/60)
		if g.LastError != "" {
			e := g.LastError
			if r := []rune(e); len(r) > 300 {
				e = string(r[:300])
			}
			msg += ": " + e
		}
		w.send(msg)
		return
	}
	if w.guardAlerted {
		w.guardAlerted = false
		log.Printf("transition: guard blind -> ok")
		w.send("🟢 риск-гард снова видит счёт")
	}
}

func (w *Watchdog) evalDup(now time.Time) {
	for id, b := range w.boots {
		if now.Sub(b.lastSeen) > time.Hour {
			delete(w.boots, id)
		}
	}
	// Two copies = an older boot still pings after a newer one appeared. A crash restart (the old boot simply
	// stops, without a bye) is therefore not a duplicate, however close the two pings are.
	dup := map[string]bool{}
	for oldID, o := range w.boots {
		if o.bye || now.Sub(o.lastSeen) > w.cfg.DupWindow {
			continue
		}
		for newID, n := range w.boots {
			if newID == oldID || n.bye || now.Sub(n.lastSeen) > w.cfg.DupWindow {
				continue
			}
			if n.firstSeen.After(o.firstSeen) && o.lastSeen.After(n.firstSeen) {
				dup[oldID], dup[newID] = true, true
			}
		}
	}
	if len(dup) < 2 {
		return
	}
	var live []string
	for id := range dup {
		live = append(live, id)
	}
	if w.dupAlerted && now.Sub(w.lastDupAlert) < w.cfg.RepeatEvery {
		return
	}
	w.dupAlerted = true
	w.lastDupAlert = now
	sort.Strings(live)
	log.Printf("transition: duplicate boots %v", live)
	w.send(fmt.Sprintf("🔴 работают две копии trader одновременно (boot %s)", strings.Join(live, ", ")))
}
