PREFIX ?= $(HOME)/.local
INSTALL_DIR ?= $(PREFIX)/bin
COVERAGE_PROFILE ?= coverage.out

GO_DIRS := client cmd core e2e examples extensions modkit mods sdk server

.DEFAULT_GOAL := build
.PHONY: build standalone lint install run test race e2e e2e-native test-modkit validate coverage fmt tidy clean

standalone:
	cd core && go build -o ../bin/standalone/ ./cmd/...

build:
	cd core && go build -o ../bin/context-drop-relay ./cmd/context-drop-relay
	go build $(CDROP_BUILD_FLAGS) -o bin/ ./cmd/...

install:
	mkdir -p $(INSTALL_DIR)
	go build -o $(INSTALL_DIR)/cdrop ./cmd/cdrop

run:
	go run ./cmd/cdrop

test:
	cd core && go test ./...
	go test ./...

race:
	cd core && go test -race ./...
	go test -race ./...

e2e e2e-native:
	go test -count=1 -v ./e2e/...

test-modkit:
	go test -race -count=1 ./modkit/... ./mods/...

lint:
	@files=$$(gofmt -s -l $(GO_DIRS)) && { test -z "$$files" || { echo "Run make fmt: $$files"; exit 1; }; }
	cd core && go vet ./...
	go vet ./...

validate: lint test race

coverage:
	cd core && go test -race -cover ./...
	go test ./... -covermode=atomic -coverprofile=$(COVERAGE_PROFILE)
	go tool cover -func=$(COVERAGE_PROFILE) | tail -1

fmt:
	gofmt -s -w $(GO_DIRS)

tidy:
	cd core && go mod tidy
	go mod tidy

clean:
	rm -rf bin coverage.out

.PHONY: package-native
package-native: VERSION ?= $(shell git rev-parse --short HEAD 2>/dev/null)
package-native: CDROP_BUILD_FLAGS = -ldflags='contextdrop.dev/context-drop/cmd/cdrop=-X main.version=$(VERSION)'
package-native: build
	mkdir -p dist
	tar -czf dist/cdrop-native-$$(go env GOOS)-$$(go env GOARCH).tar.gz bin/cdrop mods/agents/ASK.md bin/cdrop-server bin/cdrop-dispatch examples/dispatch/OPERATIONS.md bin/cdrop-hire-worker cmd/cdrop-hire-worker/WORKSPACE.md cmd/cdrop-hire-worker/SANDBOX.md bin/cdrop-hire-supervisor cmd/cdrop-hire-supervisor/README.md mods/hires/README.md mods/hires/gateway/*.mjs mods/hires/gateway/package*.json mods/hires/gateway/README.md mods/harnesses/README.md bin/cdrop-migrate bin/context-drop-relay README.md LICENSE server/README.md client/README.md extensions/README.md cmd/cdrop-migrate/README.md cmd/cdrop-migrate/export.sql cmd/cdrop-migrate/inventory.sql cmd/cdrop-migrate/inventory-all.sql cmd/cdrop-migrate/inventory-all.md cmd/cdrop-migrate/inventory-all-check.sh cmd/cdrop-migrate/rehearse.sh cmd/cdrop-migrate/drain.sql cmd/cdrop-migrate/drain.md cmd/cdrop-migrate/measure.py cmd/cdrop-migrate/history.py cmd/cdrop-migrate/history-read.py cmd/cdrop-migrate/review-memory.py cmd/cdrop-migrate/scope-inventory.sql deploy/native/*.md deploy/native/*.py deploy/native/dynamic/*.py deploy/native/dynamic/*.md deploy/native/dynamic/*.socket deploy/native/dynamic/*.service deploy/native/dynamic/*.conf
