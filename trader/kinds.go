package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"engine"

	bounceapp "densitybounce/app"
	carryapp "fundingcarry/app"
)

// The kinds whose code keeps its settings in package globals run as child processes (`trader child density|carry`).
// Their defaults are the settings of the live bots (BOUNCE_PARAMS, BOUNCE_<risk>, CARRY_*), so a new bot starts as a
// paper copy of the live one and differs only in what the owner sets.

var densityHelp = map[string]string{
	"min_age":      "сек, сколько плотность должна прожить до входа",
	"hold_min":     "критерий реальности: плотность ≥ стольким секундам агрессивного потока к ней (0 — выкл)",
	"approach_min": "резкий подход: цена прошла ≥ этой доли к плотности за approach_secs",
	"move_min":     "предыдущее движение ≥ этой доли (от экстремума за move_secs)",
	"take_frac":    "тейк на этой доле движения от плотности",
	"stop_buf":     "стоп минимум на эту долю за плотностью",
	"stop_atr":     "… и минимум на столько ATR(1m)",
	"min_rr":       "минимум прибыль/риск на входе",
	"confirm_secs": "вход через столько секунд после касания уровня входа",
	"mkt_max":      "фильтр рынка: медиана остальных монет к плотности ≥ этого — не входить (0 — выкл)",
	"max_hold":     "сек, закрыть по рынку через столько",
	"tp1_r":        "первый частичный тейк на +R (0 — выкл)",
	"tp1_part":     "доля позиции в первом тейке",
	"run_frac":     "остаток бежит к этой доле движения (0 — без бегуна)",
	"place_dist":   "цена ближе этой доли к плотности",
	"move_secs":    "окно поиска начала движения, сек",
}

var riskHelp = map[string]string{
	"notional":          "USDT на сделку, максимум",
	"risk_usd":          "USDT потери на стопе (0 — 0.2 % номинала)",
	"max_open":          "позиций и рабочих входов одновременно",
	"day_loss":          "после такого убытка за UTC-день — без новых входов, USDT",
	"day_loss_r":        "… или после стольких R (0 — выкл)",
	"total_loss":        "остановка навсегда после такого убытка с начала, USDT",
	"max_consec_losses": "столько убытков подряд — без входов до следующего дня",
	"max_trades_day":    "сделок в день, максимум",
	"leverage":          "плечо",
	"fee_rebate":        "доля комиссии, которую возвращает биржа (0.4 = 40 %)",
}

func densityKind() (*engine.Kind, error) {
	params, risk, err := bounceapp.Defaults(os.Getenv("BOUNCE_PARAMS"), bounceEnv)
	if err != nil {
		return nil, fmt.Errorf("density.bounce defaults: %w", err)
	}
	var defs []engine.ParamDef
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		d := engine.ParamDef{Key: k, Default: params[k], Help: densityHelp[k]}
		if d.Help == "" {
			d.Help = "параметр setup.P (density_bounce/README.md)"
		}
		switch params[k].(type) {
		case int:
			d.Type = engine.Int
		case bool:
			d.Type = engine.Bool
		default:
			d.Type = engine.Float
		}
		defs = append(defs, d)
	}
	rk := make([]string, 0, len(risk))
	for k := range risk {
		rk = append(rk, k)
	}
	sort.Strings(rk)
	for _, k := range rk {
		key := strings.ToLower(k)
		d := engine.ParamDef{Key: key, Type: engine.Float, Default: risk[k], Help: riskHelp[key], Group: "risk"}
		switch k {
		case "MAX_OPEN", "MAX_CONSEC_LOSSES", "MAX_TRADES_DAY", "LEVERAGE":
			d.Type, d.Default = engine.Int, int(risk[k])
		}
		defs = append(defs, d)
	}
	defs = append(defs,
		engine.ParamDef{Key: "watch", Type: engine.Int, Default: 16, Min: 4, Max: 40, Group: "risk",
			Help: "сколько самых активных монет смотреть (стаканы и лента)"},
		engine.ParamDef{Key: "sim_lag", Type: engine.Float, Default: 0.3, Min: 0, Max: 5, Group: "costs",
			Help: "задержка исполнения в paper-симуляторе стакана, сек"})
	return &engine.Kind{Name: "density.bounce", Title: "Отскок от плотности в стакане (density_bounce)",
		Version: "0.5.0", Max: 3,
		Help: "Код живого бота bounce.density (стаканы и лента 16 монет, симулятор исполнения по стакану). Каждый " +
			"бот — отдельный процесс со своими WS-подписками (≈30–60 MB). По умолчанию — настройки живого бота.",
		Params: defs, Modes: []engine.Mode{engine.Paper},
		Start: engine.StartChild(engine.Child{Arg: "density", InnerID: "bounce.density", Env: densityEnv})}, nil
}

