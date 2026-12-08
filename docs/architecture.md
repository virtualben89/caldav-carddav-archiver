# Architecture

Status: M1 implements the database, credential encryption, DAV client, sync engine, a basic scheduler and the CLI (see "Implemented in M1"); M2 adds the web UI with authentication, sessions, RBAC and the archive browser (see "Implemented in M2"); M3 adds search and export (see "Implemented in M3"); M4 adds provider account listing (Mailcow, Stalwart), the import wizard and the server-level service account (see "Implemented in M4"); M5 adds scheduling polish, safety-guard overrides, notifications, metrics, retention, purge and the audit log UI (see "Implemented in M5"); M6 adds restore (see "Implemented in M6" and [restore.md](restore.md)); M7 hardens and completes it (see "Implemented in M7").

## Decisions

| Topic | Decision |
|---|---|
| Stack | Go, server-rendered UI (html/template + htmx, vendored), one static binary, distroless nonroot image |
| Database | PostgreSQL (full-text search via tsvector, pg_trgm for substring search) |
| Archive semantics | Full versioning; deletions are only marked; raw .ics/.vcf stored unchanged; new version only if SHA-256 changes |
| Scope v1 | VEVENT, VTODO, vCard. Sources: Mailcow and Stalwart (no generic servers in v1) |
| Source auth | Default: app password per account. Optional service account on the server (Stalwart `user%svc` + impersonate). Mailcow: app passwords only (no supported DAV superuser, see docs/providers.md) |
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

CLI subcommands: `serve`, `healthcheck`, `version` (M0); `migrate`, `server add|list`, `account add|list|enable|disable|test`, `sync`, `rotate-key` (M1); `user create-admin|list|reset-password|reset-2fa|disable|enable` (M2); `export` (M3); `server set-api-key|set-service-account`, `provider list-accounts|import`, `account add --use-service-account` (M4); `account purge` (M5); `restore`, `restore status|cancel` (M6).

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

- **Mailcow:** `GET /api/v1/get/mailbox/all` (read-only key) lists mailboxes. DAV at `/SOGo/dav/<mailbox>/`. Mode: app password (DAV only); no service account.
- **Stalwart:** JMAP management API (`x:Account/query|get`, API key) lists accounts. DAV via well-known/principal discovery. Modes: app password or master login `user%svc` (account with `impersonate`).
- Import wizard: server -> list + select accounts -> auth mode -> create + test connection -> sync. Details and setup: [providers.md](providers.md).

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

A sync never applies deletions when (a) a full listing returns 0 members while the archive has active items, or (b) more than `ARCHIVER_DELETE_GUARD_PERCENT` % (default 50) of the collection's active items *and* more than `ARCHIVER_DELETE_GUARD_MIN` (default 10) would be deleted. Same for all collections of a kind disappearing at once. The run is `partial` with an explanatory error and the collection state is not advanced, so it is re-evaluated next time. Genuine mass deletions stay pending until an admin applies or keeps them (M5, see below).

### Scheduler

Started by `serve` when DB and master key are configured. Every minute (+ jitter) it queries enabled accounts that are due (since M5: per-account slot and failure backoff, see `store.NextDue`) and runs up to `ARCHIVER_SYNC_CONCURRENCY` in parallel (max 2 per source server). Shutdown cancels running syncs; their runs are still recorded.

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

## Implemented in M3

Packages: `internal/store/search.go`, `internal/store/export.go`, `internal/export` (ZIP writer), `internal/web/h_search.go` + `h_export.go`, CLI `export`.

### Schema (migration `0003_search_export.sql`)

| Object | Purpose |
|---|---|
| `item_deletions` | one row per deletion interval `[deleted_at, restored_at)` of an item; at most one open interval per item (partial unique index). Backfilled from `items.deleted_at` (the only deletion history M1/M2 kept) |
| `archive_trgm_doc(summary, location, fn, org, emails)` | IMMUTABLE folded, lower-cased text of the short fields |
| `item_versions_trgm_idx` | GIN `gin_trgm_ops` on that expression, created only if `pg_trgm` is installed (DO block, like 0001) |
| text search config `archive_hl` | copy of `simple` with `unaccent` as filtering dictionary (when available); used only by `ts_headline`, so snippets of the unfolded text highlight folded matches |

