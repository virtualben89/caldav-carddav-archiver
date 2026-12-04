# Architecture

Status: M1 implements the database, credential encryption, DAV client, sync engine, a basic scheduler and the CLI (see "Implemented in M1" below). Web UI, providers, retention, notifications and restore are still target design.

## Decisions

| Topic | Decision |
|---|---|
| Stack | Go, server-rendered UI (html/template + htmx, vendored), one static binary, distroless nonroot image |
| Database | PostgreSQL (full-text search via tsvector, pg_trgm for substring search) |
| Archive semantics | Full versioning; deletions are only marked; raw .ics/.vcf stored unchanged; new version only if SHA-256 changes |
| Scope v1 | VEVENT, VTODO, vCard. Sources: Mailcow and Stalwart (no generic servers in v1) |
| Source auth | Default: app password per account. Optional service account (Stalwart `user%svc` + impersonate, Mailcow SOGo superuser) |
| Web roles | Admin (everything) and User (only assigned archive accounts) |
| Web login | Local accounts, Argon2id, TOTP + recovery codes. OIDC in v1.x |
| Export | Single .ics/.vcf, ZIP per collection/account, state at a point in time |
| Restore | Admin only, dedicated write credential, always into a new collection "Restored-<date>", never overwrites |
| Retention | Unlimited by default; per-account period; permanent deletion of an account archive (GDPR); everything audit-logged |
| Encryption | Credentials AES-256-GCM (master key via env/Docker secret, rotation via CLI); content in plaintext (searchable), volume encryption is external |
| Sync | Hourly globally, overridable per account, "sync now"; sync-collection (RFC 6578) with CTag/ETag fallback |
| Monitoring | Dashboard status, SMTP mail, webhook (Gotify/ntfy/generic), Prometheus `/metrics` |

## Components

```
┌──────────────── archiver (one Go binary) ────────────────┐
│ web (htmx UI, i18n en/de)   auth (sessions, TOTP, RBAC)  │
│ scheduler -> sync worker -> dav client (CalDAV/CardDAV)  │
│ providers: mailcow, stalwart (account discovery)         │
│ archive (versioning, hash, parser) · search · export     │
│ restore · notify (smtp, webhook) · metrics · audit       │
└─────────────────────────┬────────────────────────────────┘
                          │ internal Docker network
                    PostgreSQL 18
```

One process runs web, scheduler and a worker pool (bounded parallelism per server). A reverse proxy (e.g. Traefik) terminates TLS; the app speaks HTTP on 8080 and honors forwarded headers only from `ARCHIVER_TRUSTED_PROXIES`.

CLI subcommands: `serve`, `healthcheck`, `version` (M0); `migrate`, `server add|list`, `account add|list|enable|disable|test`, `sync`, `rotate-key` (M1); later `create-admin`.

## Data model (core)

- `users`, `user_account_access` (user <-> archive account), `sessions`, `totp` / `recovery_codes`
- `source_servers` (type mailcow|stalwart, base URL, encrypted API key, encrypted service credential, TLS options)
- `archive_accounts` (email, auth mode, encrypted credential, encrypted restore credential, interval, retention, active)
- `collections` (calendar/address book, href, component types, sync token, ctag, status)
- `items` (UID, href, type, current version, `deleted_at`)
- `item_versions` (raw data, ETag, SHA-256, `fetched_at`, extracted fields: summary, dtstart/dtend, location, description, FN, emails, phones, org; `tsvector`)
- `sync_runs` (start/end, counters new/changed/deleted, error), `audit_log`, `settings`

Migrations are embedded and run at startup.

## Security design

- Container: distroless nonroot, read-only rootfs, `cap_drop: ALL`, `no-new-privileges`, Postgres only on an internal network.
- Web: CSRF tokens, cookies `Secure; HttpOnly; SameSite=Strict`, strict CSP (no inline JS), security headers, login rate limit + lockout, server-side sessions.
- Secrets only via env / `*_FILE`, never logged; credentials encrypted at rest and never shown again in the UI.
- DAV/XML/iCal parsing with size and depth limits; TLS verification on (custom CA possible, "insecure" only explicitly per server).
- Least privilege: read credential for sync, separate write credential only for restore; Mailcow API key read-only.
- Strict RBAC check in every handler, with tests.
- CI: golangci-lint (incl. gosec), govulncheck, Trivy image scan, SBOM, cosign-signed images, Dependabot.

## Providers

- **Mailcow:** `GET /api/v1/get/mailbox/all` (read-only key) lists mailboxes. DAV at `/SOGo/dav/<mailbox>/`. Modes: app password (DAV only) or SOGo superuser.
- **Stalwart:** management API (API key) lists accounts. DAV via well-known/principal discovery. Modes: app password or master login `user%svc` (account with `impersonate`).
- Import wizard: add server -> list accounts -> select -> auth mode -> test connection -> done.

