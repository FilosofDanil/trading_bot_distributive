package market

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestLiveTicks counts the ticks of real Binance streams (MARKET_LIVE=<seconds>; skipped otherwise).
func TestLiveTicks(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("MARKET_LIVE"))
	if secs <= 0 {
		t.Skip("MARKET_LIVE=<seconds> reads Binance")
	}
	h := New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)
	sub, err := h.Subscribe(ctx, []string{"ETHUSDT", "SOLUSDT"}, []string{"5m", "4h"}, 60)
	if err != nil {
		t.Fatal(err)
	}
	sub2, err := h.Subscribe(ctx, []string{"ETHUSDT"}, []string{"1h"}, 60)
	if err != nil {
		t.Fatal(err)
	}
	ticks := map[string]int{}
	end := time.After(time.Duration(secs) * time.Second)
	first, last := time.Time{}, time.Time{}
	for {
		select {
		case ev := <-sub.C:
			if ev.Tick != nil {
				ticks[ev.Sym]++
				if first.IsZero() {
					first = time.Now()
				}
				last = time.Now()
			}
		case <-sub2.C:
		case <-end:
			t.Logf("ticks %v, first after start %v, last %v ago; hub %+v", ticks, first, time.Since(last), h.Status())
			if ticks["ETHUSDT"] < secs {
				t.Fatalf("too few ticks: %v", ticks)
			}
			return
		}
	}
}
