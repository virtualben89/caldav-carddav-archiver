# caldav-carddav-archiver

A one-way **CalDAV/CardDAV archive**: it periodically pulls calendars, tasks and contacts from your DAV servers and keeps every version of every item, so nothing is ever lost. Inspired by [mail-archiver](https://github.com/s1t5/mail-archiver). Deutsche Version: [README.de.md](README.de.md).

- Single static Go binary, server-rendered UI (html/template + htmx, vendored, no CDN), PostgreSQL, Docker.
- English and German UI.
- License: AGPL-3.0-only.

## Status

**Early development, milestone M0 (scaffold).** The server only starts, serves a landing page, `/healthz` and `/readyz`. There are no archive features yet. Do not use it for real data.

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

The app listens on `127.0.0.1:8080` only; put a reverse proxy in front (see `compose.traefik.example.yaml`). The database is on an internal network and not published.

## Configuration

Every variable can also be given as `<NAME>_FILE` (path to a file holding the value, e.g. a Docker secret). Setting both is an error.

| Variable | Default | Description |
|---|---|---|
| `ARCHIVER_LISTEN_ADDR` | `:8080` | Listen address |
| `ARCHIVER_DATABASE_URL` | – | PostgreSQL URL (secret). `/readyz` checks DB reachability when set |
| `ARCHIVER_MASTER_KEY` | – | Base64 of 32 bytes, encrypts stored credentials (secret). Validated if set |
| `ARCHIVER_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ARCHIVER_TRUSTED_PROXIES` | – | Comma-separated CIDRs whose `X-Forwarded-*` headers are trusted |
| `ARCHIVER_BASE_URL` | – | Public URL, e.g. `https://archive.example.com` |

## Security notes

- Distroless nonroot image, read-only root filesystem, all capabilities dropped, `no-new-privileges`.
- Strict CSP without inline script/style, no third-party assets; HSTS only behind TLS.
- Secrets only via environment or `_FILE`, never logged.
- Report vulnerabilities privately: see [SECURITY.md](SECURITY.md).

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md). Quick: `make test lint build`.

## License

[AGPL-3.0-only](LICENSE). Vendored htmx is 0BSD (`internal/web/static/htmx.LICENSE`).
