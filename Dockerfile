# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder

WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/mcp-omni-gateway ./cmd/server

FROM alpine:3.21

WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata wget && \
    adduser -D -u 10001 appuser

COPY --from=builder /out/mcp-omni-gateway /app/mcp-omni-gateway
COPY --from=builder /app/config /app/config
USER appuser

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1

ENTRYPOINT ["/app/mcp-omni-gateway"]