The syncer needed no logic change: `MarkItemsDeleted` opens an interval in the same statement that sets `deleted_at`, and `storeOne` closes the open interval (`restored_at = now()`) whenever a deleted item reappears, with or without a new version. A changed re-creation therefore has `restored_at` equal to the new version's `fetched_at` (same transaction).

### Search

- Store API `Search(ctx, Viewer, SearchQuery)`; every query carries the `visible` RBAC predicate. Account and collection filters are additional `AND` conditions, so a foreign id simply yields no rows (no 404/200 difference to probe). The select boxes are filled from `VisibleAccounts` / `VisibleAllCollections`; the collection select lists all visible collections (no-JS fallback) and htmx narrows it to the chosen account (`GET /search/collections`).
- Full text over the generated `item_versions.search` (`simple` + `archive_fold`). A query of plain words (letters/digits only) becomes `to_tsquery('simple', archive_fold('w1 & w2 & w3:*'))` (prefix on the last word); everything else goes through `websearch_to_tsquery` (phrases, `OR`, `-x`). User text is always a bind parameter; the SQL text is assembled from constants only, and the `to_tsquery` input cannot carry operators because terms are restricted to letters/digits.
- Ranking `ts_rank` (`ts_rank_cd` was ~12x slower per hit on large result sets), ties by the matched version's `fetched_at` (newest first), then item id.
- Scope "current" joins the current version; scope "all" joins every version and keeps per item the best-ranked (then newest) version with `DISTINCT ON`; the hit links to that version and shows "matched in version N of M".
- Date range `[from, to + 1 day)` in `ARCHIVER_TIMEZONE`: an event/task matches if `coalesce(dtstart, due) < to` and `coalesce(dtend, due, dtstart) >= from`; contacts are never date-filtered (the UI says so). Since M7 any occurrence of a recurring event counts (see "Implemented in M7").
- Trigram fallback: only if FTS found nothing, the query consists of plain words (explicit phrase/OR/exclusion syntax is respected, not loosened) and at least one word has ≥ 3 runes. Each such word must appear as a substring (`LIKE`) or similar word (`<%`, `word_similarity` ≥ 0.6) in `archive_trgm_doc(…)`; ranking by `word_similarity`. Without `pg_trgm` (`to_regclass('item_versions_trgm_idx')` is NULL) the fallback is off and `serve` logs one INFO line at startup.
- Snippets: `ts_headline('archive_hl', …)` with Unicode private-use sentinels as `StartSel`/`StopSel`, computed only for the 25 rows of the current page (outer query over the limited CTE). The web layer HTML-escapes the whole snippet and only then turns the sentinels into balanced `<mark>` elements.
- Limits: query ≤ 256 characters (422 otherwise), read-only transaction with `statement_timeout` 5 s (localized 503 message on timeout), page size 25, counting stops at 1001 ("1000+"), pages beyond 40 are clamped.
- The collection item list keeps its M2 `ILIKE` title filter (cheap, scoped to one collection, matches substrings); account and collection pages link to the Search page with the filter preset.

Performance (opt-in `TestSearchExplain`: ~50k item versions over 20k items, local Postgres 18, `-race` build): selective FTS queries use `item_versions_search_idx` (2–4 ms execution), trigram queries use `item_versions_trgm_idx` (bitmap OR of `LIKE` and `%>`), the point-in-time export uses `item_versions_item_id_version_no_key` backwards per item (~11 ms for 6.6k items). For common words (~10 % of rows) the planner correctly prefers a sequential scan (~10 ms). End-to-end `Search` incl. count, page and headlines: 7–30 ms for typical queries, up to ~190 ms for the worst case (common phrase over all versions, 1000+ hits).

### Export

