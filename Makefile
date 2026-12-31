PREFIX ?= $(HOME)/.local
INSTALL_DIR ?= $(PREFIX)/bin
COVERAGE_PROFILE ?= coverage.out

.PHONY: build install run test race e2e e2e-native test-modkit validate coverage fmt tidy clean

build:
	cd core && go build -o ../bin/context-drop-relay ./cmd/context-drop-relay
	go build -o bin/ ./cmd/...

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

validate: fmt test race

coverage:
	cd core && go test -race -cover ./...
	go test ./... -covermode=atomic -coverprofile=$(COVERAGE_PROFILE)
	go tool cover -func=$(COVERAGE_PROFILE) | tail -1

fmt:
	gofmt -s -w cmd core e2e modkit mods

tidy:
	cd core && go mod tidy
	go mod tidy

clean:
	rm -rf bin coverage.out
