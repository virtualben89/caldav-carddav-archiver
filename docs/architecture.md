# Architecture

Status: M1 implements the database, credential encryption, DAV client, sync engine, a basic scheduler and the CLI (see "Implemented in M1"); M2 adds the web UI with authentication, sessions, RBAC and the archive browser (see "Implemented in M2"). Search/export, providers, retention, notifications and restore are still target design.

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

CLI subcommands: `serve`, `healthcheck`, `version` (M0); `migrate`, `server add|list`, `account add|list|enable|disable|test`, `sync`, `rotate-key` (M1); `user create-admin|list|reset-password|reset-2fa|disable|enable` (M2).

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

## Implemented in M2

Packages: `internal/auth` (password hashing, TOTP, recovery codes, throttle), `internal/store/users.go` + `browse.go`, `internal/web` (handlers, sessions, CSRF, templates), `cmd/archiver/user.go`.

### Schema (migration `0002_web.sql`)

| Table | Purpose |
|---|---|
| `users` | username (unique on `lower(username)`), email, display name, role `admin`/`user`, Argon2id PHC hash, `password_must_change`, `disabled`, language, TOTP secret (`totp_secret_enc` + key id, AAD `users:<id>:totp`), `totp_enabled`, `totp_last_step` (replay guard), `failed_logins`, `locked_until`, timestamps |
| `user_account_access` | user ↔ archive account assignment (read access for role `user`) |
| `recovery_codes` | SHA-256 of each normalized code (~78 random bits each, so a fast hash suffices), `used_at` |
| `sessions` | id = SHA-256 of the cookie token, user, state `pending_2fa`/`active`, per-session CSRF token, created/last seen/expires, IP, user agent |

`settings` (from 0001) stores `require_2fa_all`. `rotate-key` also re-encrypts TOTP secrets in the same transaction.

### Authentication

- **Bootstrap:** the first admin only via `archiver user create-admin` (password from stdin or a no-echo prompt). The CLI also covers recovery: reset password / 2FA, disable / enable (enable clears a lockout).
- **Passwords:** Argon2id m=64 MiB, t=3, p=4, 16-byte salt, 32-byte key, PHC string; rehash on login when parameters change. 12–256 characters. Unknown users get a dummy hash (same timing), all failures show one generic message. At most 4 hashes run concurrently (memory bound).
- **TOTP:** RFC 6238 (SHA1, 6 digits, 30 s), ±1 step, a step ≤ `totp_last_step` is rejected; the step is consumed with a conditional `UPDATE` so concurrent requests cannot reuse it. Enrollment: secret stored encrypted but not enabled, QR code rendered server-side as inline SVG (`rsc.io/qr`: tiny, pure Go, no dependencies) plus the base32 key; confirming a code enables TOTP and shows 10 recovery codes once. Admins (and everyone if `require_2fa_all`) are forced into enrollment before any other page.
- **Throttling:** in-memory per client IP and per username (sliding 15 min window, 5 free failures, then 1 s, 2 s, 4 s … up to 15 min), plus a DB lockout after 10 failed password or second-factor attempts for 15 min. Client IP comes from `X-Forwarded-For` (rightmost untrusted hop) only when the peer is in `ARCHIVER_TRUSTED_PROXIES`.

### Sessions

Cookie `__Host-cca_session` (secure) or `cca_session`, `HttpOnly`, `SameSite=Strict`, `Path=/`; Secure when `ARCHIVER_BASE_URL` is https or `ARCHIVER_COOKIE_SECURE=true`. The cookie holds 32 random bytes; the DB stores only their SHA-256. A password login creates a session in state `pending_2fa` (max. 10 min) when TOTP is enabled; passing the second factor, enrolling, and changing the password each issue a new session id. Idle (2 h) and absolute (24 h) timeouts are checked on every request; `last_seen_at` is written at most once a minute; expired rows are deleted every 10 minutes. Password change/reset, 2FA reset and disabling a user revoke the user's other sessions. Users can list and end their own sessions.