- `export.Write(ctx, store, Viewer, io.Writer, Options)` serves `POST /export` and `archiver export` (admin viewer, audit actor `cli`). It runs in one read-only `REPEATABLE READ` transaction (`ExportSnapshot`), so the per-item pass and the combined-file pass see the same data even while a sync runs. Rows are streamed from pgx straight into `archive/zip` on the `ResponseWriter`; only manifest metadata (a few hundred bytes per item) is kept in memory, nothing touches the filesystem. A test exports 62 MiB of items with ~3 MiB heap growth.
- Layout: `<account>/<collection>/<name>.ics|.vcf`, deleted items in `<collection>/deleted/`, combined `<account>/<collection>.ics` (one `VCALENDAR` with the exporter's `VERSION`/`PRODID`, all components copied verbatim, `VTIMEZONE` once per `TZID`, calendar-level properties such as `METHOD` dropped) or `.vcf` (concatenated vCards, CRLF), and `manifest.json` last (`format`, `exported_at`, `instance`, `app_version`, `point_in_time`, `point_in_time_requested`, `include_deleted`, account, collections with combined-file SHA-256, and per file `path`, `item_id`, `uid`, `href`, `version`, `sha256`, `fetched_at`, `deleted`). Item hashes are the archived SHA-256, which equals the hash of the file bytes (raw data is written unchanged).
- Names: UID, else the href's last segment; letters/digits of any script plus `- _ . @ + ( )` and space, everything else (slashes, control and format characters such as U+202E) becomes `_`; leading and trailing dots/spaces are stripped, Windows device names prefixed, at most 80 bytes (UTF-8 safe), case-insensitive collision suffixes `-2`, `-3` per directory. Empty collections produce no folder.
- HTTP: `POST` + CSRF (every export is audited: actor, account/collection, `at`, `include_deleted`, item count, completion). RBAC before the first byte: a collection id decides the account (`VisibleCollection`), else `VisibleAccount`; both 404 for unassigned ids. A buffered channel with `ARCHIVER_EXPORT_CONCURRENCY` slots (default 2) limits parallel exports; when full, a localized 429 page is returned. The handler lifts the 60 s server write timeout for this response (1 h). `Content-Disposition: attachment; filename="cca-<account>-<collection|all>-<yyyymmdd-hhmm>.zip"` with an ASCII fallback plus RFC 6266/5987 `filename*` (UTF-8). A failure after streaming started can only truncate the ZIP (logged, audited with `complete: false`).

### Point-in-time semantics

For a point in time `T` (default: the snapshot's transaction start):

- an item exists at `T` if it has a version with `fetched_at ≤ T`; it is exported in the latest such version;
- it is deleted at `T` if an `item_deletions` interval contains `T` (`deleted_at ≤ T < restored_at`; open intervals never end), or its collection was marked deleted at or before `T`;
- deleted items are left out, or written to `deleted/` with "include deleted";
- a deletion followed by re-creation under the same href is exact: before, during and after the deletion interval the item is present, absent, present (each time in the version current then).

Known limits: deletions from before migration 0003 are known only as their latest (open) interval, because M1/M2 did not record earlier delete/re-create cycles. Since M5 collections have a deletion history too (`collection_deletions`, backfilled from the latest mark). Times are archive times (when a sync saw the change), not server modification times.

## Implemented in M4

Packages: `internal/provider` (Mailcow + Stalwart clients, `mailcowtest` mock and the standalone `mailcowtest/mailcowmock` used for screenshots, never part of the image), `internal/importer` (create + test accounts, shared by web and CLI), `internal/stalwarttest` (test helper: throwaway Stalwart domains/accounts/API keys), `internal/store/providers.go`, `internal/web/h_import.go`, `cmd/archiver/provider.go`. Setup, research and threat notes: [providers.md](providers.md).

### Schema (migration `0004_providers.sql`)

| Object | Purpose |
|---|---|
| `source_servers` | + `api_url` (NULL = origin of `base_url`), `api_key_enc`/`_key_id` (AAD `source_servers:<id>:api_key`), `service_username`, `service_secret_enc`/`_key_id` (AAD `…:service_secret`), `last_api_check_at`, `last_api_error`; CHECKs keep ciphertext/key id and username/secret pairs together |
| `archive_accounts` | `secret_enc` nullable: `service_account` without own secret = use the server's service account (CHECK: `app_password` always has a secret); + `remote_id`, `import_source` (`manual`/`provider`); unique index on `(server_id, lower(email))` (skipped with a NOTICE if existing data has case-only duplicates; the store checks case-insensitively anyway) |
| `import_wizards` | wizard state: session (FK, `ON DELETE CASCADE`, so logout ends it), server, remote account list (jsonb), selection, results (non-secret), `expires_at` (1 h sliding; expired rows are deleted by the session cleanup loop) |

Existing M1 service-account accounts (own `user%svc` login + secret) keep working unchanged. `rotate-key` re-encrypts server API keys and service secrets in the same transaction as account and TOTP secrets.

### Providers

`provider.New(Config)` returns a client per kind; capabilities, principal hints (`/SOGo/dav/<mailbox>/` for Mailcow) and the service login format (`email%service` for Stalwart) are pure functions of the kind, so the syncer needs no API key. The HTTP client follows the DAV client's rules (TLS options from the server record, 30 s per request, 32 MiB cap, redirects only within the API origin, no https → http). Stalwart: `GET /jmap/session` (management account id, `maxObjectsInGet`), then `x:Account/query` + `x:Account/get` with a result reference in one request per page; the session's `apiUrl` is ignored. Mailcow: one `GET /api/v1/get/mailbox/all`; error objects with HTTP 200, `{}` for empty lists, flags as numbers or strings are handled. Errors are categorized (`unauthorized`, `forbidden`, `not_found`, `tls`, `network`, `unexpected`, `not_supported`, `no_api_key`) and localized in the UI; messages carry method, path, status and short server texts only.

### Import wizard

Admin only, every step a plain form (POST + CSRF, PRG), htmx only for "Test API" on the server page:

1. **Server**: pick a server with an API key (server page: API URL, write-only API key, optional service account, "Test API"). Loading lists the accounts once and stores them in `import_wizards`.
2. **Accounts**: server-side filter (text, domain, all/new/active/inactive), 50 per page, archived accounts marked and not selectable. Each submit saves the checkboxes of the shown page (`shown` + `sel`) and applies a button: page, select/unselect page, select all matching, clear, continue (1–500 accounts).
3. **Auth**: service account (only Stalwart with a stored service account; Mailcow explains why not) or app passwords (one field per account, named by address; empty = skipped). Interval override, users to assign, "create failed accounts disabled" (default on). Passwords are encrypted into `archive_accounts` within this request; on validation errors they are not echoed back.
4. **Verify + create**: `importer.Run` creates the accounts (`ErrConflict` for already archived addresses → "already archived", so a repeated import is idempotent), runs discovery per account (8 parallel, 30 s each; the response write deadline is lifted to 15 min), disables failures if requested, assigns users and audits `provider.import` with counts. Results (no secrets) are stored in the wizard and shown with "Sync created accounts now".

The server page also offers "Discover new accounts" (wizard from step 2 with the "not yet archived" filter) and "Check for removed accounts" (archived accounts missing or inactive remotely, with a per-account "Disable sync"; nothing is deleted).

## Implemented in M5

Packages: `internal/notify` (senders + dispatcher), `internal/metrics` (text exposition), `internal/jobs` (daily jobs), `internal/store/{ops,notify,retention,audit,metrics}.go`, `internal/web/{h_ops,h_notify,h_metrics}.go`. Operator guide: [operations.md](operations.md).

### Schema (migration `0005_ops.sql`)

| Object | Purpose |
|---|---|
| `archive_accounts` | + `consecutive_failures` (backoff, notifications), `retention_days` (NULL = global default), `retention_cutoff` (earliest reconstructible point), `retention_run_at` |
| `collection_deletions` | deletion intervals of collections like `item_deletions`; backfilled from `collections.deleted_at`; written by `MarkCollectionsDeleted`, closed by `UpsertCollection` |
| `collections.guard_kept` | hrefs an admin chose to keep despite their absence ("keep"); a collection's own href = keep the vanished collection |
| `deletion_guards` | per collection: withheld deletions of the latest sync (scope `items`/`collection`, reason, counts, up to 5000 hrefs), `override='apply'` = one-shot approval |
| `notification_channels` | kind `smtp`/`gotify`/`ntfy`/`webhook`, non-secret `config` jsonb, secrets as one encrypted JSON object (AAD `notification_channels:<id>:secrets`, part of `rotate-key`), events, minimum severity |
| `notification_events`, `notification_deliveries` | event (kind, severity, non-secret params) and one delivery per matching channel: queue (pending + `next_attempt_at`) and log (sent/failed, attempts, last error) in one table |
| `notification_conditions` | open conditions for dedup (`sync_failed:acc:7`, `guard:col:3:acc:7`, `removed:acc:7`, `lockout:user:2` with expiry) |
| indexes on `audit_log (action, id)` and `(target_type, target_id, id)` | audit log filters |

### Scheduling

`store.NextDue` is a pure function: never synced → now; after `f` failures → last + min(interval·2^(f−1), max(24 h, interval)); otherwise the first slot `k·interval + offset(id)` (FNV hash of the id) at least half an interval after the last sync. `DueAccounts` evaluates it in Go over the enabled accounts (cheap for thousands), the UI uses the same function for "next sync / next attempt".

### Guard overrides

The syncer records withheld deletions per collection instead of only an error text; an approved guard makes the next sync skip `GuardDeletions` for that collection once (`ConsumeGuardOverride`, audited with the approving admin). Kept hrefs are filtered out before the guard is evaluated, so the collection's sync state advances again; hrefs listed again drop out of the kept set.

### Notifications

Producers call `store.Emit` (or `EmitTx` inside their transaction: admin creation, key rotation), so CLI commands notify without a running dispatcher in the same process. Dedup: `Open` inserts a condition and drops the event if it is already open; `Resolve` deletes it and sends only if it existed ("recovered" once). `serve` runs `notify.Dispatcher`: every 5 s it leases due deliveries (`FOR UPDATE SKIP LOCKED`, 5 min lease), renders title/body from the catalog (`notify.title.<kind>` with `{param}` placeholders) in the `notify_language` setting and sends; failures retry after 30 s, 2 min, 8 min, 32 min, then fail. Senders: `net/smtp` with own PLAIN auth (refuses cleartext unless TLS mode `none`), RFC 2047 subject and quoted-printable body; HTTP senders with the outbound rules from operations.md; webhook HMAC over `timestamp.body`.

### Metrics, retention, purge, audit

- `/metrics`: process counters in `internal/metrics` (no client library: ~150 lines, no dependency tree); DB gauges per account with one aggregate query, cached 30 s. Config refuses `ARCHIVER_METRICS=on` on the main listener without a token.
- Retention and purge take the per-account sync advisory lock (`store.SyncLockNamespace`), so they never race a sync. Version pruning deletes a non-current version only if a newer one was fetched at or before the cutoff — that keeps `Snapshot.Items` exact for every T ≥ cutoff. Deletes run in batches of 1000.
- Audit log: keyset paging on `id`, filter SQL assembled from constant fragments with bind parameters, CSV streamed with `encoding/csv` plus formula escaping.
- Daily jobs (`internal/jobs`, 3–5 min after start, then every 24 h): retention, audit retention, provider check of servers with an API key.

## Implemented in M6

Packages: `internal/restore` (planner, job runner, worker, iCalendar/vCard transforms), `internal/dav/write.go` (`Writer`), `internal/store/restore.go`, `internal/web/h_restore.go`, `cmd/archiver/restore.go`. Guarantees, scheduling, UIDs, providers and troubleshooting: [restore.md](restore.md).

### Schema (migration `0006_restore.sql`)

| Object | Purpose |
|---|---|
| `archive_accounts` | + `restore_mode` (`app_password`/`service_account`, NULL = none) using the M1-reserved `restore_username`, `restore_secret_enc`/`_key_id` (AAD `archive_accounts:<id>:restore_secret`, already part of `rotate-key`); `restore_tested_at`, `restore_test_error`; CHECKs keep mode, username and secret consistent |
| `restore_jobs` | creator, source (`collection`/`items`/`version` + ids, label), `point_in_time`, `include_deleted`, target account, collection kind/name/segment/href/components, options (`new_uids`, `strip_scheduling`), status `queued`/`running`/`done`/`partial`/`failed`/`canceled`, `cancel_requested`, `create_attempted`, counters, error, timestamps |
| `restore_job_items` | the resolved plan: item, version, kind, UID, title, deleted flag, resource name (unique per job), `new_uid`, status `pending`/`attempted`/`written`/`skipped`/`failed`, HTTP status, error |

Source references are `ON DELETE SET NULL`; `account purge` deletes the jobs of the purged account and plan rows of its items (they hold titles and UIDs).

### Engine

- **Plan** (`Engine.Plan`): `Source` validates the request (admin viewer); items stream from the export's point-in-time resolver (`Snapshot.Items` / `Snapshot.ItemsByID`, which now also return version id, title and collection kind) — one source of truth, no raw data kept. Resource names reuse `export.SafeName` + the collision-safe allocator. The preview resolves "now" to an instant that the start form carries.
- **Writer** (`dav.Writer`): created from discovery of the target login's home sets; `CreateCollection` accepts only `^[a-z0-9][a-z0-9-]{0,79}$` below the first home of the kind (405 → `ErrCollectionExists`); `Put` only into collections it created (or adopted by marker), always `If-None-Match: *`, refuses names with `/`, `\`, `..`, control characters; `Adopt` needs the job marker in the description. All M1 hardening (single origin, redirect rules, limits) applies because it uses the same `do`.
- **Run** (`Engine.RunJob`): per-server slot from `Syncer.ServerSlot` (shared with syncs), then the advisory lock `pg_try_advisory_lock(RestoreLockNamespace, job)` on a dedicated connection; `running` jobs whose lock is free are resumed by the worker (5 s tick + kick on creation, 2 jobs in parallel). Items: mark `attempted` (with new UID) → PUT with retries for network/5xx → `written` / `failed`; UID conflict → one retry with a new UID; 412 without precondition on a resumed `attempted` item → `written`. Shutdown leaves the job `running` for resume. Cancel is checked before the collection is created and before every item.
- **Transforms** (`restore/content.go`): a line-preserving unfold/refold parser; `RewriteUID` (top-level VEVENT/VTODO/VJOURNAL/VFREEBUSY incl. overrides, VCARD), `StripScheduling` (`SCHEDULE-AGENT=CLIENT`, drop `SCHEDULE-STATUS`/`SCHEDULE-FORCE-SEND`/`METHOD`, quoted parameters respected, VALARM untouched).

### Web, CLI, ops

Admin routes `/admin/restore` (list, filters), `/admin/restore/new` (GET form; checkboxes submit `item=` via a GET form outside the tables), `POST /admin/restore/preview`, `POST /admin/restore/start`, `/admin/restore/{id}` (+ `/progress` htmx fragment polling every 3 s with a plain refresh link, `POST …/cancel`), `POST /admin/accounts/{id}/restore-credential|restore-test`. Restored collections show "restored by job #N" (`CollectionView.RestoredBy`, matched on target account + href). Notifications `restore_finished` (info/warning) and `restore_failed` (error), audit `restore.create|start|cancel|finish`, `account.restore_credential|restore_test`, metrics see restore.md. Config: `ARCHIVER_RESTORE_CONCURRENCY` (default 2), `ARCHIVER_RESTORE_PREFIX` (default `Restored-`).

## Implemented in M7

Hardening, performance and open items. Security review: [security-review.md](security-review.md); measurements: [performance.md](performance.md).

### Schema (migrations 0007–0011)

| Migration | Object | Purpose |
|---|---|---|
| `0007_login_throttle` | `login_failures (key, at)` | login throttle shared by all instances (keys `ip:…`, `u:…`, `2fa:…`, `pw:…`, `enroll:…`); sliding 15 min window evaluated with the database clock, old rows removed by the session cleanup loop |
| `0008_restore_split` | `restore_jobs.splits` jsonb | extra calendars per refused component (component, name, segment, href, attempted) |
| `0009_occurrences` | `item_versions.occ` tstzmultirange + GiST | occurrences of events/tasks for the date filter; existing rows get the old single-range semantics, then a one-time background re-extraction (`extract_version`) |
| `0010_collection_stats` | `collection_stats` + statement-level triggers | item/deleted/version counts per collection, maintained in the writing transaction |
| `0011_metric_totals` | `metric_totals (name, labels, value)` | persistent metric counters, backfilled from existing data |
| `0012_item_occ` | `item_occ (item_id, yr, occ)` + GiST, triggers on `items` / `item_versions` | occurrences of the current version per UTC year for a fast date filter (the GiST bounds of a long series match every date) |

### Decisions

- **Counters** (dashboard, account and collection pages, `/metrics`): maintained per collection by triggers with transition tables rather than a cached aggregate with a TTL. Triggers are exact at all times (no stale dashboard after a sync), cover every writer without touching its code (sync, retention, purge, re-extraction), and aggregate per statement, so a purge of 600k versions costs one stats update per collection. A correctness test compares them with real counts after every kind of write.
- **Recurrence**: occurrences are expanded at extraction time in Go and stored as a multirange; the filter is a single indexable `occ && tstzrange(from, to)`. Expanding at query time would have to evaluate every recurring candidate visible to the viewer for every search and break SQL paging/counting. Bounds: 1000 occurrences and 10 years after max(DTSTART, extraction time); a series cut by the bounds continues as an open span (matches every range after its last expanded occurrence, up to UNTIL), unsupported rules (BYWEEKNO, SECONDLY, large BYHOUR×BYMINUTE sets) match every range from DTSTART on. Storage: an open-ended weekly series takes ~9 KB per version (TOAST-compressed).
- **Time zones**: TZID → IANA name; else the object's own VTIMEZONE (observance onsets from DTSTART/RRULE/RDATE, cached per year); else a Windows zone name via CLDR `windowsZones.xml` (release-49, territory 001, generated by `internal/extract/gen_windowszones.go`, Unicode License v3); else a path ending in an IANA name; else UTC. All-day dates and floating times stay UTC as before.
- **Metrics persistence**: increments of persistent counters go straight to the database (also from CLI processes); `/metrics` reads them with the other DB values (30 s cache). Process-local: login failures, sync duration histogram, scheduler and pool gauges.
- **Notifications**: one worker per channel, at most 8 channels at a time, at most 4 claimed deliveries per channel and run (within the 5 min lease), busy channels skipped by the next tick.
- **Restore split**: see [restore.md](restore.md#providers).
- **Routes**: registered from one table (`routeTable`); `TestRouteMatrix` enforces a classification for every entry.

## Testing

Unit tests (parser, versioning, hashing, RBAC, crypto). CI integration tests with Postgres and a Stalwart container as real CalDAV/CardDAV peer and management API; Mailcow API mocked.

M1: unit tests cover crypto incl. tamper detection, multistatus parsing (real Stalwart captures and SOGo-style fixtures in `internal/dav/testdata`), field extraction, versioning/plan/guard decisions and the DAV client against an in-memory fake server (`internal/dav/davtest`). Integration tests (`-tags integration`) run the syncer against Postgres with the fake server (lifecycle, token fallback, guard, locking, rotation) and against a real Stalwart (incl. `user%master` login).

M2: unit tests for Argon2id (incl. rehash), TOTP (RFC 6238 vectors, skew, replay), recovery codes, throttle backoff, CSRF/origin checks, session expiry, client IP parsing, diff, static caching, and a render test of every page in en + de that fails on any missing key. Integration tests drive the real handler chain over HTTP against Postgres: forced admin enrollment, TOTP and recovery-code login, replay rejection, RBAC/IDOR matrix, last-admin protection, CSRF rejection, throttle + lockout, session revocation and expiry, admin account flow.

M3: unit tests for prefix-query building (operator injection), parameterized SQL assembly, snippet escaping and `<mark>` balancing, `Content-Disposition`, file name sanitizing (traversal, Unicode, RTL override, device names, length, collisions) and combined iCalendar merging (one `VCALENDAR`, `VTIMEZONE` dedup, LF input). Integration tests: search semantics (accent folding, prefix, phrase, OR, exclusion, all versions, deleted, kind, date range, trigram substring/typo), RBAC including manipulated account/collection filters and the all-versions scope, count cap and paging, statement timeout; point-in-time export across modification, deletion and re-creation with manifest hash verification; streaming memory bound; deletion history over real syncs; HTTP RBAC/IDOR, CSRF rejection, 429 concurrency limit and audit entries for exports.

M4: unit tests for Mailcow parsing (2000 mailboxes, error-as-200, `{}`, tolerant flags, HTML responses), error mapping (wrong key, read-only key, IP allow list, 404, network), size limit, redirect rules (other origin, https → http downgrade, key not leaked), TLS (unknown CA, custom CA PEM, skip-verify) and Stalwart paging/errors against a fake JMAP server. Integration tests: migration upgrade from the v0.4.0 schema with existing data, server credentials incl. AAD binding and rotation, wizard state (session binding, expiry, logout); importer (ok/failed/skipped/exists, disable failed, service-account login + sync) against `davtest`; the web wizard with the Mailcow mock (paging, filters, idempotent re-import, removed-accounts check, expiry, foreign session, CSRF, no secrets in any response, log or audit detail) and against the real Stalwart (least-privilege API key, 60 accounts in pages of 25, service account with only `authenticate` + `impersonate`, wizard → sync of each user's calendar); the RBAC matrix covers every new admin route.

M5: unit tests for jitter/backoff, metrics exposition (parsed), notification texts in en/de for every event, Gotify/ntfy/webhook against `httptest` (HMAC verification, cross-origin redirect refused, no secrets or URL queries in errors), SMTP against an in-test server with STARTTLS/implicit TLS/plain (downgrade refused), CSV escaping, metrics token and config. Integration: guard apply/keep/vanished collections, failure → recovered dedup with backoff, retention with point-in-time snapshots inside the window, purge (lock, confirmation, audit without content), upgrade from v0.5.0 data (collection history backfill), dispatcher retries and delivery log without secrets, and HTTP RBAC/CSRF for every new admin route.

M6: unit tests for UID rewriting (recurrence overrides, folded UID lines, VALARM untouched, vCard, LF input), scheduling stripping (quoted parameters with `;`/`:`, refolding at 75 octets, UTF-8 boundaries, idempotence), segment and display-name sanitizing, and the exact writer requests against `davtest` (MKCALENDAR/extended MKCOL bodies, `If-None-Match`, content types, refused segments/names/foreign collections, adopt marker, SOGo-style 409, privileges). Integration (`davtest` + Postgres): point-in-time collection restore with a modified and a deleted item, address book selection with the UID fallback (incl. the SOGo mock path), resume after a simulated crash (adopted collection, 412 accepted, no duplicate PUTs), cancel before/while running, 5xx retries, new UIDs for a single version, read-only target, restore into another account, the web flow (preview, CSRF, job page, filters, secrets never rendered), the RBAC matrix for every new route, and the upgrade from v0.6.0 data. Against Stalwart: calendar at `T` read back and compared with the archived versions, original untouched (members and ETags), attendee receives no invitation, address book, single version, duplicate-UID fallback, other account via service account, missing permissions → failed with nothing created, badge after the next sync.

M7: the route matrix over all routes (classification, anonymous, non-admin, CSRF incl. cross-site), fuzz targets for all parsers and decoders (seed corpora and found inputs run as tests), throttle shared between two server instances, slow-vs-fast notification channel, persistent metrics across a fresh server, restore-credential CLI (no secret flag, audit), split restore in both server modes plus resume, Outlook/custom VTIMEZONE and RRULE/EXDATE/RDATE/override fixtures, the recurrence date filter end to end, re-extraction, counter correctness through all writers, the env table in both READMEs against `config.go`, and an opt-in performance harness (`-tags 'integration perf'`).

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
| M7 | Hardening, docs, security review | 0.8.x (1.0.0 after the real Mailcow test) |

Versioning: SemVer from 0.1.0, Conventional Commits + release-please; every merge to main can release (fix = patch, feat = minor).
