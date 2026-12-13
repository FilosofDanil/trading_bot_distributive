// Package swingkind runs SwingBot's strategies (engine/swing) as engine kinds: swing.bounce (4h zones, decided on a
// rolling 4h candle every 5 minutes, mode bounce or breakout) and swing.breakout (4h levels, decided at every 1h
// close: breakout, fake-out or both). Paper only: the paper book (engine/paper) on the live Binance tape.
package swingkind

import (
	"engine"
	"engine/swing"
)

// Version of the kinds' code (written into every new bot's spec).
const Version = "1.0.0"

// Universe is the SwingBot default: large, liquid perpetuals; BTCUSDT left out on purpose (the owner trades it by
// hand).
var Universe = []string{"ETHUSDT", "SOLUSDT", "XRPUSDT", "DOGEUSDT", "ADAUSDT", "LINKUSDT", "AVAXUSDT", "LTCUSDT",
	"BNBUSDT", "DOTUSDT", "BCHUSDT", "TRXUSDT"}

func p(key string, t engine.Type, def any, lo, hi float64, help string) engine.ParamDef {
	return engine.ParamDef{Key: key, Type: t, Default: def, Min: lo, Max: hi, Help: help}
}

func risk(key string, t engine.Type, def any, lo, hi float64, help string) engine.ParamDef {
	d := p(key, t, def, lo, hi, help)
	d.Group = "risk"
	return d
}

func cost(key string, def, lo, hi float64, help string) engine.ParamDef {
	d := p(key, engine.Float, def, lo, hi, help)
	d.Group = "costs"
	return d
}

// common risk, size and cost parameters of both kinds
func riskDefs(maxHold int, holdHelp string) []engine.ParamDef {
	return []engine.ParamDef{
		{Key: "symbols", Type: engine.Symbols, Default: Universe, Group: "risk", Help: "символы через запятую"},
		risk("notional", engine.Float, 12.0, 0, 100000, "USDT на сделку (номинал; если минимум биржи больше — берётся минимум); 0 — размер от риска risk_pct"),
		risk("risk_pct", engine.Float, 0.0, 0, 10, "% капитала под риском до стопа (работает при notional=0)"),
		risk("leverage", engine.Int, 2, 1, 20, "плечо: номинал сделки и всех позиций ≤ капитал × плечо"),
		risk("max_open", engine.Int, 3, 1, 20, "позиций одновременно (с ожидающими входами)"),
		risk("max_total", engine.Float, 40.0, 0, 1000000, "общий номинал позиций, USDT (0 — только капитал × плечо)"),
		risk("cooldown_h", engine.Float, 4.0, 0, 240, "часов без повторного входа по символу после сделки"),
		risk("max_hold_bars", engine.Int, maxHold, 1, 2000, holdHelp),
		risk("halt_dd_pct", engine.Float, 50.0, 1, 100, "просадка капитала, %, после которой новые входы остановлены"),
		cost("fee_taker", 0.05, 0, 1, "комиссия taker, % (вход по рынку, стоп, выход по времени)"),
		cost("fee_maker", 0.02, -0.1, 1, "комиссия maker, % (тейк — лимитный ордер)"),
		cost("slippage", 0.02, 0, 2, "проскальзывание рыночного исполнения, %"),
		cost("latency_ms", 500, 0, 60000, "задержка от решения до исполнения входа, мс"),
	}
}

