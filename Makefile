VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test test-integration test-mailcow lint vuln docker run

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

# Opt-in checks against a local throwaway mailcow-dockerized (never in CI).
# Reads the API keys from its mailcow.conf and the DAV app passwords
# (ALICE_APP_PASSWORD, BOB_APP_PASSWORD) from test-creds.env; never echoed.
MAILCOW_DIR ?= $(HOME)/stacks/mailcow-test
MAILCOW_DOMAIN ?= mc-test.local
test-mailcow: export ARCHIVER_TEST_DATABASE_URL ?= postgres://archiver:archiver@127.0.0.1:15432/archiver_test?sslmode=disable
test-mailcow:
	@conf=$(MAILCOW_DIR)/mailcow.conf; . $(MAILCOW_DIR)/test-creds.env; \
	ARCHIVER_TEST_MAILCOW_URL=$${ARCHIVER_TEST_MAILCOW_URL:-https://127.0.0.1:$$(grep '^HTTPS_PORT=' $$conf | cut -d= -f2)} \
	ARCHIVER_TEST_MAILCOW_API_KEY=$$(grep '^API_KEY_READ_ONLY=' $$conf | cut -d= -f2-) \
	ARCHIVER_TEST_MAILCOW_API_KEY_RW=$$(grep '^API_KEY=' $$conf | cut -d= -f2-) \
	ARCHIVER_TEST_MAILCOW_ALICE=alice@$(MAILCOW_DOMAIN):$$ALICE_APP_PASSWORD \
	ARCHIVER_TEST_MAILCOW_BOB=bob@$(MAILCOW_DOMAIN):$$BOB_APP_PASSWORD \
	ARCHIVER_TEST_MAILCOW_INSECURE=$${ARCHIVER_TEST_MAILCOW_INSECURE:-1} \
	go test -race -count=1 -tags integration,mailcow -run Mailcow -v ./internal/restore/

lint:
	golangci-lint run

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

docker:
	docker build --build-arg VERSION=$(VERSION) -t caldav-carddav-archiver:$(VERSION) .

run:
	go run ./cmd/archiver serve
