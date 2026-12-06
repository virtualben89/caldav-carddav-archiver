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

Events are written to a queue in the database (so CLI commands such as `rotate-key` notify too) and delivered by `serve` every few seconds: up to 5 attempts with backoff (30 s, 2 min, 8 min, 32 min), at most 200 queued per channel (beyond that new ones are logged as "queue full"). The channel page shows the delivery log (last 100 per channel) and has "Send test notification". Messages are in the instance language set on the notifications page and contain the instance name, account addresses, counts and short error texts — never item contents or secrets — plus a link when `ARCHIVER_BASE_URL` is set.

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

Counters are per process (they restart at 0). Per-account gauges are read from the database and cached for 30 s. Cardinality: six series per account; with `ARCHIVER_METRICS_ACCOUNT_LABELS=email` the address is added as a label (personal data in your monitoring — the default `id` avoids that). Example alerts: `archiver_account_consecutive_failures > 2`, `time() - archiver_account_last_success_timestamp_seconds > 86400`, `archiver_withheld_deletion_collections > 0`.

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

- Back up PostgreSQL (e.g. `pg_dump -Fc` daily, or WAL archiving) **and** the master key separately: without the key, stored credentials and notification secrets cannot be decrypted (the archive content itself is plaintext).
- Test restores; the archive is only as good as its backups.
- After `rotate-key`, keep the old key until backups encrypted with it have expired.
