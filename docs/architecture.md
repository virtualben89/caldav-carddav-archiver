# Architecture

Status: M0 implements only the scaffold (server, config, i18n, packaging). Everything below is the target design.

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

CLI subcommands: `serve`, `healthcheck`, `version` (M0); later `migrate`, `create-admin`, `rotate-key`.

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

## Testing

Unit tests (parser, versioning, hashing, RBAC, crypto). CI integration tests with Postgres and a Stalwart container as real CalDAV/CardDAV peer; Mailcow API mocked.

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
