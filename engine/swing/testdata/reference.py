"""Reference signals of the Python SwingBot (Engine/Trading_Bot/swingbot) for the Go parity tests.

Run from Engine/Trading_Bot:  python <this file> <out dir>
Writes <SYM>_4h.csv, <SYM>_1h.csv (the bars used) and reference.json (signals bar by bar). The frames are cut the
way the live runner cuts them: 4h = the last lookback_bars + 50 closed bars, 1h = the last vol_window + 2 * acc_bars
+ 50 closed bars, 4h for the flow = closed 4h bars up to the 1h close.
"""
import json
import sys
from pathlib import Path

import pandas as pd

sys.path.insert(0, ".")
from swingbot.config import FlowParams, Params  # noqa: E402
from swingbot.flow import flow_signal, prepare_flow  # noqa: E402
from swingbot.strategy import prepare, signal_at  # noqa: E402

OUT = Path(sys.argv[1])
SYMBOLS = ["ETHUSDT", "SOLUSDT", "DOGEUSDT"]
N4, N1 = 400, 3000  # decisions evaluated per symbol
COLS = ["open_time", "open", "high", "low", "close", "volume", "close_time", "taker_buy"]

LIVE = dict(mode="bounce", trend_bars=300, pivot_k=3, stop_atr=0.75, rr_min=1.5, zone_atr=0.5, test_atr=0.25,
            min_touches=2, max_hold_bars=42, lookback_bars=540, atr_len=14)
BOUNCE = {"bounce_live": Params(**LIVE), "breakout_4h": Params(**{**LIVE, "mode": "breakout"}),
          "bounce_default": Params()}
FLOW = {"flow_live": FlowParams(setups="breakout", vol_k=2.0, rr=2.0, pivot_k=3), "flow_both": FlowParams(),
        "flow_loose": FlowParams(vol_k=1.2, acc_tests=1, liq_touches=2, approach_atr=1.0, weak_k=1.3, weak_delta=0.2)}


def sig_json(s, close_time):
    if s is None:
        return None
    return {"close_time": int(close_time), "side": s.side, "entry": s.entry, "stop": s.stop, "target": s.target,
            "level": s.level, "touches": s.touches, "rr": s.rr, "atr": s.atr, "kind": s.kind}


cases = []
for sym in SYMBOLS:
    h4 = pd.read_csv(f"data/klines/{sym}_4h.csv")
    h1 = pd.read_csv(f"data/klines/{sym}_1h.csv")
    w4 = 1400  # covers the bounce window and the 4h levels of every evaluated 1h bar
    h4 = h4.iloc[-w4:].reset_index(drop=True)
    w1 = 168 + 24 + 50 + N1
    h1 = h1.iloc[-w1:].reset_index(drop=True)
    h4[[c for c in COLS if c in h4]].to_csv(OUT / f"{sym}_4h.csv", index=False)
    h1[[c for c in COLS if c in h1]].to_csv(OUT / f"{sym}_1h.csv", index=False)

    for name, p in BOUNCE.items():
        win = p.lookback_bars + 50
        sigs, n = [], 0
        for t in range(len(h4) - N4, len(h4)):
            df = h4.iloc[max(0, t - win + 1):t + 1].reset_index(drop=True)
            s = signal_at(prepare(df, p), len(df) - 1, p)
            n += 1
            if s is not None:
                sigs.append(sig_json(s, h4["close_time"].iloc[t]))
        cases.append({"name": name, "kind": "bounce", "symbol": sym, "params": p.model_dump(), "evaluated": n,
                      "signals": sigs})

    for name, p in FLOW.items():
        win1 = p.vol_window + 2 * p.acc_bars + 50
        win4 = p.lookback_bars + 50
        sigs, n = [], 0
        for j in range(len(h1) - N1, len(h1)):
            f1 = h1.iloc[j - win1 + 1:j + 1].reset_index(drop=True)
            ct = int(f1["close_time"].iloc[-1])
            f4 = h4[h4["close_time"] <= ct].iloc[-win4:].reset_index(drop=True)
            s = flow_signal(prepare_flow(f1, p, f4), len(f1) - 1, p)
            n += 1
            if s is not None:
                sigs.append(sig_json(s, ct))
        cases.append({"name": name, "kind": "flow", "symbol": sym, "params": p.model_dump(), "evaluated": n,
                      "signals": sigs})
    print(sym, [(c["name"], len(c["signals"])) for c in cases if c["symbol"] == sym], flush=True)

(OUT / "reference.json").write_text(json.dumps({"cases": cases}, indent=1), encoding="utf-8")
