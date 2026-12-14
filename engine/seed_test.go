package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseSeed(t *testing.T) {
	ls := ParseSeed("a1 fake.kind capital=200 # comment\n\n ; b2 fake.kind pivot_k=6;bad;# only a comment\nc3 fake.kind x=1 x=2")
	if len(ls) != 4 {
		t.Fatalf("%+v", ls)
	}
	if ls[0].Name != "a1" || ls[0].Kind != "fake.kind" || ls[0].Set["capital"] != "200" || ls[0].Err != nil {
		t.Fatalf("%+v", ls[0])
	}
	if ls[1].Name != "b2" || ls[1].Set["pivot_k"] != "6" || ls[2].Err == nil || ls[3].Err == nil {
		t.Fatalf("%+v", ls)
	}
}

func TestSeed(t *testing.T) {
	root := t.TempDir()
	var started sync.Map
	m, err := New(Config{Root: root, Token: func() string { return "tok" }}, fakeKind(&started))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)

	rep := m.Seed("s.a fake.kind capital=200 pivot_k=6\ns.b fake.kind\ns.a fake.kind\ns.c nokind\ns.d fake.kind nope=1")
	all := strings.Join(rep, "\n")
	for _, want := range []string{"s.a создан", "s.b создан", "s.a указан дважды", "s.c не создан", "s.d не создан"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in\n%s", want, all)
		}
	}
	a, _ := m.reg.Get("s.a")
	if a.Rev != 1 || a.Capital != 200 || a.Params.Int("pivot_k") != 6 || a.CreatedBy != 0 || a.Note != SeedNote {
		t.Fatalf("%+v", a)
	}
	waitFor(t, func() bool { st, ok := m.Status("s.a"); return ok && st == "" })

	// the same variable again (a redeploy): nothing happens
	if rep := m.Seed("s.a fake.kind capital=200 pivot_k=6\ns.b fake.kind"); len(rep) != 0 {
		t.Fatal(rep)
	}
	// a changed line: a new revision; notify alone is a change too
	rep = m.Seed("s.a fake.kind capital=200 pivot_k=7\ns.b fake.kind notify=all")
	if len(rep) != 2 || !strings.Contains(rep[0], "s.a: новая ревизия") || !strings.Contains(rep[1], "s.b: новая ревизия") {
		t.Fatal(rep)
	}
	if a, _ := m.reg.Get("s.a"); a.Params.Int("pivot_k") != 7 || a.Rev == 1 {
		t.Fatalf("%+v", a)
	}
	// Telegram has the last word: an edited bot and a retired bot are left alone
	if out := m.cmdEdit(5, "s.a stop_atr=2"); !strings.Contains(out[0], "Новая ревизия") {
		t.Fatal(out)
	}
	if out := m.cmdDel("s.b да"); !strings.Contains(out[0], "выведен") {
		t.Fatal(out)
	}
	if rep := m.Seed("s.a fake.kind pivot_k=9\ns.b fake.kind capital=50"); len(rep) != 0 {
		t.Fatal(rep)
	}
	if a, _ := m.reg.Get("s.a"); a.Params.Int("pivot_k") != 7 || a.CreatedBy != 5 {
		t.Fatalf("%+v", a)
	}
	if _, ok := m.reg.Get("s.b"); ok {
		t.Fatal("a retired bot came back")
	}
	cancel()
	m.Wait(5 * time.Second)
}
