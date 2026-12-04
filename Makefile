VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test test-integration lint vuln docker run

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/archiver ./cmd/archiver

test:
	go test -race -count=1 -cover ./...

# Needs Postgres + Stalwart; defaults match the local test stack described in
# CLAUDE.md (throwaway credentials, 127.0.0.1 only). Override via environment.
test-integration: export ARCHIVER_TEST_DATABASE_URL ?= postgres://archiver:archiver@127.0.0.1:15432/archiver_test?sslmode=disable
test-integration: export ARCHIVER_TEST_STALWART_URL ?= http://127.0.0.1:18081
test-integration: export ARCHIVER_TEST_STALWART_ADMIN ?= admin:Test-Admin-Password-4711
test-integration:
	go test -race -count=1 -tags integration $(TESTFLAGS) ./...

lint:
	golangci-lint run

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

docker:
	docker build --build-arg VERSION=$(VERSION) -t caldav-carddav-archiver:$(VERSION) .

run:
	go run ./cmd/archiver serve
