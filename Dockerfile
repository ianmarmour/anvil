# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

ENV GOTOOLCHAIN=auto
ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/anvil-server ./cmd/anvil-server
COPY internal/metrics ./internal/metrics
COPY internal/scaleapi ./internal/scaleapi
COPY internal/store ./internal/store
COPY internal/tz ./internal/tz
COPY internal/web ./internal/web

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/anvil-server ./cmd/anvil-server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata wget \
    && adduser -D -u 10001 anvil \
    && mkdir -p /data \
    && chown -R anvil:anvil /data

COPY --from=builder /out/anvil-server /usr/local/bin/anvil-server

USER anvil
VOLUME ["/data"]
EXPOSE 8080

ENV ANVIL_LISTEN=":8080" \
    ANVIL_DB="/data/anvil.db"

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/health || exit 1

ENTRYPOINT ["/usr/local/bin/anvil-server"]