func densityEnv(s engine.Spec, dir string) ([]string, error) {
	params := map[string]any{}
	env := []string{"MODE=paper", "CAPITAL=" + num(s.Capital), "NOTIFY_TRADES=" + s.Notify,
		"STATE_FILE=" + filepath.Join(dir, "state.json"), "GOMEMLIMIT=96MiB"}
	for k, v := range s.Params {
		switch k {
		case "watch":
			env = append(env, "WATCH="+engine.Format(v))
		case "sim_lag":
			env = append(env, "SIM_LAG="+engine.Format(v))
		case "notional", "risk_usd", "max_open", "day_loss", "day_loss_r", "total_loss", "max_consec_losses",
			"max_trades_day", "leverage", "fee_rebate":
			env = append(env, strings.ToUpper(k)+"="+engine.Format(v))
		default:
			params[k] = v
		}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return append(env, "PARAMS="+string(raw)), nil
}

func carryKind() *engine.Kind {
	pd := carryapp.ParamDefaults()
	help := map[string]string{"k": "пар одновременно, максимум", "kmin": "минимум пар, чтобы открывать",
		"min_f8": "минимальный funding за 8 ч (доля) для входа", "exit_f8": "выход, когда funding ниже (доля за 8 ч)",
		"lookback": "дней усреднения funding", "buffer": "запас funding против издержек, раз",
		"calm": "фильтр спокойствия рынка", "band": "полоса ребалансировки", "margin": "доля маржи",
		"delist_days": "не брать монеты, которые делистят в ближайшие N дней", "pair_stop": "стоп пары по базису (доля)"}
	var defs []engine.ParamDef
	keys := make([]string, 0, len(pd))
	for k := range pd {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		d := engine.ParamDef{Key: k, Type: engine.Float, Default: pd[k], Help: help[k]}
		switch k {
		case "k", "kmin", "lookback", "delist_days":
			d.Type, d.Default = engine.Int, int(pd[k])
		}
		defs = append(defs, d)
	}
	defs = append(defs, engine.ParamDef{Key: "run_after_min", Type: engine.Int, Default: 5, Min: 0, Max: 600,
		Help: "минут после 00:00 UTC до дневного цикла"})
	return &engine.Kind{Name: "funding.carry", Title: "Funding carry: спот-лонг + перп-шорт (funding_carry)",
		Version: "0.2.0", Max: 3,
		Help: "Код живого бота funding.carry: раз в день выбирает монеты с высоким funding и держит хедж-пару. " +
			"Каждый бот — отдельный процесс. notify у этого вида не настраивается: сделки сообщаются всегда.",
		Params: defs, Modes: []engine.Mode{engine.Paper},
		Start: engine.StartChild(engine.Child{Arg: "carry", InnerID: "funding.carry", Env: carryEnv2})}
}

func carryEnv2(s engine.Spec, dir string) ([]string, error) {
	params := map[string]float64{}
	env := []string{"MODE=paper", "CARRY_CAPITAL=" + num(s.Capital), "STATE_FILE=" + filepath.Join(dir, "state.json"),
		"GOMEMLIMIT=64MiB"}
	for k, v := range s.Params {
		if k == "run_after_min" {
			env = append(env, "RUN_AFTER_MIN="+engine.Format(v))
			continue
		}
		params[k] = s.Params.Float(k)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return append(env, "PARAMS="+string(raw)), nil
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// runChild is `trader child density|carry`: one bot of a child kind, its API on a loopback port.
func runChild(ctx context.Context, which string) error {
	var svc service
	var h http.Handler
	switch which {
	case "density":
		s, err := bounceapp.New(bounceapp.OSEnv)
		if err != nil {
			return err
		}
		svc, h = s, s.Handler
	case "carry":
		s, err := carryapp.New(carryapp.OSEnv)
		if err != nil {
			return err
		}
		svc, h = s, s.Handler
	default:
		return fmt.Errorf("unknown child %q", which)
	}
	return engine.ServeChild(ctx, h, svc.Run)
}
