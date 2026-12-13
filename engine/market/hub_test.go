package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeBinance serves klines (n closed 1h bars + a forming one), exchangeInfo, premiumIndex and a websocket that
// sends whatever is pushed to it.
type fakeBinance struct {
	srv    *httptest.Server
	now    int64
	push   chan string
	mu     sync.Mutex
	paths  []string
	wsURLs []string
}

func newFake(t *testing.T) *fakeBinance {
	f := &fakeBinance{now: 100 * 3_600_000, push: make(chan string, 16)}
	up := websocket.Upgrader{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		switch r.URL.Path {
		case "/fapi/v1/klines":
			var rows [][]any
			for i := int64(90); i <= 100; i++ { // bar 100 is still forming
				o := i * 3_600_000
				rows = append(rows, []any{o, "1", "2", "0.5", fmt.Sprint(1 + float64(i)/100), "10", o + 3_599_999, "0", 5, "4"})
			}
			_ = json.NewEncoder(w).Encode(rows)
		case "/fapi/v1/exchangeInfo":
			_, _ = w.Write([]byte(`{"symbols":[{"symbol":"ETHUSDT","status":"TRADING","contractType":"PERPETUAL","filters":[
				{"filterType":"PRICE_FILTER","tickSize":"0.01"},{"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001"},
				{"filterType":"MIN_NOTIONAL","notional":"20"}]}]}`))
		case "/fapi/v1/premiumIndex":
			_, _ = w.Write([]byte(`{"markPrice":"1000","lastFundingRate":"0.0001","nextFundingTime":1}`))
		case "/stream":
			f.mu.Lock()
			f.wsURLs = append(f.wsURLs, r.URL.RawQuery)
			f.mu.Unlock()
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			for {
				select {
				case m := <-f.push:
					if err := c.WriteMessage(websocket.TextMessage, []byte(m)); err != nil {
						return
					}
				case <-r.Context().Done():
					return
				case <-time.After(3 * time.Second):
					return
				}
			}
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func kline(sym, iv string, open int64, c string, closed bool) string {
	return fmt.Sprintf(`{"stream":"%s@kline_%s","data":{"e":"kline","E":1,"s":"%s","k":{"t":%d,"T":%d,"s":"%s","i":"%s","f":100,"L":200,"o":"1","c":"%s","h":"3","l":"0.4","v":"10","n":100,"x":%v,"q":"10.5","V":"6","Q":"6.3","B":"0"}}}`,
		strings.ToLower(sym), iv, sym, open, open+3_599_999, sym, iv, c, closed)
}

func TestHub(t *testing.T) {
	f := newFake(t)
	h := New()
	h.REST = f.srv.URL
	h.WS = []string{"ws" + strings.TrimPrefix(f.srv.URL, "http") + "/stream"}
	h.Now = func() time.Time { return time.UnixMilli(f.now + 1000) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sub, err := h.Subscribe(ctx, []string{"ETHUSDT"}, []string{"1h"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	bars := h.Bars("ETHUSDT", "1h", 100)
	if len(bars) != 5 || bars[4].OpenTime != 99*3_600_000 || bars[4].TakerBuy != 4 {
		t.Fatalf("backfill: %d bars, last %+v (the forming bar must be left out, keep=5)", len(bars), bars[len(bars)-1])
	}
	go h.Run(ctx)

	f.push <- kline("ETHUSDT", "1h", 100*3_600_000, "1.5", false)
	ev := <-sub.C
	if ev.Tick == nil || ev.Tick.Price != 1.5 || ev.Tick.High != 3 {
		t.Fatalf("tick %+v", ev)
	}
	f.push <- kline("ETHUSDT", "1h", 100*3_600_000, "1.6", true)
	var closed *Candle
	for closed == nil {
		e := <-sub.C
		closed = e.Closed
	}
	if closed.Close != 1.6 || h.Bars("ETHUSDT", "1h", 1)[0].OpenTime != 100*3_600_000 {
		t.Fatalf("closed %+v", closed)
	}
	if h.Last("ETHUSDT") != 1.6 {
		t.Fatal("last", h.Last("ETHUSDT"))
	}
	f.mu.Lock()
	q := strings.Join(f.wsURLs, " ")
	f.mu.Unlock()
	if !strings.Contains(q, "ethusdt@kline_1h") {
		t.Fatal("streams", q)
	}

	rules, err := h.Rules(ctx)
	if err != nil || rules["ETHUSDT"].Step != 0.001 || rules["ETHUSDT"].MinNotional != 20 || !rules["ETHUSDT"].Trading {
		t.Fatal(rules, err)
	}
	prem, err := h.Premiums(ctx, []string{"ETHUSDT"})
	if err != nil || prem["ETHUSDT"].Rate != 0.0001 {
		t.Fatal(prem, err)
	}
	if st := h.Status(); !st.OK || st.Streams != 1 {
		t.Fatalf("status %+v", st)
	}

	// two bots share a series; the last one to leave frees it
	sub2, err := h.Subscribe(ctx, []string{"ETHUSDT"}, []string{"1h"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	sub.Close()
	if len(h.Bars("ETHUSDT", "1h", 10)) == 0 {
		t.Fatal("still subscribed by the second bot")
	}
	sub2.Close()
	if h.Bars("ETHUSDT", "1h", 10) != nil || h.Status().Streams != 0 {
		t.Fatal("series must be freed")
	}
	if _, err := h.Subscribe(ctx, []string{"ETHUSDT"}, []string{"7m"}, 3); err == nil {
		t.Fatal("unsupported interval")
	}
}

func TestSeriesGap(t *testing.T) {
	se := &series{keep: 3}
	se.push(Candle{OpenTime: 0}, 10)
	if se.push(Candle{OpenTime: 10}, 10) {
		t.Fatal("no gap")
	}
	if !se.push(Candle{OpenTime: 30}, 10) {
		t.Fatal("gap")
	}
	se.push(Candle{OpenTime: 40}, 10)
	if len(se.bars) != 3 || se.bars[0].OpenTime != 10 {
		t.Fatal(se.bars)
	}
	se.merge([]Candle{{OpenTime: 20}, {OpenTime: 40, Close: 9}})
	if len(se.bars) != 3 || se.bars[0].OpenTime != 20 || se.bars[2].Close != 9 {
		t.Fatal(se.bars)
	}
}
