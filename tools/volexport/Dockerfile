FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/volexport .

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/volexport /volexport
ENV GOMEMLIMIT=16MiB
ENTRYPOINT ["/volexport"]
