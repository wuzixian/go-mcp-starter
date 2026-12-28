BINARY_NAME := go-mcp-starter
BIN_DIR     := bin
VERSION     ?= 0.1.0
IMAGE_NAME  ?= go-mcp-starter
IMAGE_TAG   ?= latest

.DEFAULT_GOAL := help

.PHONY: help build run-stdio run-http test vet clean docker-build up down logs

help: ## Show available make targets
	@grep -E '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

build: ## Build the server binary into bin/go-mcp-starter
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/$(BINARY_NAME) ./cmd/server

run-stdio: ## Run the MCP server locally in stdio mode
	go run ./cmd/server --transport stdio

run-http: ## Run the MCP server locally in Streamable HTTP mode
	go run ./cmd/server --transport http --addr 127.0.0.1:8080

test: ## Run all tests with race detector enabled
	go test -v -race ./...

vet: ## Run go vet static analysis across all packages
	go vet ./...

clean: ## Remove build artifacts
	rm -rf $(BIN_DIR)

docker-build: ## Build the production multi-stage Docker image
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE_NAME):$(IMAGE_TAG) .

up: ## Start the demo PostgreSQL + HTTP MCP server stack with Docker Compose
	docker compose up -d --build

down: ## Stop and remove the Docker Compose demo stack
	docker compose down

logs: ## Follow logs from the Docker Compose stack
	docker compose logs -f mcp-server
