# watchdog

Tiny always-on service. The `trader` service POSTs a ping every 60 s over the private network; if pings stop,
watchdog alerts the owner through the same Telegram bot. It only calls `sendMessage` and never `getUpdates`
(that would fight the trader's long polling).

## Environment

| Variable | Default | Meaning |
|---|---|---|
| TELEGRAM_BOT_TOKEN | required | bot token (never logged) |
| ALERT_CHAT_IDS | fallback ALLOWED_USER_IDS | comma-separated int64 chat ids, at least one |
| PING_TOKEN | required | must equal the `X-Ping-Token` header of pings |
| PORT | 8080 | listen on `:PORT` |
| SILENCE_AFTER | 3m | silence before the red alert |
| REPEAT_EVERY | 15m | repeat interval of ongoing alerts |
| GRACE_AFTER_START | 3m | wait for the first ping after watchdog start |
| BYE_GRACE | 5m | allowed downtime after a graceful `bye` |
| GUARD_STALE | 5m | risk guard last_ok age that triggers the alert |
| DUP_WINDOW | 2m | window to detect two live trader copies |
| TELEGRAM_API_URL | https://api.telegram.org | override for tests |

## Rules

1. Startup message on launch.
2. Silence alert (repeats), special text after a graceful stop that did not come back, and when no ping ever arrived.
3. Recovery message after a silence alert.
4. Restart notice (graceful or not) when the boot id changes without a silence alert.
5. Risk guard blind alert (repeats) and recovery.
6. Duplicate trader copies (two live boots without bye within DUP_WINDOW).

## Endpoints

- `GET /healthz` -> 200 `ok`
- `POST /ping` with `X-Ping-Token`, JSON body (max 64 KB, `boot` required) ->
  200 `{"ack":true,"server_time":"RFC3339"}`, 400 bad JSON, 401 bad token.
