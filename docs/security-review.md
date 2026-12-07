# Security review (M7)

| | |
|---|---|
| Date | 2026-12-06/07 |
| Version reviewed | v0.7.0 (`fc290d2`) plus the M7 changes up to 0.8.0 |
| Reviewer | maintainers (AI-assisted code review), not an external audit |
| Result | 3 Medium, 7 Low, 4 Informational; all Medium and Low fixed or accepted with rationale below |

## Scope

The whole code base: authentication, sessions, CSRF and TOTP (`internal/auth`, `internal/web/session.go`, `h_auth.go`, `h_profile.go`); RBAC in every route and store query (`need()`, `store.Visible*`, `Viewer`); secrets handling and `rotate-key` (`internal/secrets`, `store.RotateSecrets`); the DAV client and the restore writer (`internal/dav`); provider API clients (Mailcow, Stalwart); outbound notifications (`internal/notify`); metrics (`/metrics`, separate listener); export and restore (`internal/export`, `internal/restore`); the CLI (`cmd/archiver`); templates, CSP and security headers; the container image, compose files and CI/release workflows.

Out of scope: third-party services (Stalwart, Mailcow/SOGo, Gotify, ntfy), the host and reverse proxy, PostgreSQL configuration.

## Method

- Manual review of every handler, middleware, store query and outbound client against the threat model in [architecture.md](architecture.md) (untrusted: DAV servers and their data, provider APIs, notification targets, web users incl. assigned non-admins; trusted: admins, the operator, the database).
- Grep audits for risky constructs: `template.HTML`, string-built SQL, `InsecureSkipVerify`, file writes, redirects, `+=` on strings in parsers, map access under concurrency.
- A route-level matrix test that enumerates **every** registered route (`internal/web/routes_integration_test.go`): each route must be classified (public, pending, setup, user, admin); anonymous access ends at the login page (GET) or 403 (state changes); non-admins get 403 on admin routes; every state-changing route rejects a missing, wrong, header-only-wrong and cross-site CSRF token. An unclassified new route fails the test.
- Native Go fuzzing (`testing.F`) with seed corpora for the iCalendar/vCard parser, multistatus XML, the full sync-collection client logic, the search query classifier, export/restore file names, UID rewriting, scheduling stripping, and Mailcow/Stalwart API decoding; each target ran 60 s twice (before and after the fixes). Crashing inputs are kept in `testdata/fuzz` and run in CI as regular tests.
- E2E against the release image with a read-only root file system and all capabilities dropped (`~/m7-e2e`, not part of the repository).

## Findings

| # | Severity | Area | Finding | Status |
|---|---|---|---|---|
| 1 | Medium | Web / auth | **Open redirect after login.** `safeNext` accepted `/<TAB>/evil.example`; browsers strip tabs and newlines from URLs, so the post-login redirect went to `//evil.example` (phishing via a crafted login link). | Fixed in `ffc78ee`: control characters, spaces and backslashes are refused and the target must parse as a bare path. Test cases added. |
| 2 | Medium | Sync / parser | **Quadratic unfolding of folded lines.** The iCalendar/vCard parser (and the restore transformer) appended continuation lines with `+=`. One 10 MiB object of folded lines – which anyone able to put an object into an archived calendar can create, e.g. via an invitation – stalled the sync worker for minutes. | Fixed in `fe52d5c` (builders, linear; regression test with 1 M continuation lines in < 0.1 s). |
| 3 | Medium | Restore | **Endless refold on invalid UTF-8.** Restore's `fold` made no progress on a line with ≥ 75 bytes of UTF-8 continuation bytes and grew memory without bound when an admin restored such an archived item. | Fixed in `fe52d5c` (cut anyway when no rune start is in reach). |
| 4 | Low | Search | U+0149 (`ŉ`) folds to `'n` in `unaccent`, which broke the prefix `to_tsquery` (HTTP 500). User text was always bound, so no injection. | Fixed in `ffc78ee`: every folded word is quoted as a tsquery lexeme. |
| 5 | Low | Auth | The login throttle was in-memory: each replica had its own budget, and the map was only swept above 50 000 keys. | Fixed in `6727d5a`: per-IP and per-user sliding window in the database (`login_failures`), database clock, fails closed. |
| 6 | Low | Headers | HSTS was only sent when the request was recognized as TLS (trusted proxy); behind an unlisted proxy it was missing. | Fixed in `ffc78ee`: also sent when `ARCHIVER_BASE_URL` is https (browsers ignore HSTS on plain http). |
| 7 | Low | DAV client | Escaped dot segments (`%2e`) made canonical hrefs unstable: the same member could be archived under two hrefs (integrity, same origin only). Found by `FuzzSyncCollection`. | Fixed in `22bd06a` (canonicalization iterates to a fixed point). |
| 8 | Low | Export | The case-insensitive name allocator missed Unicode case folds (`ϑ` vs `Θ`): two files could overwrite each other when a ZIP is extracted on a case-insensitive file system. Found by `FuzzSafeName`. | Fixed in `22bd06a`. |
| 9 | Low | Metrics | The separate metrics listener had no read/idle timeout or header limit (slow-client exhaustion on an internal port). | Fixed in `ffc78ee`. |
| 10 | Low | Audit | A failed login records the typed user name (users sometimes paste a password there). | Accepted: needed to investigate attacks; truncated to 64 characters; the audit log is admin-only. |
| 11 | Low | RBAC | Assigned non-admin users see the last sync error of their accounts (method, path, status). | Accepted: no secrets, helps users report problems. |
| 12 | Info | Restore | A bare CR at the 75-octet fold point became CRLF (content change of invalid input). Found by `FuzzStripScheduling`. | Fixed in `22bd06a`. |
| 13 | Info | Headers | `Permissions-Policy` used the obsolete `interest-cohort`; no `Cross-Origin-Resource-Policy`. | Fixed in `ffc78ee` (`browsing-topics=()`, CORP `same-origin`). |
| 14 | Info | Notifications | An admin can make the server send POST requests to internal addresses (Gotify/ntfy/webhook targets in the LAN are the main use case). | Accepted and documented (operations.md "Outbound HTTP"): admin-only and audited. |
| 15 | Info | Restore | "Test write access" reads the privileges the server reports; Stalwart reports `all` without collection-creation rights. | Labelled "server reports write permission (not guaranteed)" in UI, CLI and docs; a real probe would need `DELETE`, which the restore never sends. |

