CLI_BINARY := cdrop
SERVER_BINARY := context-drop-server
CLI_CMD := ./cmd/cdrop
SERVER_CMD := ./cmd/context-drop-server
PREFIX ?= $(HOME)/.local
INSTALL_DIR ?= $(PREFIX)/bin
COVERAGE_PROFILE ?= coverage.out

.PHONY: build build-cli build-server install run run-server test e2e race validate coverage fmt tidy clean

build: build-cli build-server

build-cli:
	go build -o bin/$(CLI_BINARY) $(CLI_CMD)

build-server:
	go build -o bin/$(SERVER_BINARY) $(SERVER_CMD)

install: build-cli
	mkdir -p $(INSTALL_DIR)
	install -m 0755 bin/$(CLI_BINARY) $(INSTALL_DIR)/$(CLI_BINARY)

run:
	go run $(CLI_CMD)

run-server:
	go run $(SERVER_CMD)

test:
	go test ./...

# Drives the real tmux, herdr, and rex, each on a server of its own that the test starts and kills; a
# multiplexer that is not installed is skipped.
e2e:
	CONTEXT_DROP_E2E=1 go test ./internal/agents -run EndToEnd -count=1 -v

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
