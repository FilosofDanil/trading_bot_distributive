package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

type sent struct {
	chat    int64
	id      int
	files   map[string]string
	caption string
}

type fakeSender struct {
	next    int
	sent    []sent
	deleted []int
	fail    map[int64]bool
}

func (f *fakeSender) SendFile(chat int64, path, name, caption string) (int, error) {
	if f.fail[chat] {
		return 0, errors.New("telegram down")
	}
	fh, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		return 0, err
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		raw, _ := io.ReadAll(tr)
		files[h.Name] = string(raw)
	}
	f.next++
	f.sent = append(f.sent, sent{chat, f.next, files, caption})
	return f.next, nil
}

func (f *fakeSender) Delete(chat int64, id int) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func setup(t *testing.T) (string, *fakeSender, *Backup) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"a":1}`), 0o600))
	must(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "sub", "trades.jsonl"), []byte("x\ny\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "secret.key"), []byte("k"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "state.json.tmp"), []byte("half"), 0o600))
	must(t, os.MkdirAll(filepath.Join(dir, "lost+found"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "lost+found", "x"), []byte("x"), 0o600))
	fs := &fakeSender{fail: map[int64]bool{}}
	b := New(Config{Dir: dir, StateFile: filepath.Join(dir, "backup_state.json"), TempDir: t.TempDir(),
		Chats: []int64{7}, At: 3 * time.Hour, Sender: fs})
	return dir, fs, b
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotContentsAndOnlyTheLatestIsKept(t *testing.T) {
	dir, fs, b := setup(t)
	st, err := b.Make(context.Background(), "test")
	must(t, err)
	got := fs.sent[0].files
	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "state.json" || names[1] != "sub/trades.jsonl" || got["sub/trades.jsonl"] != "x\ny\n" {
		t.Fatalf("archive holds %v", names)
	}
	if st.Files != 2 || st.Msgs[7] != 1 || len(st.SHA256) != 64 {
		t.Fatalf("state %+v", st)
	}
	// the temporary archive is gone
	if left, _ := filepath.Glob(filepath.Join(b.cfg.TempDir, "*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// second snapshot: the first message is deleted, the state file names the new one
	_, err = b.Make(context.Background(), "test")
	must(t, err)
	if len(fs.deleted) != 1 || fs.deleted[0] != 1 {
		t.Fatalf("deleted %v", fs.deleted)
	}
	b2 := New(Config{Dir: dir, StateFile: filepath.Join(dir, "backup_state.json"), Sender: fs})
	if b2.Last().Msgs[7] != 2 {
		t.Fatalf("persisted %+v", b2.Last())
	}
	// the record itself travels in the next snapshot, the key never does
	if _, ok := fs.sent[1].files["backup_state.json"]; !ok {
		t.Fatal("backup_state.json not archived")
	}
}

func TestFailedDeliveryKeepsThePreviousSnapshot(t *testing.T) {
	_, fs, b := setup(t)
	_, err := b.Make(context.Background(), "test")
	must(t, err)
	fs.fail[7] = true
	if _, err := b.Make(context.Background(), "test"); err == nil {
		t.Fatal("want an error")
	}
	if len(fs.deleted) != 0 || b.Last().Msgs[7] != 1 {
		t.Fatalf("the old snapshot must stay: deleted %v last %+v", fs.deleted, b.Last())
	}
}

func TestNextRun(t *testing.T) {
	at := 3 * time.Hour
	cases := map[string]string{
		"2026-12-13T02:59:00Z": "2026-12-13T03:00:00Z",
		"2026-12-13T03:00:00Z": "2026-12-14T03:00:00Z",
		"2026-12-13T21:00:00Z": "2026-12-14T03:00:00Z",
	}
	for in, want := range cases {
		now, _ := time.Parse(time.RFC3339, in)
		if got := NextRun(now, at).Format(time.RFC3339); got != want {
			t.Errorf("%s: got %s want %s", in, got, want)
		}
	}
}
