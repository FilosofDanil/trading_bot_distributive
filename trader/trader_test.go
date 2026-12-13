package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeExport serves files like tools/volexport.
func fakeExport(t *testing.T, files map[string]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Control-Token") != "tok" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/files":
			var out []remoteFile
			for n, c := range files {
				s := sha256.Sum256([]byte(c))
				out = append(out, remoteFile{Name: n, Size: int64(len(c)), SHA256: hex.EncodeToString(s[:])})
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/file":
			c, ok := files[r.URL.Query().Get("name")]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_, _ = w.Write([]byte(c))
		default:
			w.WriteHeader(404)
		}
	}))
}

func TestMigrateCopiesOnceAndNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	a := fakeExport(t, map[string]string{"bounce_live_state.json": `{"n":74}`, "j/trades.jsonl": "1\n2\n"})
	defer a.Close()
	b := fakeExport(t, map[string]string{"carry_live_state.json": `{"c":300}`, "state.json": "theirs"})
	defer b.Close()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := migrate(context.Background(), []string{a.URL, " " + b.URL + "/ "}, "tok", dir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Copied != 3 || len(rep.Conflicts) != 1 || rep.Conflicts[0] != "state.json" {
		t.Fatalf("report %+v", rep)
	}
	for name, want := range map[string]string{"bounce_live_state.json": `{"n":74}`, "j/trades.jsonl": "1\n2\n",
		"carry_live_state.json": `{"c":300}`, "state.json": "ours"} {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	// second start: both sources are marked done, nothing is fetched (the bots have changed the files since)
	if err := os.WriteFile(filepath.Join(dir, "bounce_live_state.json"), []byte(`{"n":75}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err = migrate(context.Background(), []string{a.URL, b.URL}, "tok", dir, time.Second)
	if err != nil || rep.Done != 2 || rep.Copied != 0 || len(rep.Conflicts) != 0 {
		t.Fatalf("second run %+v %v", rep, err)
	}
}

func TestMigrateFailsOnBadTokenAndRefusesTraversal(t *testing.T) {
	dir := t.TempDir()
	a := fakeExport(t, map[string]string{"x": "1"})
	defer a.Close()
	if _, err := migrate(context.Background(), []string{a.URL}, "wrong", dir, 0); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want 401, got %v", err)
	}
	for _, n := range []string{"../x", "/etc/passwd", "a/../../b", `a\b`, ""} {
		if _, err := localPath(dir, n); err == nil {
			t.Errorf("%q accepted", n)
		}
	}
}

func TestEnvPrefixes(t *testing.T) {
	t.Setenv("MODE", "live") // a process-wide value must not reach the bots
	t.Setenv("CARRY_MODE", "paper")
	t.Setenv("CARRY_CAPITAL", "300")
	t.Setenv("BOUNCE_MODE", "live")
	if v, _ := carryEnv("MODE"); v != "paper" {
		t.Fatalf("carry MODE %q", v)
	}
	if v, _ := carryEnv("CARRY_CAPITAL"); v != "300" {
		t.Fatalf("carry capital %q", v)
	}
	if _, ok := carryEnv("MAX_COINS"); ok {
		t.Fatal("unset CARRY_MAX_COINS reported as set")
	}
	if bounceEnv("MODE") != "live" || bounceEnv("NOTIONAL") != "" {
		t.Fatal("bounce env")
	}
	if got := enabledBots(" Funding , bounce,x"); len(got) != 2 || got[0] != "funding" || got[1] != "bounce" {
		t.Fatalf("bots %v", got)
	}
}

func TestLazyHandler(t *testing.T) {
	l := newLazy("starting")
	rec := httptest.NewRecorder()
	l.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/health", nil))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "starting") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	l.set(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	rec = httptest.NewRecorder()
	l.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 204 {
		t.Fatal(rec.Code)
	}
	l.fail("stopped: panic")
	rec = httptest.NewRecorder()
	l.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "panic") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// Both bots build side by side in one process (paper mode, no network) and answer their API in memory, each
// with its own state file.
func TestBothBotsInOneProcess(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONTROL_TOKEN", "tok")
	t.Setenv("CARRY_MODE", "paper")
	t.Setenv("CARRY_STATE_FILE", filepath.Join(dir, "carry_state.json"))
	t.Setenv("BOUNCE_MODE", "paper")
	t.Setenv("BOUNCE_STATE_FILE", filepath.Join(dir, "bounce_state.json"))
	t.Setenv("STATE_FILE", filepath.Join(dir, "state.json")) // control's: must not be used by the bots
	for _, name := range []string{"funding", "bounce"} {
		_, h, err := build(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		req := httptest.NewRequest("GET", "/v1/strategies", nil)
		req.Header.Set("X-Control-Token", "tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		var ss []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &ss); err != nil || len(ss) != 1 || ss[0]["mode"] != "paper" {
			t.Fatalf("%s: %s %v", name, rec.Body, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err == nil {
		t.Fatal("a bot wrote control's state file")
	}
}