## Web UI

Dashboard (sync status, errors, counters), servers, archive accounts, collections, entry browser with version history + diff, search (full text + filters: account, type, period, incl. deleted), export, restore, users/roles, settings (SMTP, webhooks, defaults), audit log, profile (language, TOTP).

## Implemented in M1

Packages: `internal/db` (pool, embedded migrator), `internal/store` (all SQL), `internal/secrets` (AES-GCM), `internal/dav` (client, `davtest` fake server), `internal/extract` (iCalendar/vCard fields), `internal/syncer`, `internal/scheduler`.

### Schema (migration `0001_init.sql`)

| Table | Purpose |
|---|---|
| `source_servers` | kind (`mailcow`/`stalwart`/`generic`), unique name, base URL, `tls_skip_verify`, optional CA PEM |
| `archive_accounts` | server, email (unique per server), auth mode (`app_password`/`service_account`), username, `secret_enc` + `secret_key_id`, reserved `restore_*` credential columns, optional principal URL and `sync_interval`, `enabled`, `last_sync_at/status/error` |
| `collections` | account, kind (`calendar`/`addressbook`), href (unique per account), name/description/color/components, `sync_token`, `ctag`, `deleted_at`, first/last seen |
| `items` | collection, href (unique per collection), UID, kind (`event`/`todo`/`contact`/`other`), `current_version_id`, `deleted_at`, first/last seen |
| `item_versions` | item, `version_no` (unique per item), ETag, SHA-256, raw text, extracted fields (summary … categories), generated `search` tsvector (GIN) |
| `sync_runs` | per account: start/finish, status (`running`/`success`/`partial`/`failed`), counters, error |
| `audit_log` | ts, actor (`cli`, `scheduler`, later user id), action, target, `details` jsonb |
| `settings` | key/value jsonb (unused yet) |

The migrator is a ~60-line embedded runner (`schema_migrations` table, advisory lock, one transaction per file) instead of goose: one dependency less and no `database/sql` adapter. `pg_trgm` and `unaccent` are created if allowed; otherwise `archive_fold()` degrades to identity, so search works without extensions (just without accent folding). Nothing is ever deleted: items and collections only get `deleted_at`.

### Credential encryption

AES-256-GCM, 12-byte random nonce prepended to the ciphertext. The key id (first 4 bytes of SHA-256 over a domain tag + key, hex) is stored next to each ciphertext, so `rotate-key` can decrypt with `ARCHIVER_MASTER_KEY_OLD` and re-encrypt all rows with `ARCHIVER_MASTER_KEY` in one transaction (rows are locked `FOR UPDATE`; any failure rolls back everything).

AAD is `archive_accounts:<id>:<column>` (`secret`, `restore_secret`). Binding to the immutable row id (rather than email/server, which may become editable) means a ciphertext copied to another row or column fails authentication. Because the id is only known after the INSERT, `CreateAccount` inserts a placeholder and encrypts + updates in the same transaction.

### DAV client

Own client on `net/http` + `encoding/xml` (no go-webdav): full control over limits and redirects. iCalendar/vCard field extraction also uses a small own content-line parser instead of go-ical/go-vcard (fewer deps, tolerant of broken data). Hardening:

- Exactly one origin: every href and redirect target must match the base URL's scheme + host, so credentials never leave the server and https cannot be downgraded. Redirects are followed manually (max 5, method and body preserved, needed for `PROPFIND` on well-known URLs).
- TLS verify on; optional extra CA PEM; `tls_skip_verify` only per server. Plain `http` base URLs log a warning.
- Per-request timeout 2 min, per-account deadline 30 min, response cap (`ARCHIVER_DAV_MAX_RESPONSE_MIB`), per-resource cap (`ARCHIVER_DAV_MAX_RESOURCE_MIB`), XML depth limit 32 and no DTDs.
- Errors and logs contain method, path and status only, never the Authorization header or password.
- Hrefs are canonicalized (decoded, re-escaped) so different encodings from one server compare equal. Multiget data has CRLF restored (XML parsing turns CRLF into LF) so hashes match a plain GET.

Discovery: principal URL override, else `/.well-known/caldav`, `/.well-known/carddav`, base path → `current-user-principal` → `calendar-home-set` / `addressbook-home-set` → `PROPFIND Depth: 1`. Archived: calendars supporting VEVENT or VTODO (missing component set = all) and address books; skipped: schedule inbox/outbox, notification and subscribed collections.

### Sync algorithm (per account)