// Bounce is the swing.bounce kind.
func Bounce() *engine.Kind {
	lb := swing.LiveBounce()
	defs := []engine.ParamDef{
		{Key: "setup", Type: engine.Enum, Default: lb.Mode, Choices: []string{"bounce", "breakout"},
			Help: "bounce — отскок от зоны, breakout — пробой зоны закрытием 4h-свечи"},
		p("trend_bars", engine.Int, lb.TrendBars, 0, 1300, "фильтр тренда: торговать по стороне цены от SMA стольких 4h-баров (0 — выкл)"),
		p("pivot_k", engine.Int, lb.PivotK, 1, 30, "пивот: экстремум среди k баров слева и справа"),
		p("zone_atr", engine.Float, lb.ZoneATR, 0.05, 5, "пивоты ближе этого × ATR склеиваются в одну зону"),
		p("min_touches", engine.Int, lb.MinTouches, 1, 20, "минимум касаний зоны"),
		p("test_atr", engine.Float, lb.TestATR, 0, 5, "bounce: тень дошла до зоны ± это × ATR; breakout: закрытие за зоной на это × ATR"),
		p("stop_atr", engine.Float, lb.StopATR, 0.05, 10, "стоп за зоной на это × ATR"),
		p("rr_min", engine.Float, lb.RRMin, 0.2, 20, "bounce: минимум прибыль/риск до следующей зоны; breakout: тейк = это × риск"),
		p("lookback_bars", engine.Int, lb.LookbackBars, 50, 1400, "окно уровней, 4h-баров (540 = 90 дней)"),
		p("atr_len", engine.Int, lb.ATRLen, 2, 200, "длина ATR, баров"),
	}
	return &engine.Kind{Name: "swing.bounce", Title: "Swing: отскок / пробой 4h-зон (SwingBot)", Version: Version,
		Help: "Зоны поддержки и сопротивления из подтверждённых 4h-пивотов. Решение каждые 5 минут по скользящей " +
			"4h-свече (48 пятиминуток), как в Python-боте. Стоп за зоной, тейк у следующей зоны (bounce) или " +
			"rr_min × риск (breakout), выход по времени через max_hold_bars × 4 ч. По умолчанию — параметры, с " +
			"которыми торговал Python-бот (data/params.json).",
		Params: append(defs, riskDefs(lb.MaxHoldBars, "выход по времени через столько 4h-баров (42 = 7 дней)")...),
		Modes:  []engine.Mode{engine.Paper}, Start: start(flavorBounce)}
}

