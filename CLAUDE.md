# Project conventions

One-way CalDAV/CardDAV archive. Go single static binary, server-rendered UI (html/template + htmx), PostgreSQL, Docker. AGPL-3.0-only. Plan/architecture: `docs/architecture.md`.

## Layout

- `cmd/archiver` – entrypoint; `serve` (web, scheduler, notification dispatcher, daily jobs, optional metrics listener), `healthcheck`, `version`, `migrate`, `server`, `account` (incl. `purge`), `sync`, `export`, `rotate-key` (`cli.go`), `restore` (`restore.go`), `user` (`user.go`: first admin + recovery), `provider` + `server set-api-key|set-service-account` (`provider.go`)
- `internal/provider` – provider management APIs (Mailcow REST, Stalwart JMAP `x:Account`), account listing only; kind helpers `Caps`, `PrincipalURL`, `ServiceLogin`; categorized errors (`KindOf`); `mailcowtest` mock (+ standalone `mailcowmock`, test/screenshot only). Research and setup: `docs/providers.md`
- `internal/importer` – creates accounts for remote accounts + DAV test (web wizard and CLI); `internal/stalwarttest` – throwaway Stalwart domains/users/API keys for integration tests (cleaned up)
- `internal/auth` – Argon2id (PHC) passwords, TOTP (RFC 6238), recovery codes, in-memory login throttle
- `internal/config` – env config (`NAME` / `NAME_FILE`)
- `internal/db` – pgx pool + embedded migrator (`migrations/NNNN_*.sql`, never edit an applied file, add a new one)
- `internal/store` – all SQL (servers, accounts, archive, sync runs, audit log, users/sessions/settings in `users.go`); never hard-deletes archive data. Archive reads for the UI live in `browse.go`, `search.go` (FTS + trigram fallback, statement timeout) and `export.go` (read-only snapshot, point-in-time via `item_deletions`) and always take a `Viewer` (RBAC filter in SQL; unassigned = `ErrNotFound`). Deletions go through `MarkItemsDeleted` / `storeOne` so `item_deletions` intervals stay in sync with `items.deleted_at`
- `internal/secrets` – AES-256-GCM credential encryption, AAD `archive_accounts:<id>:<column>`, `source_servers:<id>:api_key|service_secret`, `users:<id>:totp`, `notification_channels:<id>:secrets` and `archive_accounts:<id>:restore_secret` (every new encrypted column must be added to `store.RotateSecrets`)
- `internal/dav` – CalDAV/CardDAV client (single origin, size/depth limits); the only write path is `dav.Writer` (`write.go`: MKCALENDAR/extended MKCOL of a new collection below a discovered home, PUT with `If-None-Match: *` into collections it created; never DELETE/PROPPATCH/unconditional PUT); `dav/davtest` in-memory fake server for tests (incl. writes, `ReadOnly`, `SOGo`, `PutFailures`, `WriteLog`)
- `internal/extract` – iCalendar/vCard field extraction (tolerant own parser)
- `internal/export` – streaming ZIP exporter (per-item files, combined .ics/.vcf, `manifest.json`), shared by web and CLI
- `internal/restore` – restore jobs (admin only): `Plan`/`Create` (point-in-time resolver of the export), `RunJob`/`Worker` (advisory lock per job, per-server slot from the syncer, resumable, cancelable), `TestWrite`, iCal/vCard transforms (`RewriteUID`, `StripScheduling`). Docs: `docs/restore.md`
- `internal/syncer` – per-account sync (advisory lock, versioning, safety guard); `internal/scheduler` – periodic runs in `serve`
- `internal/dbtest` – per-test Postgres schema for integration tests; `Seed` for performance checks (`ARCHIVER_TEST_EXPLAIN=1` runs `TestSearchExplain`)
- `internal/notify` – notification senders (SMTP, Gotify, ntfy, JSON webhook with HMAC) and the dispatcher of the DB queue (`notification_deliveries`); events are queued with `store.Emit`/`EmitTx` (dedup via `notification_conditions`), never with secrets or archive content
- `internal/metrics` – hand-written Prometheus text exposition (process counters); DB gauges are written at scrape time in `web/h_metrics.go`
- `internal/jobs` – daily jobs in `serve`: retention, audit retention, provider check for removed accounts
- Store additions (M5): `ops.go` (NextDue jitter/backoff, guards, settings), `retention.go` (retention, purge; both take the per-account sync advisory lock), `notify.go`, `audit.go`, `metrics.go`; M6: `restore.go` (restore credential, jobs, plan items)
- `internal/web` – HTTP server, middleware, handlers (`h_*.go`; import wizard in `h_import.go`, state server-side in `import_wizards`, never secrets in forms/URLs), sessions/CSRF/authz (`session.go`: `need(level, handler)`), embedded `templates/` (`layout.html` + `partials.html` + one file per page) and `static/` (content-hashed URLs)
- `internal/i18n` – catalogs in `locales/en.json`, `locales/de.json`

## Commands

`make test` (race) · `make test-integration` · `make lint` · `make vuln` · `make build` · `make docker` · `make run`

Integration tests (`-tags integration`) need Postgres and Stalwart. Local stack: `~/stacks/stalwart-test/compose.yaml` (`sudo docker compose up -d` there; Postgres 127.0.0.1:15432, Stalwart 127.0.0.1:18081, admin via `STALWART_RECOVERY_ADMIN`). `make test-integration` uses those defaults; override with `ARCHIVER_TEST_DATABASE_URL`, `ARCHIVER_TEST_STALWART_URL`, `ARCHIVER_TEST_STALWART_ADMIN` (`user:password`). Without them the tests skip. Each test gets its own schema; Stalwart tests create a random domain + users via JMAP (`x:Domain/set`, `x:Account/set`). CI job `integration` does the same with `docker run`. Lint with the tag too: `golangci-lint run --build-tags integration`.

## Rules

- Code, comments, commit messages, docs in English (exceptions: `README.de.md`, `locales/de.json`).
- `// SPDX-License-Identifier: AGPL-3.0-only` as first line of every Go file.
- Conventional Commits (release-please derives versions from them); squash merge.
- No CDN or external assets; vendor with pinned version and license. CSP forbids inline script/style: no `style=`, no `<script>` bodies, no `hx-on`/eval.
- Every UI string goes through i18n with both `en` and `de` keys (a test enforces identical keys).
- Every handler that exposes archive data performs an explicit RBAC check (admin sees all, user only assigned accounts) and has a test for it. Register routes with `need(lvUser|lvAdmin, ...)`; read archive data only via the `Visible*` store functions; extend the RBAC matrix in `internal/web/integration_test.go`.
- State changes are POST only and need the CSRF token (`csrf_token` field or `X-CSRF-Token` header); every change is audited (`store.Audit`, actor `user.Actor()`).
- New page templates need sample data in `render_test.go` (renders every page in en + de and fails on missing keys).
- Secrets (passwords, API keys, master key, DB URL) are never logged or put in error messages; config via env or `_FILE`.
- Parse untrusted DAV/XML/iCal/vCard input with size and depth limits.
- Tests are required for new logic; `go test -race ./...` and `golangci-lint run` must pass.
- Keep dependencies minimal; prefer stdlib.
- The `go` line in go.mod is the current stable Go; CI and Docker follow it.
