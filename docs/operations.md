# Operations

Running the archive day to day: scheduling, the deletion safety guard, notifications, metrics, retention, purging and the audit log. Deutsche Version: [operations.de.md](operations.de.md).

## Scheduling and failures

- Every account syncs once per interval (`ARCHIVER_SYNC_INTERVAL` or its own interval) in a **fixed slot**: a hash of the account id gives a stable offset within the interval, so 200 accounts with a 1 h interval are spread over the hour instead of all starting at :00. A sync runs at least half an interval after the previous one.
- After **failed runs in a row** the delay doubles: interval, 2×, 4×, … capped at 24 h (or the interval, if that is longer). Any non-failed run resets the counter. The account list and page show the failures and the next attempt; "Sync now" always works.
- "Retest all failed" on the accounts list (and on the import result page) repeats the connection test for all accounts whose last sync failed (8 in parallel) and can enable those that pass.
- An account can switch between its own app password and the server's service account (Stalwart) on its page under "Authentication".

## Withheld deletions (safety guard)

A sync does not apply deletions when more than `ARCHIVER_DELETE_GUARD_PERCENT` % (and more than `ARCHIVER_DELETE_GUARD_MIN`) of a collection's items vanish at once, when a full listing returns nothing while the archive has items (also the case of a server without sync tokens and an emptied collection), or when all collections of a type vanish. The run is "partial", nothing is lost.

The page *Withheld deletions* (`/admin/guards`, linked from the dashboard, the account list and the account page) lists each affected collection with counts and the withheld items:

- **Apply deletions**: the next sync of that collection skips the guard once and marks the items deleted (versions stay in the archive). Audited as `guard.approve` and `guard.applied`.
- **Keep archived state**: the items stay active; their absence is ignored until they reappear on the server (then they are tracked normally again). Audited as `guard.keep`.

## Notifications

*Settings → Notifications* (admins). Each channel has an event selection and a minimum severity (info < warning < error). Secrets (SMTP password, tokens, HMAC secret) are encrypted like account credentials (AAD `notification_channels:<id>:secrets`, re-encrypted by `rotate-key`) and never shown again; leave a field empty to keep the stored value.

| Event | Severity | When |
|---|---|---|
| `sync_failed` | error | an account reached N failed runs in a row (N = "notify after", default 2) — once per failure streak |
| `sync_recovered` | info | the first good run after a notified failure — once |
| `guard_triggered` | warning | deletions withheld in a collection — once until resolved |
| `account_removed` | warning | daily provider check (servers with API key): archived account missing or inactive — once until it is back |
| `retention_done` | info | a retention run deleted data |
| `key_rotated` | info | `archiver rotate-key` finished |
| `login_lockout` | warning | a web user was locked after failed logins — at most once per lockout period |
| `admin_created` | warning | a user was created as or promoted to admin (web or CLI) |
| `restore_finished` | info (warning if partial) | a restore job finished; written/failed counts ([restore.md](restore.md)) |
| `restore_failed` | error | a restore job failed (e.g. the collection could not be created) |

