# WorkBuddy2API-Hub (Pure Go Standalone Gateway + Sub2API-style WB Vue SPA)
FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/wb-gateway ./cmd/wb-gateway

FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata libarchive-tools imagemagick imagemagick-heic imagemagick-svg imagemagick-jpeg imagemagick-tiff imagemagick-webp && \
    cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime && \
    echo "Asia/Shanghai" > /etc/timezone

ENV HOST=0.0.0.0 \
    PORT=7863 \
    TZ=Asia/Shanghai \
    WB_ACCOUNTS_DIR=/app/accounts \
    WB_USAGE_DIR=/app/usage \
    WB_WEB_DIST=/app/web/dist \
    WB_DASHBOARD_HTML=/app/dashboard.html \
    WB_PROXY_DEFAULT_REALM=cn \
    WB_MAX_CONCURRENT_CHAT=1000

WORKDIR /app
RUN mkdir -p /app/accounts /app/usage /app/web/dist
COPY --from=builder /out/wb-gateway /usr/local/bin/wb-gateway
COPY web/dist /app/web/dist
COPY dashboard.html /app/dashboard.html

VOLUME ["/app/accounts", "/app/usage"]
EXPOSE 7863

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -qO- "http://127.0.0.1:${PORT}/health" >/dev/null 2>&1 || exit 1

ENTRYPOINT ["/usr/local/bin/wb-gateway"]
