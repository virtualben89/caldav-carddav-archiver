# caldav-carddav-archiver

A one-way **CalDAV/CardDAV archive**: it periodically pulls calendars, tasks and contacts from your DAV servers and keeps every version of every item, so nothing is ever lost. Inspired by [mail-archiver](https://github.com/s1t5/mail-archiver). Deutsche Version: [README.de.md](README.de.md).

- Single static Go binary, server-rendered UI (html/template + htmx, vendored, no CDN), PostgreSQL, Docker.
- English and German UI.
- License: AGPL-3.0-only.

## Status

**Early development, milestone M6 (restore).** Working: PostgreSQL schema + migrations, encrypted credentials, CalDAV/CardDAV discovery and incremental sync (events, tasks, contacts) with full versioning and deletion history, a scheduler in `serve`, and a server-rendered web UI (English/German): login with mandatory TOTP for admins, users and roles, servers and accounts management with "test connection" and "sync now", dashboard, an archive browser with version history, raw view, diff and download, full-text search across all visible accounts, and ZIP export of accounts or collections (also as of a past point in time, web and CLI), and an import wizard that lists the accounts of a Mailcow or Stalwart server via its management API and archives many at once (Stalwart service account or per-user app passwords). M5 adds failure backoff with per-account jitter, admin overrides for deletions withheld by the safety guard, notifications (e-mail, Gotify, ntfy, signed JSON webhooks), Prometheus `/metrics`, per-account retention with dry run and GDPR purge, an audit log page with CSV export and a health summary on the dashboard (see [docs/operations.md](docs/operations.md)). M6 adds **restore**: admins write a collection as of any point in time, selected items or a single version back to the server, always into a new collection ("Restored-<date> <name>"), with conditional writes only (nothing is overwritten or deleted), a separate write credential per account, a dry-run preview, invitations suppressed by default, resumable background jobs with a per-item report, and `archiver restore` on the CLI (see [docs/restore.md](docs/restore.md)). Not ready for production data.

## Roadmap

| Milestone | Content |
|---|---|
| M0 | Repository scaffold, CI, Docker image, compose, release automation (0.1.0) |
| M1 | DB schema + migrations, DAV client, sync engine with versioning |
| M2 | Web UI: login + TOTP, users/roles, accounts, dashboard, entry browser, i18n |
| M3 | Full-text search + export (.ics/.vcf, ZIP, point-in-time) |
| M4 | Providers Mailcow + Stalwart, import wizard, service-account mode |
| M5 | Scheduler polish, notifications, Prometheus metrics, retention, audit log UI |
| M6 | Restore (admin only, into a new collection, never overwrites) |
| M7 | Hardening, docs, security review, 1.0.0 |

Details: [docs/architecture.md](docs/architecture.md).

## Quick start

```sh
git clone https://github.com/virtualben89/caldav-carddav-archiver && cd caldav-carddav-archiver
umask 077
openssl rand -hex 24 > secrets/db_password
printf 'postgres://archiver:%s@db:5432/archiver?sslmode=disable' "$(cat secrets/db_password)" > secrets/database_url
openssl rand -base64 32 > secrets/master_key
cp .env.example .env
docker compose up -d --build
curl http://127.0.0.1:8080/healthz
```

The app listens on `127.0.0.1:8080` only; put a reverse proxy in front (see `compose.traefik.example.yaml`). The database is on an internal network and not published. Migrations run automatically on start.

### First admin

The first administrator can only be created on the command line; the password is read from stdin or a hidden prompt, never from a flag:

```sh
docker compose exec app /archiver user create-admin --username admin --email admin@example.com
```

Then open the web UI and sign in. Admins must set up TOTP (authenticator app) right after the first password login; ten single-use recovery codes are shown once. Further users are created in the UI (Users): admins see everything, users only the archive accounts assigned to them (read-only). A global setting can require 2FA for all users.

Recovery from the CLI (all audited): `user list`, `user reset-password --username U`, `user reset-2fa --username U`, `user disable|enable --username U` (`enable` also clears a login lockout).

### Import accounts from Mailcow or Stalwart

1. Servers → Add server (type Stalwart or Mailcow, base URL). On the server page store the **API key** (write-only): Stalwart: an API key of an account limited to `authenticate`, `sysAccountQuery`, `sysAccountGet`; Mailcow: a **read-only** API key with this host's IP in the allow list. "Test API" shows how many accounts the key can list.
2. Stalwart only, optional: a **service account** (login + password of an account with just `authenticate` and `impersonate`) so no per-user passwords are needed.
3. Accounts → Import accounts: pick the server, filter/select accounts (archived ones are marked), choose service account or app passwords (one field per account; empty = skipped), optionally an interval and users to give access.
4. The wizard creates the accounts, tests each DAV connection and shows the result (failed ones are created disabled unless you untick that), then "Sync created accounts now".

Mailcow has no supported service-account mode for DAV; create a per-mailbox app password with only the protocol "DAV". Setup details, least-privilege roles and threat notes: [docs/providers.md](docs/providers.md). The server page also offers "Discover new accounts" and "Check for removed accounts" (informational, nothing is deleted).

CLI equivalents (all audited; secrets only via stdin):

```sh
printf '%s\n' "$API_KEY" | arch server set-api-key --id 1
printf '%s\n' "$SVC_PW"  | arch server set-service-account --id 1 --username archiver@example.com
arch provider list-accounts --server 1 [--json]
arch provider import --server 1 --all-new --auth-mode service_account
printf 'alice@example.com\t%s\n' "$APP_PW" | arch provider import --server 2 --email alice@example.com --auth-mode app_password
```

### Archive an account manually

In the web UI: Servers → Add server, then Accounts → Add account (the DAV password is stored encrypted and can only be replaced, never shown), "Test connection", "Sync now". The same is possible on the CLI:

```sh
arch() { docker compose exec -T app /archiver "$@"; }
arch server add --kind stalwart --name mail --url https://mail.example.com
# The password / app password is read from stdin, never from a flag:
printf '%s\n' 'app-password' | arch account add --server 1 --email alice@example.com
arch account test 1          # discovery only: lists the collections that will be archived
arch sync --account 1        # sync now, prints a summary
arch account list
```

Stalwart service-account mode: with a service account stored on the server, `account add --use-service-account` uses it (login `alice@example.com%archiver@example.com` is formed automatically); the older per-account form `--username 'alice@example.com%archiver@example.com'` with the `archiver` password still works. The scheduler in `serve` syncs every enabled account each `ARCHIVER_SYNC_INTERVAL` (per-account `--interval` overrides). Other commands: `account enable|disable ID`, `server list`, `sync --all`, `migrate`, `rotate-key`; `archiver <command> --help` shows flags.

### Search

Search (top navigation) covers summary, description, location, organizer, attendees, name, e-mails, phones, organization and categories. Case and accents are ignored (`Renee` finds `Renée`).

| Input | Meaning |
|---|---|
| `team besprech` | all words; the last one also as a prefix (finds "Besprechung") |
| `"budget review"` | exact phrase |
| `budget OR review` | either word |
| `budget -review` | without "review" |

If a plain-word search finds nothing and PostgreSQL has `pg_trgm`, a similarity search follows (substrings and typos in summary, location, name, organization, e-mails; words of 3+ characters); the result says so. Filters: account, collection, type, date range (events and tasks overlapping the range; contacts are not date-filtered), include deleted items, and "all versions" (finds text that only existed in an older version and links to it). Results are bookmarkable GET URLs, 25 per page, counted up to 1000. Users only ever see results from accounts assigned to them.

### Export

Account and collection pages have an "Export (ZIP)" button; the Export page adds a point in time and "include deleted items". Each export is audited and streamed (no temporary files). ZIP contents:

```
<account>/<collection>/<uid>.ics|.vcf   one file per item (sanitized, collision-safe names)
<account>/<collection>/deleted/…        deleted items (only with "include deleted")
<account>/<collection>.ics              one VCALENDAR with all events/tasks (VTIMEZONEs deduplicated)
<account>/<collection>.vcf              all vCards of an address book
manifest.json                           export time, instance, app version, point in time,
                                        per file: uid, href, version, sha256, fetched_at, deleted
```

With a point in time (in `ARCHIVER_TIMEZONE`), every item is exported in the version that was current then, items deleted at that moment are left out (or go to `deleted/`), and items created later are absent. On the CLI (as admin, audit actor `cli`):

```sh
arch export --account 1 --out - > alice.zip
arch export --account 1 --collection 3 --at 2026-11-01T12:00:00+01:00 --include-deleted --out - > cal-november.zip
```

`--out FILE` refuses to overwrite an existing file; with the read-only container filesystem use `--out -`.

Key rotation: set the new key as `ARCHIVER_MASTER_KEY`, the old one as `ARCHIVER_MASTER_KEY_OLD`, run `archiver rotate-key`, then remove the old key.

## Configuration

Every variable can also be given as `<NAME>_FILE` (path to a file holding the value, e.g. a Docker secret). Setting both is an error.

| Variable | Default | Description |
|---|---|---|
| `ARCHIVER_LISTEN_ADDR` | `:8080` | Listen address |
| `ARCHIVER_DATABASE_URL` | – | PostgreSQL URL (secret). Required for everything but the landing page; `/readyz` pings the DB |
| `ARCHIVER_MASTER_KEY` | – | Base64 of 32 bytes, encrypts stored credentials (secret). Required for syncing and adding accounts |
| `ARCHIVER_MASTER_KEY_OLD` | – | Previous master key, only for `rotate-key` (secret) |
| `ARCHIVER_SYNC_INTERVAL` | `1h` | Default interval between syncs of an account (Go duration, ≥ 1m) |
| `ARCHIVER_FULL_RESYNC_INTERVAL` | `24h` | How often each collection is fully re-listed to catch deletions a server's sync token misses (Go duration, `0` disables) |
| `ARCHIVER_SYNC_CONCURRENCY` | `4` | Accounts synced in parallel by the scheduler |
| `ARCHIVER_EXPORT_CONCURRENCY` | `2` | ZIP exports running at the same time in the web UI; further requests get "429 Too many requests" |
| `ARCHIVER_RESTORE_CONCURRENCY` | `2` | Parallel PUT requests per restore job (1-16); jobs also share the per-server limit with syncs |
| `ARCHIVER_RESTORE_PREFIX` | `Restored-` | Prefix of restored collection names (`Restored-2026-12-06 1012 Work`), at most 40 characters |
| `ARCHIVER_DELETE_GUARD_PERCENT` | `50` | Safety guard: never mark more than this % of a collection deleted in one sync … |
| `ARCHIVER_DELETE_GUARD_MIN` | `10` | … when that is also more than this many items |
| `ARCHIVER_DAV_MAX_RESPONSE_MIB` | `50` | Max size of one DAV response |
| `ARCHIVER_DAV_MAX_RESOURCE_MIB` | `10` | Max size of one event/task/contact |
| `ARCHIVER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ARCHIVER_TRUSTED_PROXIES` | – | Comma-separated CIDRs whose `X-Forwarded-*` headers are trusted |
| `ARCHIVER_BASE_URL` | – | Public URL, e.g. `https://archive.example.com`. Also used for the CSRF origin check and, when https, for secure cookies |
| `ARCHIVER_COOKIE_SECURE` | `auto` | `auto` (secure cookies when `ARCHIVER_BASE_URL` is https), `true` or `false` |
| `ARCHIVER_SESSION_IDLE_TIMEOUT` | `2h` | Web session ends after this much inactivity (≥ 5m) |
| `ARCHIVER_SESSION_MAX_AGE` | `24h` | Absolute web session lifetime (≥ 5m) |
| `ARCHIVER_INSTANCE_NAME` | `caldav-carddav-archiver` | Shown in the UI and used as TOTP issuer |
| `ARCHIVER_TIMEZONE` | `UTC` | IANA zone (e.g. `Europe/Berlin`) in which the UI shows timestamps; stored times stay UTC. Invalid names fail at startup |
| `ARCHIVER_METRICS` | `off` | `on` serves Prometheus metrics at `/metrics` (see [docs/operations.md](docs/operations.md)) |
| `ARCHIVER_METRICS_TOKEN` | – | Bearer token required for `/metrics` (secret, ≥ 16 characters). Required with `ARCHIVER_METRICS=on` unless `ARCHIVER_METRICS_ADDR` is set |
| `ARCHIVER_METRICS_ADDR` | – | Separate listen address for `/metrics` only, e.g. `127.0.0.1:9090` (the token still applies when set) |
| `ARCHIVER_METRICS_ACCOUNT_LABELS` | `id` | `id` (account id label only) or `email` (adds the account address as label) |

The web UI needs both `ARCHIVER_DATABASE_URL` and `ARCHIVER_MASTER_KEY`; without them only a "not configured" page is served.

## Security notes

- Distroless nonroot image, read-only root filesystem, all capabilities dropped, `no-new-privileges`.
- Strict CSP without inline script/style, no third-party assets; HSTS only behind TLS.
- Web login: Argon2id password hashes, TOTP (mandatory for admins) with single-use recovery codes, server-side sessions (`HttpOnly`, `SameSite=Strict`, idle + absolute timeout, new session id on login and after 2FA), CSRF tokens plus same-origin checks, login throttling per IP and username plus account lockout. Every archive query is scoped to the accounts a user may see.
- Secrets only via environment or `_FILE`, never logged. DAV credentials are stored AES-256-GCM encrypted.
- The DAV client only talks to the configured server origin (no cross-host redirects), verifies TLS by default and caps response sizes and XML depth.
- Archive safety: nothing is ever hard-deleted; mass deletions and vanished collections are held back by a guard (see [docs/architecture.md](docs/architecture.md)).
- Report vulnerabilities privately: see [SECURITY.md](SECURITY.md).

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md). Quick: `make test lint build`. Integration tests (Postgres + Stalwart): `make test-integration`, see [CLAUDE.md](CLAUDE.md).

## License

[AGPL-3.0-only](LICENSE). Vendored htmx is 0BSD (`internal/web/static/htmx.LICENSE`).
