APP_NAME := mcp-omni-gateway
BIN_DIR := bin

.PHONY: run build test vet tidy docker-build demo

run:
	go run ./cmd/server

build:
	mkdir -p $(BIN_DIR)
	go build -trimpath -o $(BIN_DIR)/$(APP_NAME) ./cmd/server

test:
	go test -v -race ./...

vet:
	go vet ./...

tidy:
	go mod tidy

docker-build:
	docker build -t $(APP_NAME):latest .

demo:
	docker compose --profile demo up -d --build
