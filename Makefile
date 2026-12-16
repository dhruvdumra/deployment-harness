VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build install test test-race test-kind vet fmt fmt-check lint check lab-up lab-down clean

all: lint test build

build: ## Build bin/devops-mcp and bin/devops-approve
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/devops-mcp ./cmd/devops-mcp
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/devops-approve ./cmd/devops-approve

install: ## Install devops-mcp and devops-approve into $(go env GOBIN) or ~/go/bin
	go install -trimpath -ldflags "$(LDFLAGS)" ./cmd/devops-mcp ./cmd/devops-approve

test: ## Unit tests (no cluster needed)
	go test ./...

test-race:
	go test -race ./...

test-kind: ## Integration tests against the kind lab (run `make lab-up` first)
	go test -tags kind -count=1 -v ./internal/tools/k8s/ ./internal/server/

vet:
	go vet ./...
	go vet -tags kind ./...

fmt:
	gofmt -w .

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

lint: fmt-check vet

check: build ## Validate config and kubectl contexts, and report the agent's guardrails
	./bin/devops-mcp check

lab-up: ## Create kind clusters (dev, prod) with broken demo workloads and a bad rollout in prod
	./scripts/lab-up.sh

lab-down:
	./scripts/lab-down.sh

clean:
	rm -rf bin dist coverage.out
