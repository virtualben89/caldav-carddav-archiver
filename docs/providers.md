# Provider integration (Mailcow, Stalwart)

German version: [providers.de.md](providers.de.md).

The archiver reads calendars and address books over CalDAV/CardDAV. A *provider* is the mail server's management API, used only to **list accounts** for the import wizard ("which mailboxes exist?") and to know the provider's DAV conventions. Nothing is ever written to the provider.

| | Stalwart (v1.x) | Mailcow (SOGo) | Generic |
|---|---|---|---|
| Account listing | JMAP management API (`urn:stalwart:jmap`) | REST API `GET /api/v1/get/mailbox/all` | no (manual accounts) |
| API credential | API key (bearer token) or `user:password` | `X-API-Key` header, read-only key | — |
| Service account (one credential for all users) | yes: master login `user%service` with `impersonate` | **no** (see below) | no |
| App passwords | yes | yes, protocol access "DAV" | yes |
| DAV discovery | `/.well-known/caldav` / principal | principal hint `/SOGo/dav/<mailbox>/` | well-known |

## What is stored

On the server record: base URL, optional API URL override (default: scheme + host of the base URL), TLS options, the **API key** and the optional **service-account password**, both AES-256-GCM encrypted with the master key (AAD `source_servers:<id>:api_key` / `:service_secret`, covered by `archiver rotate-key`), the service-account login in plain text, and the time and error text of the last API check. Per imported account: e-mail, display name, provider account id (`remote_id`), `import_source=provider`, and either its own encrypted app password or nothing (service-account mode uses the server's credential). Secrets are write-only in the UI, never logged, never put into URLs or hidden fields, and never part of audit details. The import wizard keeps its state (the remote account list and the selection, no secrets) server-side, bound to the admin's session, expiring after 1 h of inactivity.

## Stalwart

Verified against `stalwartlabs/stalwart:v1.2.3` (the integration test stack). This version exposes the management API only via JMAP (capability `urn:stalwart:jmap`, objects `x:Account`, `x:Domain`, `x:ApiKey`, `x:Role`); the older REST endpoint `/api/principal` returns 404. Source: <https://github.com/stalwartlabs/stalwart>; all behaviour below was checked against the running server (see `internal/provider/stalwart_integration_test.go`).

### Listing accounts (least privilege)

The archiver calls `GET /jmap/session` (to find the management account id and `maxObjectsInGet`) and then `x:Account/query` + `x:Account/get` in pages (≤ 500, server limit respected). It reads `name`, `emailAddress`, `@type` (`User`/`Group`), `description` (display name) and `permissions`. Stalwart has no "enabled" flag; an account whose permissions disable `authenticate` is shown as inactive. The session's `apiUrl` is ignored on purpose; requests always go to the configured origin.

Minimal setup:

1. Create an account, e.g. `archiver-api@example.com`, with role *Custom* (no roles) and the permissions **`authenticate`, `sysAccountQuery`, `sysAccountGet`** (plus `sysApiKeyCreate` only while you create the key).
2. Log in as that account and create an API key whose own permission set is `Replace` with `authenticate`, `sysAccountQuery`, `sysAccountGet`. Via JMAP: `["x:ApiKey/set", {"accountId": "<own id>", "create": {"k": {"description": "archiver", "permissions": {"@type": "Replace", "permissions": {"authenticate": true, "sysAccountGet": true, "sysAccountQuery": true}}}}}, "0"]`; the response contains the secret (`API_…`) once.
3. Store it as the server's API key. The archiver sends it as `Authorization: Bearer`. A value containing `:` is sent as basic auth (`user:password`), e.g. for a quick test with an admin; not recommended for production.

Verified: such a key lists all accounts (with paging), is refused `x:ApiKey/get` and every `/set` (`forbidden`); a key without `sysAccountQuery`/`sysAccountGet` gets a JMAP `forbidden` error (shown as "missing permission"); a key without `authenticate` gets HTTP 403 on the session; a wrong key HTTP 401. Note: the bootstrap/recovery admin (`STALWART_RECOVERY_ADMIN`) is not a directory account and cannot own API keys (`x:ApiKey/set` → `notFound`).

### Service account

Stalwart supports master-user logins: authenticating as `alice@example.com%archiver@example.com` with the password of `archiver@example.com` acts as Alice if `archiver` has the **`impersonate`** permission. Verified on v1.2.3: an account with only **`authenticate` + `impersonate`** (permissions `Replace`, no roles) gets `207` for Alice's calendar home; without `impersonate` the same request gets `403`. The archiver forms this login itself in service-account mode, so per-account secrets are not needed.

Threat note: `impersonate` gives full (read **and write**) access to every mailbox, calendar and address book on the server. Use a dedicated account with a long random password, no other permissions, and restrict it with Stalwart's `allowedIps` on the credential if possible. If that is too much power, use per-user app passwords instead (each limited to one user).

## Mailcow

Sources: mailcow API docs <https://docs.mailcow.email/manual-guides/mailcow-UI/u_e-mailcow_ui-api/>, OpenAPI spec <https://raw.githubusercontent.com/mailcow/mailcow-dockerized/master/data/web/api/openapi.yaml>, and the PHP code `data/web/json_api.php`, `data/web/inc/sessions.inc.php`, `data/web/inc/functions.mailbox.inc.php`, `data/web/inc/functions.app_passwd.inc.php`, `data/web/sogo-auth.php` in <https://github.com/mailcow/mailcow-dockerized>. Verified against a real instance (see [below](#verified-against-mailcow-dockerized-2026-11b)); the unit tests use a mock (`internal/provider/mailcowtest`), the opt-in suite `make test-mailcow` the real server.

### API key

- Created under *System › Configuration › Access › Administrators*, card *API*: access **Read-Only** or Read-Write, "Allow API access from these IPs/CIDR network notations", "Skip IP check for API", active. Alternatively `API_KEY_READ_ONLY` + `API_ALLOW_FROM` in `mailcow.conf` (without a valid `API_ALLOW_FROM` both keys are ignored).
- Header `X-API-Key`. A key acts as an administrator; read-only keys may use the `get` routes only. **Use a read-only key** and allow only the archiver host's IP.
- Errors (from `sessions.inc.php` / `json_api.php`): wrong or inactive key → HTTP 401 `{"type":"error","msg":"authentication failed"}`; IP not allowed → HTTP 401 `{"type":"error","msg":"api access denied for ip <ip>"}` (the archiver shows it as "forbidden: … IP not allowed"); write with a read-only key → 403 `API read/write access denied`; unknown route → 404 `route not found`. Application errors may also come as HTTP 200 with `{"type":"error",...}`, which the archiver treats as errors.
- Caution: each failed key attempt is reported to mailcow's fail2ban channel, so repeated failures can ban the archiver's IP. The archiver never retries automatically.

### Listing mailboxes

`GET /api/v1/get/mailbox/all` returns an array of mailbox objects, or `{}` when there are none (no pagination). Fields used: `username` (the address), `name`, `domain`, `active`/`active_int` (1 active, 0 inactive, 2 login disabled → shown as inactive), `attributes.shared` (`"1"` → shown as shared mailbox). Unknown fields are ignored; numbers and strings are accepted for the flags. The per-domain variant `/api/v1/get/mailbox/all/{domains}` returns *all* mailboxes for an unknown domain, so the archiver filters by domain itself. Responses are capped at 32 MiB.

### DAV and app passwords

SOGo serves DAV under `/SOGo/dav/<mailbox>/` (calendars `…/Calendar/personal/`, contacts `…/Contacts/personal/`); imported accounts get the principal hint `/SOGo/dav/<mailbox>/`. Each mailbox needs an **app password** with only the protocol **DAV** enabled (*Mailbox › App passwords*, or `POST /api/v1/add/app-passwd` with `protocols: ["dav_access"]` — that route needs a read-write key, which the archiver does not use). `sogo-auth.php` accepts an app password for `/SOGo/dav` when its own `dav_access` flag is set. With 2FA enabled on a mailbox, its normal password cannot be used for DAV anyway.

### Service account: not supported (verdict)

There is **no documented, supported mechanism** for one credential to read every user's SOGo DAV data over plain DAV basic auth:

- `sogo-auth.php` authenticates DAV basic auth with `check_login(..., ['service' => 'DAV'])` and only accepts the result `'user'`; admin and domain-admin logins get 401. A user or app password authenticates only its own mailbox.
- "Login as mailbox user" (`ALLOW_ADMIN_EMAIL_LOGIN`, <https://docs.mailcow.email/troubleshooting/debug-admin_login_sogo/>) is a web-session feature for the SOGo GUI; current `sogo-auth.php` only handles it for `/SOGo/so/` requests, not for DAV.
- `SOGoSuperUsernames` is not configured by mailcow; maintainers called it "not a supported feature" (<https://github.com/mailcow/mailcow-dockerized/issues/1388>). What it would grant over DAV could not be verified.
- Per-user ACL delegation (SOGo sharing) would have to be granted by every user and is not manageable via the mailcow API.

Therefore Mailcow supports **app-password mode only**; the UI disables the service-account option for Mailcow servers and explains why.

### Verified against mailcow-dockerized 2026-11b

Tested on 2026-12-08 against mailcow-dockerized `2026-11b` (commit `4721f2e`, `ghcr.io/mailcow/sogo:5.12.13-1`, `phpfpm:8.2.36-1`, `nginx:1.30.7-1`), with the archiver's Docker image and `make test-mailcow` (`internal/restore/mailcow_integration_test.go`, build tags `integration,mailcow`, never in CI; reads the keys and app passwords from a local test stack).

**Least-privilege setup**

1. A **read-only** API key (`API_KEY_READ_ONLY` in `mailcow.conf`, or an administrator's API card with access *Read-Only*), with `API_ALLOW_FROM` / the allowed IPs set to the archiver's address. It is sufficient: the archiver only calls `GET /api/v1/get/mailbox/all`; a write call with it answers `403 API read/write access denied`.
2. Per mailbox an **app password with only the protocol DAV** (`dav_access`). It authenticates only its own mailbox (another mailbox's calendar is a `404`, its home lists nothing).
3. TLS: a certificate with a SAN (Let's Encrypt, or your own CA via the server's *CA certificate* field). mailcow's auto-generated self-signed certificate has **only a CN, no SAN**; Go refuses that even when the certificate is trusted ("certificate relies on legacy Common Name field"). Replace it, or as a last resort tick *skip TLS verification* for that server (the test stack does so).

**API findings**

- `GET /api/v1/get/mailbox/all` returns a plain array (no pagination) with `active` and `active_int` as numbers, `attributes` as an object of strings (`shared`, `dav_access`, `sogo_access`, `force_tfa`, `tls_enforce_*`, …), quota fields (`quota`, `quota_used`, `percent_in_use`, `messages`) and `last_*_login`. The archiver reads `username`, `name`, `domain`, `active_int`/`active`, `attributes.shared`; everything else is ignored.
- `active=2` (login disabled): listed as inactive; DAV with its app password answers `401`. Deleting a mailbox removes it from the list, so the daily provider check reports the archived account as removed.
- Errors as documented: wrong key `401 {"type":"error","msg":"authentication failed"}`, unknown route `404 route not found`, read-only write `403`, IP not allowed `401 api access denied for ip <ip>` (from an address outside `API_ALLOW_FROM`). **Without** an `X-API-Key` header mailcow answers `200` with an **empty body**; the archiver treats that as "API key not received" (it used to look like "no mailboxes" and would have flagged every account as removed).
- The per-domain variant `/api/v1/get/mailbox/all/<unknown domain>` returns all mailboxes (unchanged).

**DAV findings (SOGo 5.12.13)**

- `/.well-known/caldav` and `/.well-known/carddav` answer `301` to `/SOGo/dav/` — with the **basic-auth credentials copied into the `Location` URL** (`https://user:password@host/SOGo/dav/`). Accounts imported by the wizard use the principal hint `/SOGo/dav/<mailbox>/` and do not touch well-known; when a redirect is followed, the archiver drops user info from URLs and never puts a `Location` into errors or logs. Be careful with proxies or tools that log redirect targets.
- `current-user-principal` is `/SOGo/dav/<mailbox>` (no trailing slash), homes `…/Calendar/` and `…/Contacts/`. The home also lists `personal.ics` / `personal.xml` (not collections; ignored).
- **The personal calendar reports `resourcetype` calendar *and* `schedule-outbox`**; earlier versions of the archiver skipped it as an outbox, so only additional calendars were archived. Fixed: inbox/outbox are skipped only when they are not calendars. After updating, the next sync archives the personal calendar in full.
- `Contacts/<domain>/` is the domain's **global address list** (every mailbox as a vCard, `sync-collection` → `400`, `addressbook-query` → `501`). It is not user data and is skipped for mailcow servers (an archived copy from an older version is marked deleted, its data kept).
- `sync-collection` works for personal and created collections; the token is a number. An unknown or invalid token falls back to a full listing without false deletions or new versions. Create/modify/delete of events, tasks, contacts, a recurring series with an override, umlauts and a 300 KiB contact photo sync correctly; the deletion guard holds back mass deletions.
- A wrong app password gives `401` (one attempt per sync; no automatic retries). mailcow's netfilter bans an IP after repeated failed logins (`get/fail2ban`: 10 attempts within 600 s, ban 1800 s); a disabled or wrong credential should therefore be fixed rather than left running.
- No rate limiting (`429`) or `5xx` from `/SOGo/dav` or `/api` was seen during the test runs (bursts of back-to-back requests, one account at a time); the archiver's per-server concurrency limit, timeouts and the restore's 5xx retries apply unchanged.

**Not verified:** calendars or address books shared by another user (SOGo sharing is managed in the SOGo web UI, not via DAV ACLs or the mailcow API; discovery skips collections marked `subscribed`, but whether SOGo marks subscriptions that way was not checked), and the behaviour of shared mailboxes (`attributes.shared` = `"1"`; none existed on the test instance).

## Error categories

Provider errors are mapped to: `unauthorized` (key rejected), `forbidden` (valid key, missing permission or IP not allowed), `not_found` (wrong URL), `tls` (certificate), `network` (connect/timeout), `unexpected` (non-JSON, too large, other-origin redirect), `not_supported` (kind/version), `no_api_key`. DAV test failures in the wizard: `auth`, `network`, `tls`, `not_found`, `other`. Messages contain method, path, status and short server texts only.

## HTTP client hardening

Same rules as the DAV client: TLS verification on (custom CA PEM or explicit skip-verify per server), 30 s per request, 2 min per listing, responses capped (32 MiB), redirects only within the API origin (max 3, never https → http), `User-Agent: caldav-carddav-archiver/<version>`, keys only in headers, never in URLs or logs.