Events are written to a queue in the database (so CLI commands such as `rotate-key` notify too) and delivered by `serve` every few seconds, each channel by its own worker (up to 8 channels at a time, a channel's messages in order), so a hanging target never delays the others: up to 5 attempts with backoff (30 s, 2 min, 8 min, 32 min), at most 200 queued per channel (beyond that new ones are logged as "queue full"). The channel page shows the delivery log (last 100 per channel) and has "Send test notification". Messages are in the instance language set on the notifications page and contain the instance name, account addresses, counts and short error texts — never item contents or secrets — plus a link when `ARCHIVER_BASE_URL` is set.

Outbound HTTP: only http/https, 15 s timeout, at most 3 redirects and only within the same origin (no https → http, tokens never go to another host), responses read up to 64 KiB, no proxy. Private and LAN addresses are allowed on purpose (Gotify in the LAN is the main use case). Consequence (SSRF): an admin can make the server send POST requests to internal addresses — channel configuration is admin-only and audited; do not give the admin role to people you would not let into that network. Errors in the log carry the host and status only, never the URL path/query.

### Gotify

Create an application in Gotify, then a channel of type Gotify: URL `https://gotify.example.lan`, token = the application token. Priority 0 maps the severity (info 2, warning 5, error 8).

### ntfy

URL = server root (`https://ntfy.sh` or your own), topic, optional tags. Authentication: none, access token (`tk_…`) or user/password. Messages are published as JSON to the server root; priority 0 maps the severity (2/3/4). On public servers the topic name works like a password: pick a long random one.

### SMTP

Host and port, STARTTLS (587), implicit TLS (465) or none (only inside a trusted network: the password would travel in plain text), optional user/password (AUTH PLAIN, refused over unencrypted connections unless "none" was chosen explicitly), sender, 1–20 recipients and an optional CA certificate (PEM) for internal mail servers. Certificates are always verified.

### Generic webhook

`POST` with `Content-Type: application/json`, optional `Authorization: Bearer …` or a custom header with a secret value, optional signature. Body (version 1):

```json
{
  "version": 1,
  "id": 42,
  "event": "sync_failed",
  "severity": "error",
  "time": "2026-12-05T10:00:00Z",
  "instance": "Archive",
  "title": "[Archive] Sync failed: alice@example.com",
  "message": "The account alice@example.com failed to sync 2 times in a row.\nLast error: PROPFIND /dav/: unexpected status 401",
  "link": "https://archive.example.com/admin/accounts/7",
  "params": {"account_id": 7, "email": "alice@example.com", "failures": 2, "error": "…"}
}
```

With signing enabled the request carries `X-Archiver-Timestamp` (Unix seconds) and `X-Archiver-Signature: sha256=<hex>` = HMAC-SHA256(secret, timestamp + "." + raw body). Verify it with a constant-time compare and reject old timestamps (e.g. > 5 minutes) against replays:

```python
expected = "sha256=" + hmac.new(secret, f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
ok = hmac.compare_digest(expected, request.headers["X-Archiver-Signature"])
```

## Metrics

Off by default. `ARCHIVER_METRICS=on` serves the Prometheus text format either

- on the main port at `/metrics`, then `ARCHIVER_METRICS_TOKEN` (or `_FILE`) is **required** and every scrape needs `Authorization: Bearer <token>`, or
- on a separate address `ARCHIVER_METRICS_ADDR` (e.g. `127.0.0.1:9090` or an internal Docker network address), which serves only `/metrics` (a token, if set, still applies).

```yaml
scrape_configs:
  - job_name: caldav-carddav-archiver
    scheme: https
    metrics_path: /metrics
    authorization:
      credentials_file: /etc/prometheus/archiver_token
    static_configs:
      - targets: ["archive.example.com"]
```

| Metric | Type | Labels |
|---|---|---|
| `archiver_build_info` | gauge | `version`, `goversion` |
| `archiver_sync_runs_total` | counter | `status` |
| `archiver_sync_duration_seconds` | histogram | – |
| `archiver_notifications_total` | counter | `type`, `result` (sent, retry, failed) |
| `archiver_login_failures_total`, `archiver_exports_total` | counter | – |
| `archiver_retention_deleted_total` | counter | `kind` (versions, items) |
| `archiver_restore_jobs_total` | counter | `status` (done, partial, failed, canceled) |
| `archiver_restore_items_total` | counter | `result` (written, failed) |
| `archiver_restore_jobs` | gauge | `status` (all jobs in the database) |
| `archiver_scheduler_active` | gauge | – (queued or running syncs) |
| `archiver_db_pool_{max,total,acquired,idle}_conns` | gauge | – |
| `archiver_withheld_deletion_collections`, `archiver_notifications_pending`, `archiver_notification_channels_failing` | gauge | – |
| `archiver_account_{items,deleted_items,versions,consecutive_failures,enabled,last_success_timestamp_seconds}` | gauge | `account_id` (+ `email`) |

**Persistent counters**: `archiver_sync_runs_total`, `archiver_notifications_total`, `archiver_exports_total`, `archiver_retention_deleted_total`, `archiver_restore_jobs_total` and `archiver_restore_items_total` are stored in the database (`metric_totals`; every increment, also from CLI commands such as `archiver sync` or `export`). They survive restarts and every instance reports the same values (with several replicas use `max()`, not `sum()`). After the upgrade to 0.8 they start from what the database still knows (sync runs, restore jobs, export audit entries, the delivery log). **Process-local** (restart at 0): `archiver_login_failures_total`, `archiver_sync_duration_seconds`, `archiver_scheduler_active` and the DB pool gauges. Per-account gauges are read from the database and cached for 30 s. Cardinality: six series per account; with `ARCHIVER_METRICS_ACCOUNT_LABELS=email` the address is added as a label (personal data in your monitoring — the default `id` avoids that). Example alerts: `archiver_account_consecutive_failures > 2`, `time() - archiver_account_last_success_timestamp_seconds > 86400`, `archiver_withheld_deletion_collections > 0`.

## Retention

Unlimited by default. A default period (Settings) applies to all accounts without their own (account page → Retention). A daily job (and "Apply retention now") removes, with cutoff = now − N days:

- **old versions** of items once a newer version was archived at or before the cutoff — the **current version is always kept**;
- **items deleted on the server at or before the cutoff** (or in a collection removed by then) completely, with versions and deletion history;
- deletion intervals that ended before the cutoff and emptied removed collections.

Point-in-time exports stay exact for every time inside the window (≥ cutoff). Older points are no longer reconstructible: the cutoff is shown as "earliest reconstructible point" on the account page and in the export form. Items deleted before the cutoff also disappear from "include deleted" exports. Saving a shorter period first shows a dry run of what the next run deletes. Runs are batched, take the account's sync lock (a running sync postpones them), are audited with counts and notify `retention_done`.

Audit log retention (Settings) deletes older audit entries daily and logs that it did (`audit.retention`). Default: unlimited.

## Purging an account (GDPR)

Account page → "Delete archive permanently": type the account's address to confirm. Deletes all collections, items, versions, deletion history and sync runs of the account; optionally the account itself and its user assignments, otherwise it is disabled (enable it to archive again). The audit entry `account.purge` keeps only ids and counts. CLI:

```sh
archiver account purge --id 7 --confirm alice@example.com [--delete-account]
```

Purged data is still in database **backups** until they expire — plan backup retention accordingly.

## Audit log

*Audit log* (admins): newest first, 50 per page (keyset paging), filters for actor, action, target type/id, date range (in `ARCHIVER_TIMEZONE`) and free text (actor, action, target, details), localized action names, details as formatted JSON. "Download CSV" streams all matching entries; cells starting with `=`, `+`, `-`, `@`, tab or CR are prefixed with `'` against formula injection. Downloads are audited (`audit.export`). Every user sees their own security events (logins, 2FA, password, sessions) on their profile.

## Backups

The archive is the PostgreSQL database plus the master key. Back up both, **separately**:

- **Database**: `pg_dump -Fc` daily (or WAL archiving / snapshots for large archives). With the compose file:

  ```sh
  docker compose exec -T db pg_dump -U archiver -Fc archiver > archive-$(date +%F).dump
  ```

- **Master key** (`secrets/master_key`, `ARCHIVER_MASTER_KEY`): it decrypts the stored DAV passwords, restore credentials, provider API keys, service-account secrets, TOTP secrets and notification secrets. Archive content (events, contacts, versions) is plaintext in the database and readable without it. **Without the key these secrets are lost**: the archive stays browsable and exportable, but every account needs its password again, and users must re-enroll TOTP (`archiver user reset-2fa`). Keep the key in a password manager or secret store, never next to the dumps.

**Restoring the archive** (disaster recovery, new host):

```sh
docker compose up -d db                                  # empty database, same version or newer
docker compose exec -T db pg_restore -U archiver -d archiver --clean --if-exists --no-owner < archive-2026-12-07.dump
docker compose up -d app                                 # same master key; migrations run on start
```

Restore into an **empty** database with the same master key. A newer app version migrates the restored schema on start. Downgrades are not supported: never run an older release against a dump made by a newer one (the old binary would not know the newer tables and triggers). Test the restore regularly (e.g. into a throwaway compose project) and check the dashboard counts and a sample export.

**Key rotation** (e.g. when someone who knew the key leaves):

1. Generate a new key: `openssl rand -base64 32 > secrets/master_key.new`.
2. Run `archiver rotate-key` with `ARCHIVER_MASTER_KEY` = new key and `ARCHIVER_MASTER_KEY_OLD` = old key. It re-encrypts every secret in one transaction (all or nothing) and is audited (`key.rotate`, notification `key_rotated`).
3. Restart `serve` with only the new key.
4. Keep the old key until all backups encrypted with it have expired: a dump taken before the rotation still needs the old key.

Purged data (account purge, retention) stays in older dumps until they expire.

## Reverse proxy

The app speaks plain HTTP on port 8080 (bound to 127.0.0.1 in `compose.yaml`). Put a TLS-terminating proxy in front and set

- `ARCHIVER_BASE_URL=https://archive.example.com`: secure `__Host-` cookies, the CSRF origin check and HSTS (`Strict-Transport-Security: max-age=63072000; includeSubDomains`, sent on every response because browsers ignore it over plain http);
- `ARCHIVER_TRUSTED_PROXIES` to the proxy's address or network: only then are `X-Forwarded-For` (client IP for the login throttle and audit) and `X-Forwarded-Proto` honored. Leave it empty if the proxy is not on a fixed network; never set `0.0.0.0/0`.

Long exports stream for minutes: allow long read timeouts on `/export` and do not buffer responses.

**Traefik** (labels; full override in `compose.traefik.example.yaml`):

```yaml
services:
  app:
    environment:
      ARCHIVER_BASE_URL: https://archive.example.com
      ARCHIVER_TRUSTED_PROXIES: 172.16.0.0/12   # the Traefik network
    labels:
      traefik.enable: "true"
      traefik.http.routers.archiver.rule: Host(`archive.example.com`)
      traefik.http.routers.archiver.entrypoints: websecure
      traefik.http.routers.archiver.tls.certresolver: letsencrypt
      traefik.http.services.archiver.loadbalancer.server.port: "8080"
```

**Caddy**:

```
archive.example.com {
	reverse_proxy 127.0.0.1:8080 {
		flush_interval -1
	}
}
```

with `ARCHIVER_TRUSTED_PROXIES=127.0.0.1/32` (Caddy sets `X-Forwarded-For` / `-Proto`).

**nginx**:

```nginx
server {
    listen 443 ssl;
    http2 on;
    server_name archive.example.com;
    # ssl_certificate ... ;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_buffering off;
        proxy_read_timeout 3600s;
        client_max_body_size 2m;
    }
}
```

with `ARCHIVER_TRUSTED_PROXIES=127.0.0.1/32`. The app sets its own security headers (CSP, `X-Frame-Options`, `Referrer-Policy`, …); do not add conflicting ones in the proxy.

## Container hardening

The image is distroless `nonroot` (no shell) and needs no writable path. Run it as in `compose.yaml`:

```yaml
    read_only: true
    cap_drop: [ALL]
    security_opt:
      - no-new-privileges:true
    tmpfs:
      - /tmp
```

`/tmp` is not used by the app (exports stream directly to the client); the tmpfs only keeps Go's runtime and future debugging tools from failing on a read-only root. Keep PostgreSQL on an internal network (`backend: internal: true`). The E2E test of each release runs the whole flow with exactly these settings.

## Monitoring

1. Enable metrics on a separate internal address: `ARCHIVER_METRICS=on`, `ARCHIVER_METRICS_ADDR=0.0.0.0:9090` on a Docker network shared only with Prometheus (or `127.0.0.1:9090` on the host), optionally plus `ARCHIVER_METRICS_TOKEN_FILE`. That listener serves only `/metrics`.
2. Prometheus job:

   ```yaml
   scrape_configs:
     - job_name: caldav-carddav-archiver
       static_configs:
         - targets: ["archiver:9090"]
       # with a token: authorization: { credentials_file: /etc/prometheus/archiver_token }
   ```

3. Alerts (examples):

   ```yaml
   groups:
     - name: archiver
       rules:
         - alert: ArchiverSyncFailing
           expr: archiver_account_consecutive_failures > 2
           for: 1h
         - alert: ArchiverSyncStale
           expr: time() - archiver_account_last_success_timestamp_seconds > 86400 and archiver_account_enabled == 1
         - alert: ArchiverWithheldDeletions
           expr: archiver_withheld_deletion_collections > 0
           for: 6h
         - alert: ArchiverNotificationsFailing
           expr: archiver_notification_channels_failing > 0
           for: 1h
         - alert: ArchiverRestoreItemsFailed
           expr: increase(archiver_restore_items_total{result="failed"}[1h]) > 0
   ```

4. Liveness/readiness: `GET /healthz` (process) and `/readyz` (database ping) on the main port; the image's Docker `HEALTHCHECK` uses `archiver healthcheck`.
5. Notifications (Settings → Notifications) cover the same events for people.