1. Take a Postgres advisory lock (`pg_try_advisory_lock(ns, account_id)`); if held, return "busy" (CLI and scheduler never collide). Mark leftover `running` runs as failed (crash recovery), create a `sync_runs` row.
2. Discover collections. Collections no longer on the server get `deleted_at` – unless *all* collections of a kind vanished at once (guard, run becomes `partial`).
3. Per collection, plan from stored vs. current state:
   - same sync token → skip; different token → `REPORT sync-collection` (sync-level 1, continued while the server reports 507 truncation);
   - token rejected (403/409 `valid-sync-token`) → full listing;
   - no token support: same ctag → skip, else full listing (`PROPFIND Depth: 1` getetag).
4. Members whose ETag equals the archived current version are unchanged. Others are fetched via `calendar-multiget`/`addressbook-multiget` in batches of 100 (individual GET on failure or for hrefs the server skipped); each batch is stored in one transaction.
5. Versioning: SHA-256 of the raw bytes; a new `item_versions` row only if it differs from the current version. An item that reappears gets `deleted_at` cleared (plus a version if content changed).
6. Deletions (404 in sync report, or missing from a full listing) only set `deleted_at`, subject to the safety guard.
7. The collection's sync token and ctag are stored only after it was fully processed (no failed fetches, no guard), so an interrupted or guarded sync repeats from the same point.
8. Finish the run (`success`, `partial` for per-collection problems, `failed` if discovery/auth fails), update `archive_accounts.last_*`, write an audit entry.

Note: Stalwart answers an unknown sync token with an empty 207 instead of 403, so a server-side token reset there is not detectable; it only matters if the server loses history.

### Safety guard

A sync never applies deletions when (a) a full listing returns 0 members while the archive has active items, or (b) more than `ARCHIVER_DELETE_GUARD_PERCENT` % (default 50) of the collection's active items *and* more than `ARCHIVER_DELETE_GUARD_MIN` (default 10) would be deleted. Same for all collections of a kind disappearing at once. The run is `partial` with an explanatory error and the collection state is not advanced, so it is re-evaluated next time. Genuine mass deletions currently stay pending; an admin override is planned for M5.

### Scheduler

Started by `serve` when DB and master key are configured. Every minute (+ jitter) it queries enabled accounts whose `last_sync_at + coalesce(sync_interval, ARCHIVER_SYNC_INTERVAL)` has passed and runs up to `ARCHIVER_SYNC_CONCURRENCY` in parallel (max 2 per source server). Shutdown cancels running syncs; their runs are still recorded.

Full reconciliation: some servers (e.g. Stalwart) answer an unknown or reset sync token with an empty 207 instead of 403/409, so incremental syncs could miss deletions forever. Therefore every collection is fully listed (ETag listing, deletions derived from the diff) when `collections.last_full_sync_at` is empty or older than `ARCHIVER_FULL_RESYNC_INTERVAL` (default 24h, `0` disables), regardless of token/ctag equality. `last_full_sync_at` is only set when that pass completed (same rule as the sync token; a safety-guard block or fetch failure retries next run).

Sync locking order: load account and server (no connection held) → per-server semaphore → acquire a pooled connection and try the per-account advisory lock (`ErrBusy` if taken). The pgx pool defaults to `max(ARCHIVER_SYNC_CONCURRENCY*2+4, 10)` connections unless the database URL sets `pool_max_conns`.

## Testing

Unit tests (parser, versioning, hashing, RBAC, crypto). CI integration tests with Postgres and a Stalwart container as real CalDAV/CardDAV peer; Mailcow API mocked.

M1: unit tests cover crypto incl. tamper detection, multistatus parsing (real Stalwart captures and SOGo-style fixtures in `internal/dav/testdata`), field extraction, versioning/plan/guard decisions and the DAV client against an in-memory fake server (`internal/dav/davtest`). Integration tests (`-tags integration`) run the syncer against Postgres with the fake server (lifecycle, token fallback, guard, locking, rotation) and against a real Stalwart (incl. `user%master` login).

## Milestones

| # | Content | Release |
|---|---|---|
| M0 | Repo scaffold: LICENSE, README en/de, CI, Dockerfile, compose, SECURITY.md, release-please | 0.1.0 |
| M1 | DB schema + migrations, DAV client, sync engine with versioning (account via CLI/config) | 0.2.x |
| M2 | Web UI foundation: login + TOTP, users/roles, accounts, dashboard, entry browser, i18n | 0.3.x |
| M3 | Search + export | 0.4.x |
| M4 | Providers Mailcow + Stalwart, import wizard, service-account mode | 0.5.x |
| M5 | Scheduler polish, notifications, metrics, retention, audit log UI | 0.6.x |
| M6 | Restore | 0.7.x |
| M7 | Hardening, docs, security review | 1.0.0 |

Versioning: SemVer from 0.1.0, Conventional Commits + release-please; every merge to main can release (fix = patch, feat = minor).
