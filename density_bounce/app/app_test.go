package app

import (
	"io"
	"path/filepath"
	"testing"

	"densitybounce/internal/state"
	"densitybounce/internal/testkit"
)

func mapEnv(m map[string]string) Getenv { return func(k string) string { return m[k] } }

func TestAPaperStartForgetsAnOldLiveError(t *testing.T) {
	testkit.PinP(t)
	testkit.PinRisk(t)
	path := filepath.Join(t.TempDir(), "s.json")
	old, err := state.Open(path, 300)
	if err != nil {
		t.Fatal(err)
	}
	old.Out = io.Discard
	old.Event("error", "bounce.density: live trading is OFF - futures available balance 365.17 < 500 USDT", false)
	r, err := build(mapEnv(map[string]string{"MODE": "paper", "STATE_FILE": path}))
	if err != nil {
		t.Fatal(err)
	}
	st := r.Strategy()
	if st.LastError != nil || st.State != "running" || st.Mode != "paper" {
		t.Fatalf("%+v", st)
	}
	if len(r.Store.Errors()) == 0 { // the history stays
		t.Fatal("the error history was dropped")
	}
}

// The settings come only through Getenv: a process-wide MODE / STATE_FILE (another bot's) must not leak in.
func TestSettingsComeOnlyFromGetenv(t *testing.T) {
	testkit.PinP(t)
	testkit.PinRisk(t)
	t.Setenv("MODE", "live")
	t.Setenv("STATE_FILE", filepath.Join(t.TempDir(), "other.json"))
	path := filepath.Join(t.TempDir(), "mine.json")
	r, err := build(mapEnv(map[string]string{"STATE_FILE": path}))
	if err != nil {
		t.Fatal(err)
	}
	if r.Mode != "paper" || r.Store.Path() != path {
		t.Fatalf("mode %q path %q", r.Mode, r.Store.Path())
	}
}

func TestBadModeIsAnErrorNotAnExit(t *testing.T) {
	if _, err := build(mapEnv(map[string]string{"MODE": "both"})); err == nil {
		t.Fatal("want an error")
	}
}
