FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go test ./... && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/watchdog .

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/watchdog /watchdog
ENV GOMEMLIMIT=16MiB
ENTRYPOINT ["/watchdog"]
