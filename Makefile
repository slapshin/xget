VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
.PHONY: build docker test lint lint-version go-tidy go-update

LDFLAGS = -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

# The golangci-lint version CI uses; `make lint` refuses to run any other.
GOLANGCI_LINT_VERSION := $(patsubst v%,%,$(shell cat .golangci-lint-version))

build:
	go build -ldflags "$(LDFLAGS)" -o bin/xget xget/src

docker:
	docker build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg DATE=$(DATE) \
		-t xget .

test:
	go test -race -coverprofile=coverage.out ./...

lint: lint-version
	golangci-lint --timeout=5m run

lint-version:
	@have="$$(golangci-lint version --short 2>/dev/null)"; \
	if [ "$${have#v}" != "$(GOLANGCI_LINT_VERSION)" ]; then \
		echo "golangci-lint v$(GOLANGCI_LINT_VERSION) is required (pinned in .golangci-lint-version, used by CI); found: $${have:-none}" >&2; \
		echo "Install it: curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b \"\$$(go env GOPATH)/bin\" v$(GOLANGCI_LINT_VERSION)" >&2; \
		exit 1; \
	fi

go-tidy:
	go mod tidy -v

go-update:
	go get -u ./...