### Request pipeline and authorization

`accessLog → securityHeaders → requestID → recoverer → loadSession → csrf → mux`. Routes are wrapped in `need(level, handler)` with levels `pending` (TOTP step), `setup` (forced password change / enrollment, logout), `user` (all gates passed) and `admin` (403 otherwise). Gates are derived from the user row on every request, so e.g. promoting a user to admin forces enrollment at their next click.

Archive data is only read through `store.Visible*` functions that take a `Viewer{UserID, Admin}` and filter in SQL (`$admin OR EXISTS user_account_access`). An unassigned account, collection, item or version is therefore indistinguishable from a missing one (404); a version id must additionally belong to the requested item. Admin-only pages return 403 for users. An integration test checks this matrix.

### CSRF

All state changes are POST. The `csrf` middleware first requires a same-origin request (`Sec-Fetch-Site: same-origin`, else `Origin` equal to the `ARCHIVER_BASE_URL` / request origin; requests without either header are non-browser clients), then the per-session synchronizer token from the `csrf_token` form field or the `X-CSRF-Token` header (set for htmx via `hx-headers` on `<body>`, no inline script). Only `POST /login` is accepted without a session (origin check only). Bodies are capped at 1 MiB.

### UI

html/template with one layout and one file per page; every string comes from the i18n catalogs (language: user preference > `cca_lang` cookie from the login page switcher > `Accept-Language` > en). htmx is progressive enhancement only: "sync now" swaps a status box that polls every 3 s while a sync is queued/running (with a plain "refresh" link and a full-page POST/redirect without JS), "test connection" swaps its result box. `htmx-config` disables eval, script tags, indicator styles and the history cache and restricts requests to the own origin. Static assets get content-hash URLs (`?h=`) served with `immutable` caching, otherwise ETag revalidation. Pages are `Cache-Control: no-store`. The diff between two versions is a line LCS (common prefix/suffix trimmed, table capped at 4 M cells, beyond that "all removed / all added"). Downloads use `text/calendar` / `text/vcard` and a filename built only from integers (`event-<item>-v<n>.ics`).

Timestamps are stored in UTC and rendered by one helper (`Page.Time`) in the zone from `ARCHIVER_TIMEZONE` (IANA name, default UTC, validated at startup, `time/tzdata` embedded for distroless): `<time datetime title>` with RFC3339, text `2026-12-04 22:18 CET` (en) or `04.12.2026, 22:18 CET` (de). All-day iCalendar dates stay plain dates (no zone shift). Data tables sit in a keyboard-focusable, labelled `role="region"` scroll container; empty cells show an em dash announced as "none".

"Sync now" goes through a scheduler trigger queue (one queued/running entry per account per process); `syncer.Running` additionally checks `pg_locks` for the advisory lock, so a CLI sync also shows as "already running".

## Testing

Unit tests (parser, versioning, hashing, RBAC, crypto). CI integration tests with Postgres and a Stalwart container as real CalDAV/CardDAV peer; Mailcow API mocked.

M1: unit tests cover crypto incl. tamper detection, multistatus parsing (real Stalwart captures and SOGo-style fixtures in `internal/dav/testdata`), field extraction, versioning/plan/guard decisions and the DAV client against an in-memory fake server (`internal/dav/davtest`). Integration tests (`-tags integration`) run the syncer against Postgres with the fake server (lifecycle, token fallback, guard, locking, rotation) and against a real Stalwart (incl. `user%master` login).

M2: unit tests for Argon2id (incl. rehash), TOTP (RFC 6238 vectors, skew, replay), recovery codes, throttle backoff, CSRF/origin checks, session expiry, client IP parsing, diff, static caching, and a render test of every page in en + de that fails on any missing key. Integration tests drive the real handler chain over HTTP against Postgres: forced admin enrollment, TOTP and recovery-code login, replay rejection, RBAC/IDOR matrix, last-admin protection, CSRF rejection, throttle + lockout, session revocation and expiry, admin account flow.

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
