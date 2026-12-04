# Project conventions

One-way CalDAV/CardDAV archive. Go single static binary, server-rendered UI (html/template + htmx), PostgreSQL, Docker. AGPL-3.0-only. Plan/architecture: `docs/architecture.md`.

## Layout

- `cmd/archiver` – entrypoint, subcommands `serve`, `healthcheck`, `version`
- `internal/config` – env config (`NAME` / `NAME_FILE`)
- `internal/web` – HTTP server, middleware, handlers, embedded `templates/` and `static/`
- `internal/i18n` – catalogs in `locales/en.json`, `locales/de.json`

## Commands

`make test` (race) · `make lint` · `make vuln` · `make build` · `make docker` · `make run`

## Rules

- Code, comments, commit messages, docs in English (exceptions: `README.de.md`, `locales/de.json`).
- `// SPDX-License-Identifier: AGPL-3.0-only` as first line of every Go file.
- Conventional Commits (release-please derives versions from them); squash merge.
- No CDN or external assets; vendor with pinned version and license. CSP forbids inline script/style: no `style=`, no `<script>` bodies, no `hx-on`/eval.
- Every UI string goes through i18n with both `en` and `de` keys (a test enforces identical keys).
- Every handler that exposes archive data performs an explicit RBAC check (admin sees all, user only assigned accounts) and has a test for it.
- Secrets (passwords, API keys, master key, DB URL) are never logged or put in error messages; config via env or `_FILE`.
- Parse untrusted DAV/XML/iCal/vCard input with size and depth limits.
- Tests are required for new logic; `go test -race ./...` and `golangci-lint run` must pass.
- Keep dependencies minimal; prefer stdlib.
- The `go` line in go.mod is the current stable Go; CI and Docker follow it.