Hardening added while implementing M7 (not pre-existing defects): the DAV writer's set of owned collections is mutex-guarded (collections can now be created while PUTs run, split restore); VTIMEZONE observances with `COUNT` are expanded once (a crafted zone otherwise cost CPU quadratic in years); recurrence expansion is bounded (1000 occurrences, 10 years, limited BYHOUR×BYMINUTE candidates) and the parser fuzz target fails on any input that takes more than 2 s.

## Verified without findings

- **Sessions**: 256-bit random tokens, only SHA-256 stored, new id on login/2FA/password change, idle and absolute timeout, `HttpOnly`, `SameSite=Strict`, `__Host-` prefix and `Secure` with an https base URL. TOTP replay protection is atomic; recovery codes are single-use.
- **CSRF**: every non-GET request needs a same-origin signal and the per-session token; only `POST /login` works without a session (origin check). Enforced by the route matrix test.
- **RBAC**: all archive reads go through `Visible*` with the `$admin OR EXISTS user_account_access` predicate; foreign ids are indistinguishable from missing ones; search filters only narrow.
- **Secrets**: AES-256-GCM with row/column-bound AAD; `rotate-key` covers all six encrypted columns (account secret and restore secret, server API key and service secret, TOTP secret, notification channel secrets) in one transaction; secrets are never rendered, logged, audited or accepted as CLI flags (E2E greps logs and DB text for every secret used).
- **Outbound clients** (DAV, providers, notifications): single origin, no https→http downgrade, redirects bounded, response size caps, XML without DTDs and with a depth limit, errors without URLs/credentials.
- **Templates/CSP**: html/template autoescaping; the few `template.HTML` values are built from escaped text or integers only; CSP without `unsafe-*`, `frame-ancestors 'none'`, no inline script/style.
- **Container**: distroless `nonroot`, no shell; runs with read-only root file system, `cap_drop: ALL`, `no-new-privileges` and a tmpfs `/tmp` (E2E checks the flags and the full flow under them). The app needs no writable path (exports stream, no temporary files).
- **Supply chain**: all GitHub Actions pinned by SHA; Dependabot (weekly, grouped) for Go modules, Dockerfile, compose and Actions; govulncheck and Trivy in CI; releases are cosign-signed (keyless) with buildx SBOM and provenance attestations, and the SPDX SBOMs are attached to the GitHub release.

## Recommendations for operators

Set `ARCHIVER_BASE_URL` to the https URL and `ARCHIVER_TRUSTED_PROXIES` to the proxy network; keep `/metrics` on a separate internal address or behind a token; back up the master key separately from the database; only give the admin role to people you would let into the network the notification targets live in. See [operations.md](operations.md).
