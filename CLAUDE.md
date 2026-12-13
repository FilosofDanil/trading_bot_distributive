# trading_bot_distributive: rules for Claude

## Tech stack: Go (standard for this repo, owner's decision 2026-11-14)

- Every service in this repo is written in **Go**: `control`, `funding_carry`, `density_bounce` and any new one.
  Go 1.24, stdlib first. A third-party module only when the stdlib has no equivalent
  (`gorilla/websocket` for Binance streams, the Telegram bot API).
- **Python (or any other runtime) only when Go is physically impossible**: no Go library or protocol
  implementation exists for something the service must do, and writing one is not feasible. Write the reason
  into this file before adding such a service.
- Why: Railway bills resident RAM by the GB-hour. In `../PRICING.md` (2026-11-14), 74 % of the bill for the two
  Python runners was RAM: 431 MB and 271 MB. A Go service in this account uses about 20 MB (`control`).

## Memory rules

RAM costs about $10 per GB a month on Railway. A volume costs $0.15 per GB a month, about 67 times less.
100 MB of RAM costs as much as 0.05 vCPU of constant load.

- Keep only what a decision reads. Rolling windows are fixed buckets or ring buffers, not raw event tapes.
  No unbounded maps keyed by price or time. Prune on a timer.
- Compact types for bulk data: int32 price ticks, and float32 quantities or prices where 7 significant digits
  are enough (a test proves the decision is unchanged). Timestamps are int64 ms or uint32 s. Money in the state and
  in order maths stays float64.
- Cold data (journals, history) goes to the `/data` volume (JSON / JSONL), not into memory.
- Build each Dockerfile in two stages: `golang` then `distroless/static`. Set `GOMEMLIMIT` for every service.

## Conventions

- One trading service (owner's decision 2026-12-13): `trader/` runs control and every bot in ONE process. The
  modules keep their folders (`control/`, `funding_carry/`, `density_bounce/`), each exposes package `app`, and
  `trader/go.mod` pulls them in with `replace ../<dir>`; trader's build context is the repo root. A new bot = a new
  module with an `app` package + a case in `trader/main.go` + its settings under its own env prefix
  (`CARRY_*`, `BOUNCE_*`, ...). Do not add a separate Railway service for a bot.
- A new strategy is preferably a **kind** in `engine/` (docs/engine.md): a `engine.Kind` with a ParamDef table and
  a `Start` func, registered in `trader/main.go`. Instances are created at runtime (`/newbot`), never by env.
  Specs are immutable: changing a parameter = a new revision; a kind change that alters decisions bumps its
  `Version`. Paper fills go through `engine/paper` only. In-process kinds share `engine/market` (one WS); a kind
  whose code uses package globals runs as a child process (`trader child <name>`, see trader/kinds.go).
- Binance USD-M kline streams come from `wss://fstream.binance.com/market/stream`; the legacy `/stream` accepted the
  subscription but sent no klines (2026-12-13).
- `watchdog/` is the only other long-running service: trader pings it every minute; it alerts through the same
  Telegram bot (sendMessage only, never getUpdates). `tools/volexport` exists only for the one-time volume copy.
- Railway service settings (root directory, Dockerfile path, watch paths) live in the services, not in
  railway.json (config-as-code is deprecated there).
- Backups: one snapshot only (control/internal/backup): a streamed tar.gz of /data sent to the owner's chat, the
  previous message deleted. Never keep older snapshots, never build the archive in memory.
- `gofmt`, `go vet` and `go test ./...` must pass. CI and the Docker build both run the tests.
- The runner HTTP contract is in `docs/runner_api.md`. State files on `/data` stay backward compatible: a new
  version must read the file the previous one wrote. A live runner may hold real positions.
- Commit, push and deploy only when the owner says so. A push to `main` deploys to Railway.
