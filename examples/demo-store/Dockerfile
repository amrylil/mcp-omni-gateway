FROM golang:1.24-alpine AS builder
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/demo-store main.go

FROM alpine:3.21
RUN adduser -D -u 10001 demo
USER demo
COPY --from=builder /out/demo-store /demo-store
EXPOSE 8090
ENTRYPOINT ["/demo-store"]
