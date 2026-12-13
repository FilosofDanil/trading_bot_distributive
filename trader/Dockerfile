# trader — control + every trading bot in one process. Build context: the repository root (Railway service settings:
# Root Directory "/", Dockerfile path trader/Dockerfile), because the module uses ../control, ../funding_carry,
# ../density_bounce and ../engine.
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY control/go.mod control/go.sum control/
COPY funding_carry/go.mod funding_carry/
COPY density_bounce/go.mod density_bounce/go.sum density_bounce/
COPY engine/go.mod engine/go.sum engine/
COPY trader/go.mod trader/go.sum trader/
RUN cd trader && go mod download
COPY control/ control/
COPY funding_carry/ funding_carry/
COPY density_bounce/ density_bounce/
COPY engine/ engine/
COPY trader/ trader/
# every module's own tests, then the wiring tests; a red test stops the deploy
RUN export CGO_ENABLED=0 && \
    (cd control && go test ./...) && \
    (cd funding_carry && go test ./...) && \
    (cd density_bounce && go test ./...) && \
    (cd engine && go test ./...) && \
    cd trader && go test ./... && \
    go build -trimpath -ldflags="-s -w" -o /out/trader .

# distroless/static ships CA certificates (Telegram, Binance REST and websockets are TLS); zones via time/tzdata.
# Runs as root so it can write to the Railway volume mounted at /data. The engine's density/carry bots run as child
# processes of this same binary (`/trader child density|carry`).
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/trader /trader
ENV STATE_FILE=/data/state.json \
    CARRY_STATE_FILE=/data/carry_state.json CARRY_LIVE_STATE_FILE=/data/carry_live_state.json CARRY_MODE=paper \
    BOUNCE_STATE_FILE=/data/bounce_state.json BOUNCE_LIVE_STATE_FILE=/data/bounce_live_state.json BOUNCE_MODE=paper \
    BOTS=funding,bounce GOMEMLIMIT=128MiB
ENTRYPOINT ["/trader"]
