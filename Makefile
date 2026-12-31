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
	gofmt -s -w client cmd core e2e examples extensions modkit mods sdk server

tidy:
	cd core && go mod tidy
	go mod tidy

clean:
	rm -rf bin coverage.out

.PHONY: package-native
package-native: build
	mkdir -p dist
	tar -czf dist/cdrop-native-$$(go env GOOS)-$$(go env GOARCH).tar.gz bin/cdrop bin/cdrop-server bin/cdrop-hire-worker bin/cdrop-hire-supervisor cmd/cdrop-hire-supervisor/README.md mods/hires/README.md mods/harnesses/README.md bin/cdrop-migrate bin/context-drop-relay README.md LICENSE server/README.md client/README.md extensions/README.md cmd/cdrop-migrate/README.md cmd/cdrop-migrate/export.sql cmd/cdrop-migrate/inventory.sql cmd/cdrop-migrate/inventory-all.sql cmd/cdrop-migrate/inventory-all.md cmd/cdrop-migrate/inventory-all-check.sh cmd/cdrop-migrate/rehearse.sh deploy/native/*.md
