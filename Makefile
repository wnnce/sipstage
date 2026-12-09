# sipstage build entry points. Run `make help` for the list.

BIN_DIR     := bin
PKG         := github.com/wnnce/sipstage
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse HEAD 2>/dev/null)
BUILD_TIME  ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS     := -s -w \
	-X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(COMMIT) \
	-X $(PKG)/internal/version.BuildTime=$(BUILD_TIME)
IMAGE       ?= sipstage/sipd
GO          ?= go

.PHONY: help build test cover fuzz lint fmt vet tidy check run image clean

help: ## Show targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*## "}{printf "  %-8s %s\n",$$1,$$2}'

build: ## Build static binaries into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/ ./cmd/...

test: ## Run unit tests with the race detector
	$(GO) test -race -count=1 ./...

cover: ## Run tests with coverage report
	$(GO) test -race -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -1

fuzz: ## Fuzz the wire protocol decoder for 30s
	$(GO) test -run='^$$' -fuzz=FuzzDecode -fuzztime=30s ./pkg/protocol/

lint: ## Run golangci-lint
	golangci-lint run ./...

fmt: ## Format code
	gofmt -w .

vet: ## Run go vet
	$(GO) vet ./...

tidy: ## Tidy go.mod/go.sum
	$(GO) mod tidy

check: vet lint test ## Everything CI runs

run: build ## Run sipd locally with the example config
	REGION=local PUBLIC_IP=127.0.0.1 SIPSTAGE_TOKEN=local-sipstage-token-0123456789 \
		$(BIN_DIR)/sipd -config configs/sipd.example.yaml

image: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMAGE):$(VERSION) -f deploy/Dockerfile .

clean: ## Remove build outputs
	rm -rf $(BIN_DIR) coverage.out