// Breakout is the swing.breakout kind (flow.py).
func Breakout() *engine.Kind {
	lf := swing.LiveFlow()
	defs := []engine.ParamDef{
		{Key: "setups", Type: engine.Enum, Default: lf.Setups, Choices: []string{"breakout", "fakeout", "both"},
			Help: "breakout — пробой уровня, fakeout — ложный пробой (закол) против него, both — оба"},
		p("pivot_k", engine.Int, lf.PivotK, 1, 30, "пивот 4h: экстремум среди k баров слева и справа"),
		p("zone_atr", engine.Float, lf.ZoneATR, 0.05, 5, "пивоты ближе этого × ATR(4h) — одна зона"),
		p("min_touches", engine.Int, lf.MinTouches, 1, 20, "минимум касаний уровня"),
		p("lookback_bars", engine.Int, lf.LookbackBars, 50, 1400, "окно уровней, 4h-баров"),
		p("atr_len", engine.Int, lf.ATRLen, 2, 200, "длина ATR(4h)"),
		p("break_atr", engine.Float, lf.BreakATR, 0, 5, "пробой: закрытие 1h за уровнем на это × ATR"),
		p("acc_bars", engine.Int, lf.AccBars, 2, 100, "накопление: окно, 1h-баров"),
		p("acc_atr", engine.Float, lf.AccATR, 0.05, 10, "накопление: глубина сжатия под уровнем, × ATR"),
		p("acc_tests", engine.Int, lf.AccTests, 0, 100, "накопление: баров, давивших на уровень"),
		p("vol_k", engine.Float, lf.VolK, 0, 20, "активная лента: объём бара пробоя / медиана за неделю"),
		p("delta_min", engine.Float, lf.DeltaMin, -1, 1, "активная лента: taker-дельта в сторону пробоя"),
		p("liq_touches", engine.Int, lf.LiqTouches, 1, 50, "ликвидность за уровнем: касаний (или бар расширения)"),
		p("expand_k", engine.Float, lf.ExpandK, 0, 20, "бар расширения: диапазон / медиана"),
		p("stop_atr", engine.Float, lf.StopATR, 0.05, 10, "пробой: стоп обратно за уровнем, × ATR"),
		p("poke_atr", engine.Float, lf.PokeATR, 0, 5, "закол: тень за уровнем на это × ATR"),
		p("approach_bars", engine.Int, lf.ApproachBars, 1, 100, "закол: окно резкого подхода, 1h-баров"),
		p("approach_atr", engine.Float, lf.ApproachATR, 0, 20, "закол: подход к уровню на это × ATR за окно"),
		p("weak_k", engine.Float, lf.WeakK, 0, 20, "закол: слабая лента — объём / медиана не больше"),
		p("weak_delta", engine.Float, lf.WeakDelta, -1, 1, "закол: дельта не толкает сквозь уровень"),
		p("fake_stop_atr", engine.Float, lf.FakeStopATR, 0, 10, "закол: стоп за экстремумом тени, × ATR"),
		p("rr", engine.Float, lf.RR, 0.2, 20, "тейк = rr × риск"),
		p("vol_window", engine.Int, lf.VolWindow, 10, 1000, "окно медианы объёма и диапазона, 1h-баров"),
	}
	return &engine.Kind{Name: "swing.breakout", Title: "Swing: пробой уровня или закол (SwingBot flow)", Version: Version,
		Help: "Уровни из 4h-пивотов, решение на закрытии каждого 1h-бара. Пробой — после накопления под уровнем, на " +
			"активной ленте и с ликвидностью за уровнем; закол — тень сквозь уровень после резкого подхода на слабой " +
			"ленте, вход против. Тейк rr × риск, выход по времени через max_hold_bars часов. По умолчанию — как " +
			"торговал Python-бот (только breakout, vol_k 2, rr 2, pivot_k 3).",
		Params: append(defs, riskDefs(lf.MaxHoldBars, "выход по времени через столько 1h-баров (168 = 7 дней)")...),
		Modes:  []engine.Mode{engine.Paper}, Start: start(flavorFlow)}
}

func bounceParams(v engine.Values) swing.BounceParams {
	return swing.BounceParams{Mode: v.Str("setup"), TrendBars: v.Int("trend_bars"), PivotK: v.Int("pivot_k"),
		StopATR: v.Float("stop_atr"), RRMin: v.Float("rr_min"), ZoneATR: v.Float("zone_atr"), TestATR: v.Float("test_atr"),
		MinTouches: v.Int("min_touches"), MaxHoldBars: v.Int("max_hold_bars"), LookbackBars: v.Int("lookback_bars"),
		ATRLen: v.Int("atr_len")}
}

func flowParams(v engine.Values) swing.FlowParams {
	return swing.FlowParams{Setups: v.Str("setups"), PivotK: v.Int("pivot_k"), ZoneATR: v.Float("zone_atr"),
		MinTouches: v.Int("min_touches"), LookbackBars: v.Int("lookback_bars"), ATRLen: v.Int("atr_len"),
		BreakATR: v.Float("break_atr"), AccBars: v.Int("acc_bars"), AccATR: v.Float("acc_atr"), AccTests: v.Int("acc_tests"),
		VolK: v.Float("vol_k"), DeltaMin: v.Float("delta_min"), LiqTouches: v.Int("liq_touches"), ExpandK: v.Float("expand_k"),
		StopATR: v.Float("stop_atr"), PokeATR: v.Float("poke_atr"), ApproachBars: v.Int("approach_bars"),
		ApproachATR: v.Float("approach_atr"), WeakK: v.Float("weak_k"), WeakDelta: v.Float("weak_delta"),
		FakeStopATR: v.Float("fake_stop_atr"), RR: v.Float("rr"), MaxHoldBars: v.Int("max_hold_bars"),
		VolWindow: v.Int("vol_window")}
}
