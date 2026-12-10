CLI_BINARY := cdrop
SERVER_BINARY := context-drop-server
MODS_BINARY := context-drop-mods
LINEAR_BINARY := context-drop-linear
SLACK_BINARY := context-drop-slack
CLI_CMD := ./cmd/cdrop
SERVER_CMD := ./cmd/context-drop-server
MODS_CMD := ./cmd/context-drop-mods
LINEAR_CMD := ./cmd/context-drop-linear
SLACK_CMD := ./cmd/context-drop-slack
PREFIX ?= $(HOME)/.local
INSTALL_DIR ?= $(PREFIX)/bin
COVERAGE_PROFILE ?= coverage.out

.PHONY: build build-cli build-server build-mods build-linear build-slack install run run-server run-mods test e2e e2e-stack race validate coverage fmt tidy clean

build: build-cli build-server build-mods build-linear build-slack

build-cli:
	go build -o bin/$(CLI_BINARY) $(CLI_CMD)

build-server:
	go build -o bin/$(SERVER_BINARY) $(SERVER_CMD)

build-mods:
	go build -o bin/$(MODS_BINARY) $(MODS_CMD)

build-linear:
	go build -o bin/$(LINEAR_BINARY) $(LINEAR_CMD)

build-slack:
	go build -o bin/$(SLACK_BINARY) $(SLACK_CMD)

install: build-cli
	mkdir -p $(INSTALL_DIR)
	install -m 0755 bin/$(CLI_BINARY) $(INSTALL_DIR)/$(CLI_BINARY)

run:
	go run $(CLI_CMD)

run-server:
	go run $(SERVER_CMD)

run-mods:
	go run $(MODS_CMD)

test:
	go test ./...

# Drives the real tmux, herdr, and rex, each on a server of its own that the test starts and kills; a
# multiplexer that is not installed is skipped.
e2e:
	CONTEXT_DROP_E2E=1 go test ./internal/agents -run EndToEnd -count=1 -v

# Runs the full multi-binary stack end-to-end (context-drop-server + mods + linear + slack + cdrop + Deno)
# on loopback ports with temp SQLite DBs; skipped when deno is not installed.
e2e-stack:
	go test -count=1 -v ./internal/e2e

race:
	go test -race ./...

validate: fmt test race

coverage:
	go test ./... -covermode=atomic -coverprofile=$(COVERAGE_PROFILE)
	go tool cover -func=$(COVERAGE_PROFILE) | tail -1

fmt:
	gofmt -s -w cmd internal

tidy:
	go mod tidy

clean:
	rm -rf bin coverage.out
