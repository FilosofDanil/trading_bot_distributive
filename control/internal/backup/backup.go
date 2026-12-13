// Package backup keeps exactly one snapshot of the state directory (/data): a tar.gz that is written to a temporary
// file as a stream (never held in memory), sent to the owner's Telegram chat, and then the previous snapshot's
// message is deleted. So the latest snapshot is always in the chat and nothing older piles up, neither on the
// volume nor in Telegram. It runs every day at a fixed UTC time, once after a start when the last one is older
// than a day, and on /backup.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// MaxSize is under the Bot API upload limit (50 MB).
const MaxSize = 49 << 20

// Sender delivers the archive and removes an old message (the Telegram API in production, a fake in tests).
type Sender interface {
	SendFile(chatID int64, path, name, caption string) (msgID int, err error)
	Delete(chatID int64, msgID int) error
}

// State is the record of the latest snapshot (StateFile, JSON).
type State struct {
	At     time.Time        `json:"at"`
	Reason string           `json:"reason"`
	Files  int              `json:"files"`
	Size   int64            `json:"size"`
	SHA256 string           `json:"sha256"`
	Msgs   map[int64]int    `json:"msgs"` // chat id -> message id of the snapshot in that chat
	Errors map[int64]string `json:"errors,omitempty"`
}

type Config struct {
	Dir       string        // the directory to archive (the volume)
	StateFile string        // where State is kept (inside Dir is fine)
	TempDir   string        // for the archive while it is sent ("" = os.TempDir())
	Chats     []int64       // owners' private chats
	At        time.Duration // time of day, UTC (3h = 03:00)
	BootDelay time.Duration // wait after a start before the catch-up snapshot (2 min)
	Sender    Sender
	Now       func() time.Time
}

type Backup struct {
	cfg  Config
	mu   sync.Mutex // one snapshot at a time
	smu  sync.Mutex // guards last
	last State
}

func New(cfg Config) *Backup {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.BootDelay == 0 {
		cfg.BootDelay = 2 * time.Minute
	}
	b := &Backup{cfg: cfg}
	if raw, err := os.ReadFile(cfg.StateFile); err == nil {
		_ = json.Unmarshal(raw, &b.last)
	}
	return b
}

// Last returns the record of the latest snapshot (zero At = none yet).
func (b *Backup) Last() State {
	b.smu.Lock()
	defer b.smu.Unlock()
	return b.last
}

// skip leaves out files that must not or need not travel: keys, temporary files, the filesystem's lost+found.
func skip(rel string, d fs.DirEntry) bool {
	name := d.Name()
	if d.IsDir() {
		return name == "lost+found"
	}
	return strings.HasSuffix(name, ".key") || strings.HasSuffix(name, ".tmp") || strings.HasPrefix(name, ".tmp")
}

// write streams Dir into w as tar.gz and returns the number of files.
func (b *Backup) write(w io.Writer) (int, error) {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	n := 0
	var paths []string
	err := filepath.WalkDir(b.cfg.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(b.cfg.Dir, p)
		if rel == "." {
			return nil
		}
		if skip(rel, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := addFile(tw, b.cfg.Dir, p); err != nil {
			if errors.Is(err, fs.ErrNotExist) { // removed while walking (a rotated file): not part of this snapshot
				continue
			}
			return 0, err
		}
		n++
	}
	if err := tw.Close(); err != nil {
		return 0, err
	}
	return n, gz.Close()
}

// addFile copies exactly the size seen at open time: an append-only journal that grows meanwhile is cut at that point.
func addFile(tw *tar.Writer, dir, p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	rel, _ := filepath.Rel(dir, p)
	hdr := &tar.Header{Name: filepath.ToSlash(rel), Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, fi.Size()); err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	return nil
}

// Make takes a snapshot now, sends it to every chat and deletes the previous snapshot's messages.
func (b *Backup) Make(ctx context.Context, reason string) (State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.cfg.Now().UTC()
	f, err := os.CreateTemp(b.cfg.TempDir, "snapshot-*.tar.gz")
	if err != nil {
		return State{}, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	files, err := b.write(io.MultiWriter(f, h))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return State{}, fmt.Errorf("archive: %w", err)
	}
	fi, err := os.Stat(tmp)
	if err != nil {
		return State{}, err
	}
	if fi.Size() > MaxSize {
		return State{}, fmt.Errorf("archive is %d MB, over the Telegram limit", fi.Size()>>20)
	}
	st := State{At: now, Reason: reason, Files: files, Size: fi.Size(), SHA256: hex.EncodeToString(h.Sum(nil)),
		Msgs: map[int64]int{}}
	name := "data_" + now.Format("2006-01-02_1504") + ".tar.gz"
	caption := fmt.Sprintf("🗄 Снимок /data · %s UTC · %d файл(ов) · %s · sha256 %s…\nХранится только этот снимок: предыдущий удалён.",
		now.Format("02.01 15:04"), files, human(fi.Size()), st.SHA256[:12])
	for _, chat := range b.cfg.Chats {
		if ctx.Err() != nil {
			return State{}, ctx.Err()
		}
		id, err := b.cfg.Sender.SendFile(chat, tmp, name, caption)
		if err != nil {
			if st.Errors == nil {
				st.Errors = map[int64]string{}
			}
			st.Errors[chat] = err.Error()
			continue
		}
		st.Msgs[chat] = id
	}
	if len(st.Msgs) == 0 {
		return st, fmt.Errorf("not delivered: %v", st.Errors)
	}
	prev := b.Last()
	for chat, id := range prev.Msgs {
		if st.Msgs[chat] == 0 { // not delivered there this time: keep the old one
			continue
		}
		if err := b.cfg.Sender.Delete(chat, id); err != nil {
			log.Printf("backup: delete the previous snapshot (chat %d msg %d): %v", chat, id, err)
		}
	}
	b.smu.Lock()
	b.last = st
	b.smu.Unlock()
	if err := saveJSON(b.cfg.StateFile, st); err != nil {
		log.Printf("backup: save %s: %v", b.cfg.StateFile, err)
	}
	log.Printf("backup: %s snapshot sent (%d files, %s, sha256 %s, chats %d)", reason, files, human(st.Size), st.SHA256[:12], len(st.Msgs))
	return st, nil
}

// Run takes the daily snapshot at cfg.At UTC, and one shortly after start when the last one is older than a day.
// onErr reports a failed snapshot (a Telegram alert in production).
func (b *Backup) Run(ctx context.Context, onErr func(error)) {
	run := func(reason string) {
		if _, err := b.Make(ctx, reason); err != nil && ctx.Err() == nil {
			log.Printf("backup: %s: %v", reason, err)
			if onErr != nil {
				onErr(err)
			}
		}
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(b.cfg.BootDelay):
	}
	if last := b.Last().At; last.IsZero() || b.cfg.Now().Sub(last) > 24*time.Hour {
		run("catch-up")
	}
	for {
		wait := NextRun(b.cfg.Now(), b.cfg.At).Sub(b.cfg.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			run("daily")
		}
	}
}

// NextRun is the next moment at time of day `at` (UTC) strictly after now.
func NextRun(now time.Time, at time.Duration) time.Time {
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	next := day.Add(at)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

func saveJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func human(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
