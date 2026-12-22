VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build install test test-race test-kind test-obs test-tf test-gh vet fmt fmt-check lint check lab-up lab-down obs-up obs-down clean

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

test-obs: ## Integration tests against Prometheus and Loki (run `make obs-up` first)
	PROM_URL=$${PROM_URL:-http://localhost:9090} LOKI_URL=$${LOKI_URL:-http://localhost:3100} \
		go test -tags observability -count=1 -v ./internal/tools/obs/

test-tf: ## Integration tests against a real terraform (TF_BINARY=tofu for OpenTofu)
	go test -tags terraform -count=1 -v ./internal/tools/terraform/

test-gh: ## Integration tests against GitHub (GH_REPO=owner/name GH_TOKEN_FILE=path)
	go test -tags github -count=1 -v ./internal/tools/github/

vet:
	go vet ./...
	go vet -tags kind ./...
	go vet -tags observability ./...
	go vet -tags terraform ./...
	go vet -tags github ./...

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

obs-up: ## Start Prometheus and Loki in Docker (localhost:9090, localhost:3100)
	./scripts/obs-up.sh

obs-down:
	./scripts/obs-down.sh

clean:
	rm -rf bin dist coverage.out
