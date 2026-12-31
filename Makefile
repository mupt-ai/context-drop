PROGRAMS := cdrop context-drop-server context-drop-managed context-drop-mods
PREFIX ?= $(HOME)/.local
INSTALL_DIR ?= $(PREFIX)/bin
COVERAGE_PROFILE ?= coverage.out

.PHONY: test-modkit lint-labels build install run run-server run-managed run-mods test e2e e2e-stack e2e-native race validate coverage fmt tidy clean

build:
	cd core && go build -o ../bin/context-drop-relay ./cmd/context-drop-relay
	go build -o bin/ $(PROGRAMS:%=./cmd/%)

install:
	mkdir -p $(INSTALL_DIR)
	go build -o $(INSTALL_DIR)/cdrop ./cmd/cdrop

run:
	go run ./cmd/cdrop

run-server:
	go run ./cmd/context-drop-server

run-managed:
	go run ./cmd/context-drop-managed

run-mods:
	go run ./cmd/context-drop-mods

test:
	cd core && go test ./...
	go test ./...

# Drives the real tmux, herdr and rex, each on a server the test starts and kills. A multiplexer that
# is not installed is skipped.
e2e:
	CONTEXT_DROP_E2E=1 go test ./client/agents -run EndToEnd -count=1 -v

# Runs the server, mods service and cdrop together on loopback with temporary databases. Skipped
# without deno.
e2e-stack:
	go test -count=1 -v ./e2e

e2e-native:
	go test -count=1 -v ./e2e/core ./e2e/mods/...

race:
	cd core && go test -race ./...
	go test -race ./...

lint-labels:
	deno test --allow-read=web,extensions --lock=web/deno.lock --frozen web/labels_test.js

test-modkit:
	go test -race ./modkit/... ./mods/storage ./mods/counter

validate: lint-labels test-modkit fmt test race

coverage:
	cd core && go test -race -cover ./...
	go test ./... -covermode=atomic -coverprofile=$(COVERAGE_PROFILE)
	go tool cover -func=$(COVERAGE_PROFILE) | tail -1

fmt:
	gofmt -s -w client cmd core shared e2e extensions modkit mods legacy services/server web

tidy:
	cd core && go mod tidy
	go mod tidy

clean:
	rm -rf bin coverage.out
