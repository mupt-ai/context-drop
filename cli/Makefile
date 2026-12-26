CLI_BINARY := cdrop
SERVER_BINARY := context-drop-server
MANAGED_BINARY := context-drop-managed
MODS_BINARY := context-drop-mods
CLI_CMD := ./cmd/cdrop
SERVER_CMD := ../api/cmd/context-drop-server
MANAGED_CMD := ../api/cmd/context-drop-managed
MODS_CMD := ../api/cmd/context-drop-mods
PREFIX ?= $(HOME)/.local
INSTALL_DIR ?= $(PREFIX)/bin
COVERAGE_PROFILE ?= coverage.out

.PHONY: build build-cli build-server build-managed build-mods install run run-server run-managed run-mods test e2e e2e-stack race validate coverage fmt tidy clean

build: build-cli build-server build-managed build-mods

build-cli:
	go build -o bin/$(CLI_BINARY) $(CLI_CMD)

build-server:
	go build -o bin/$(SERVER_BINARY) $(SERVER_CMD)

build-managed:
	go build -o bin/$(MANAGED_BINARY) $(MANAGED_CMD)

build-mods:
	go build -o bin/$(MODS_BINARY) $(MODS_CMD)

install: build-cli
	mkdir -p $(INSTALL_DIR)
	install -m 0755 bin/$(CLI_BINARY) $(INSTALL_DIR)/$(CLI_BINARY)

run:
	go run $(CLI_CMD)

run-server:
	go run $(SERVER_CMD)

run-managed:
	go run $(MANAGED_CMD)

run-mods:
	go run $(MODS_CMD)

test:
	go test ../...

# Drives the real tmux, herdr, and rex, each on a server of its own that the test starts and kills; a
# multiplexer that is not installed is skipped.
e2e:
	CONTEXT_DROP_E2E=1 go test ../internal/agents -run EndToEnd -count=1 -v

# Runs the full multi-binary stack end-to-end (context-drop-server + mods + cdrop + Deno)
# on loopback ports with temp SQLite DBs; skipped when deno is not installed.
e2e-stack:
	go test -count=1 -v ../internal/e2e

race:
	go test -race ../...

validate: fmt test race

coverage:
	go test ../... -covermode=atomic -coverprofile=$(COVERAGE_PROFILE)
	go tool cover -func=$(COVERAGE_PROFILE) | tail -1

fmt:
	gofmt -s -w cmd internal ../api ../extensionapi ../extensions ../internal ../server

tidy:
	go mod tidy

clean:
	rm -rf bin coverage.out
