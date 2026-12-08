# Restore

German version: [restore.de.md](restore.de.md).

A restore writes archived data back to a CalDAV/CardDAV server. It is the only feature that writes to a DAV server, so it is deliberately narrow:

- **Admins only.** Every restore page and action answers 403 for users; the CLI needs database access.
- **Always a new collection.** Each job creates a new calendar or address book named `Restored-<YYYY-MM-DD HHMM> <original name>` (prefix: `ARCHIVER_RESTORE_PREFIX`) and writes into it. It never writes into, over or next to an existing collection.
- **Never overwrites, never deletes, never changes.** The only requests are `MKCALENDAR`/extended `MKCOL` on a URL that did not exist and `PUT` with `If-None-Match: *`. There is no code path for `DELETE`, `PROPPATCH` or an unconditional `PUT` (the `dav.Writer` type has no such methods, and tests assert the exact requests sent).
- **Separate write credential.** Syncs keep using the read credential; restores use the account's *restore credential*.

## What can be restored

Everything the export can produce (same point-in-time resolver, `store.Snapshot`):

| Source | Started from | Point in time |
|---|---|---|
| Whole collection | collection page "Restore…", `--collection ID` | any time `T` (default now = current archived state); "include deleted" adds items deleted at `T` |
| Selected items | checkboxes in the collection item list or the search results, "Restore selected"; `--items ID,ID` | the version current at `T` (default now); deleted items are included because they were chosen explicitly. Calendar items and contacts cannot be mixed in one job. At most 1000 items. |
| One version | item page "Restore this version" / per version in the history; `--version ID` | exactly that version |

Times are archive times (when a sync saw a state), see "Point-in-time semantics" in [architecture.md](architecture.md). The form shows the earliest reliable point (the account's retention cutoff); the preview warns if `T` is earlier.

## How a restore runs

1. **Form → preview (dry run).** The preview resolves the plan without touching the server: counts per type, deleted items, size, UIDs that repeat within the plan, items with organizer/attendees, the target account and the collection name. It fixes the point in time ("now" becomes the exact instant) so the started job is exactly what was previewed.
2. **Start.** The job and its plan (one row per item version, with the resource name) are stored (`restore_jobs`, `restore_job_items`) and audited (`restore.create`). The background worker in `serve` picks it up (or `archiver restore --wait` runs it in the CLI process).
3. **Run.** The runner takes the job's advisory lock (one process per job), waits for a slot of the per-server limit shared with syncs, logs in with the target account's restore credential, discovers the home sets and:
   - creates the collection below the first calendar or address book home with `MKCALENDAR` (display name, description "Restored by caldav-carddav-archiver from `<account>/<collection>` at `<T>` (job #N, `<instance>`)", `supported-calendar-component-set` with the components present, e.g. VEVENT and VTODO) or extended `MKCOL` (RFC 5689, resource type addressbook);
   - `PUT`s each item with `If-None-Match: *` and `Content-Type: text/calendar` / `text/vcard`, `ARCHIVER_RESTORE_CONCURRENCY` (default 2) requests in parallel;
   - records each result (written / failed with HTTP status and precondition, new UID if one was assigned).
4. **Finish.** Status `done`, `partial` (some items failed), `failed` (collection not created, or nothing written) or `canceled`; audit `restore.finish`; notification "Restore finished" / "Restore failed" (subscribe in Settings → Notifications); metrics `archiver_restore_jobs_total{status}`, `archiver_restore_items_total{result}` and the gauge `archiver_restore_jobs{status}`.
5. **Archive.** The next sync of the target account archives the new collection like any other. The archive marks it "restored by job #N" (matched by the href recorded in the job); otherwise it is not treated specially. The job page links to the collection on the server and, after that sync, in the archive.

### URLs and names

The URL of the new collection is always derived from the target account's discovered home set plus a generated segment: lower-case ASCII letters, digits and `-` from the name, plus a random suffix (`restored-2026-12-06-1012-work-1a2b3c4d`). User input never becomes a URL; the display name may contain any text (1–200 characters, no control characters). A taken URL (405) fails the job; nothing is reused. Resource names inside the new collection come from the export's sanitizer (UID, else the original file name; collision-safe `-2`, `-3`).

### Resume, retries, cancel

- **Resume after a crash or restart.** Items already `written` are never sent again. Before each `PUT` the item is marked `attempted` (with its new UID, if any). On resume, an `attempted` item answered with `412 Precondition Failed` (no other precondition) is our own earlier write and is counted as written. If the collection creation was sent but its result was lost, the job adopts the collection only if its description carries the job's marker `(job #N, <instance>)`.
- **Retries.** Network errors and `5xx` are retried 3 times with backoff (2 s, 8 s, 32 s). `4xx` are final for the item — except the UID-conflict fallback below.
- **Cancel.** A queued job is canceled at once; a running job stops after the requests in flight. Items already written stay on the server (the restore never deletes); the rest are reported as skipped.

## Scheduling (invitations)

Servers implementing CalDAV scheduling (RFC 6638) send invitations or updates when an object with `ORGANIZER`/`ATTENDEE` is stored by the organizer. A restore must not do that.

- `Schedule-Reply: F` (RFC 6638 §8.1) only applies to `DELETE` by an attendee, so it does not help for `PUT`; the restore does not send it.
- **Default ("Do not send invitations", CLI default):** every `ORGANIZER` and `ATTENDEE` of the scheduling components (VEVENT, VTODO, VJOURNAL, VFREEBUSY) gets `SCHEDULE-AGENT=CLIENT` (RFC 6638 §7.1: the client handles scheduling, the server must not), existing `SCHEDULE-AGENT`, `SCHEDULE-STATUS` and `SCHEDULE-FORCE-SEND` parameters are removed, and a calendar-level `METHOD` is dropped. Organizer and attendees remain visible. `ATTENDEE`s of `VALARM` (e-mail alarm recipients) are not touched. Lines are refolded at 75 octets; everything else stays byte-identical.
- **"Keep scheduling" (`--keep-scheduling`):** the archived data is written unchanged; the server may then send invitations. The preview warns.
- Trade-off: the restored copies stay marked `SCHEDULE-AGENT=CLIENT`, so later edits to them in a client also do not trigger server-side scheduling.

Verified on Stalwart v1.2.3 (integration test `TestStalwartRestore`): an event with organizer = the account owner and an internal attendee, written without the parameter, lands in the attendee's calendar immediately (server-side delivery); the same event restored with the default delivers nothing. External attendees (iMIP e-mail) could not be observed on the test server (its outbound queue stayed empty in both cases), but iMIP is produced by the same scheduling step that `SCHEDULE-AGENT=CLIENT` disables.

## UIDs

- **Default: keep UIDs.** If the server refuses an item because its UID already exists (`403`/`409` with `CALDAV:no-uid-conflict` / `CARDDAV:no-uid-conflict`, or SOGo's `409 "Event UID already in use"`), the item is written once more with a new random UID; the report lists the new UID. Repeated UIDs within one plan (e.g. selected items from two collections) are flagged in the preview and get a new UID when the job is created.
- **"Assign new UIDs" (`--new-uids`):** every item gets a new UID. For iCalendar the UID of every top-level component is rewritten consistently, including all recurrence overrides (`RECURRENCE-ID` instances) of the series; `VALARM` UIDs are left alone. For vCards the `UID` line is rewritten.
- Stalwart enforces UID uniqueness **per collection** (verified: the same UID in another calendar of the same account is accepted), so restoring the same data twice — each time into a new collection — needs no new UIDs. Servers that enforce it per calendar home (RFC 4791 allows both) trigger the fallback.

## Restore credential

Per account, on the admin account page ("Restore credential (write access)"), separate from the sync login:

- **App password:** own login + secret (encrypted with AES-256-GCM, AAD `archive_accounts:<id>:restore_secret`, included in `rotate-key`, write-only in the UI, never logged or audited).
- **Service account:** the server's service account impersonating a user (Stalwart `user%svc`); only for servers with a stored service account.

"Test write access" discovers the home sets and reads `DAV:current-user-privilege-set` (RFC 3744) without creating anything; it reports per home whether `bind`/`write`/`all` is granted. The result is labeled **"server reports write permission (not guaranteed)"**: it is what the server claims, not a probe. **Stalwart reports `all` even for a login without the `davCalMkCol`/`davCalPut` permissions**, so a passed test is not a guarantee there; the restore then fails cleanly (`MKCALENDAR` 403, nothing created). A real probe would have to create a collection and could not remove it again (the restore never sends `DELETE`), so there is none.

CLI (secrets only via no-echo prompt, stdin or `--secret-file`, never as a flag; every action is audited with actor `cli`):

```sh
archiver account restore-credential set --id 7 [--mode app_password|service_account] [--username U] [--secret-file F]
archiver account restore-credential test --id 7
archiver account restore-credential clear --id 7
```

**Target account.** By default the source account; any other archived account can be chosen (its restore credential is used), e.g. to restore a departed user's calendar into a colleague's account.

## Providers

| | Stalwart v1.2.3 (tested) | mailcow 2026-11b / SOGo 5.12.13 (tested) |
|---|---|---|
| Create calendar | `MKCALENDAR` → 201; existing URL → 405 | `MKCALENDAR` → 201 (display name and description kept); existing URL → 405 |
| Component set | as requested | ignored: every calendar takes VEVENT, VTODO (and VFREEBUSY), so mixed calendars never split |
| Create address book | extended `MKCOL` → 201 | extended `MKCOL` → 201, but display name and `addressbook-description` are **dropped** (the URL segment is shown as name) |
| Conditional `PUT` | `If-None-Match: *` honored (412) | **ignored**: a second `PUT` to an existing href answers 204 and overwrites |
| Duplicate UID | 403 `no-uid-conflict`, per collection | sometimes 409 "Event UID already in use.", sometimes accepted (two objects with one UID) |
| Invalid data | 412 `valid-calendar-object-resource` | 404 "the requested object could not be found!" |
| Scheduling | server-side, suppressed by `SCHEDULE-AGENT=CLIENT` | `SCHEDULE-AGENT=CLIENT` suppresses the mail but **not** the copy in internal attendees' calendars (see below) |
| Write login | app password, or service account `user%svc` with `impersonate` | per-mailbox app password with DAV access (a service account does not exist on mailcow) |

Mixed calendars: the restore creates one calendar with the components present (VEVENT, VTODO, VJOURNAL). Both tested servers accept mixed component sets. A server that allows only one component type per calendar answers `403` with `CALDAV:supported-calendar-component` (RFC 4791 §5.3.2.1), either to the `MKCALENDAR` with several components or to the `PUT` of a `VTODO` into a calendar it created for events only. The job then **splits**: the main calendar keeps the primary component (VEVENT if present), and every other component gets one more new calendar `<name> (Tasks)` / `<name> (Journal)` (suffix in the instance language from *Settings → Notifications*, e.g. `(Aufgaben)`), with the URL segment `<segment>-todo` / `-journal`. The same rules apply (new collection, conditional `PUT` only, job marker in the description). The split is stored on the job before the calendar is created, so a resumed job adopts it and routes the remaining items there again. The job page, `archiver restore status` and the `restore.finish` audit entry list the extra calendars; both are marked "restored by job #N" after the next sync. Tested with a fake server in both modes (`davtest` `OneComponent`, `FirstComponentOnly`).

If a server refuses collection creation (403, 405, 501), the job fails with the status and a hint; there is no fallback to existing collections.

### SOGo (mailcow) specifics

Verified against mailcow-dockerized 2026-11b with SOGo 5.12.13 (`make test-mailcow`, `internal/restore/mailcow_integration_test.go`):

- **No overwrite despite the ignored `If-None-Match`.** The restore writes only into collections it created in the same job (a taken URL is never reused) and gives every member a unique name, so the only resource a `PUT` can hit twice is its own earlier write of the same bytes (retry after a 5xx, or resuming an interrupted job). Existing data is never a target.
- **Resume.** A job that already recorded its collection reclaims it from the job record; the description marker (dropped by SOGo for address books) is only needed when the creation result itself was lost. In that rare case on an address book the job fails with "already exists" and the half-created collection stays (visible in SOGo, named after the URL segment).
- **Scheduling.** SOGo ignores `SCHEDULE-AGENT=CLIENT` for internal attendees: restoring a meeting into the organizer's account created the event in the attendee's calendar, or **overwrote the attendee's existing copy with the same UID** (no mail was sent). Without an `ORGANIZER` SOGo schedules nothing (no copy, no mail). Therefore, with "Do not send invitations", restores into SOGo collections (`/SOGo/dav/`) additionally rename `ORGANIZER` to `X-ARCHIVER-ORGANIZER` (value and parameters kept). The restored event then shows no organizer in clients; the archive and exports keep the original. Stored unchanged, an event where the account is only an attendee and `ORGANIZER` is another internal user made SOGo send a mail to that organizer; events without `ORGANIZER` caused no mail and no calendar change in any tested case.
- **Duplicate UIDs.** SOGo does not reliably refuse a second object with the same UID, so items repeating a UID within a plan get their new UID when the job is created (not on a server conflict).
- **Names.** Restored calendars show the job's name; restored address books show the URL segment (`restored-<date>-<name>-<id>`).
- Recurring series with overrides (`RECURRENCE-ID`), tasks in the same calendar, umlauts and a 300 KiB contact photo were restored and read back; the original collection's members and ETags were unchanged afterwards.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| Preview: "The target account has no restore credential" | Set one on the account page; "Test write access". |
| Job failed: `MKCALENDAR …: status 403 … missing permission` | The restore login may not create collections (Stalwart: `davCalMkCol`/`davCardMkCol`; Mailcow: app password without DAV write). Nothing was created. |
| Job failed: status 401 | Wrong or revoked restore secret. |
| Job failed: 501/405 "does not support creating collections" | The server has no DAV collection creation; restore via export + import in a client instead. |
| Items failed with 412 `valid-calendar-object-resource` / 403 `valid-calendar-data` | The server rejects the archived data (e.g. broken objects from an old client). The raw version can be downloaded from the item page. |
| Items failed with 507 / `max-resource-size` | Quota or size limit on the server. |
| Job stays "queued" | No `archiver serve` is running; run `archiver restore status --job N`, or start it with `--wait`. |
| A running job after a restart | It resumes automatically (written items are not repeated). |

## CLI

```sh
archiver restore --collection 12 --at 2026-12-01T09:00:00+01:00 [--include-deleted] [--target-account 7] [--name "…"] [--new-uids] [--keep-scheduling] [--dry-run] [--wait]
archiver restore --items 101,102,103 --wait
archiver restore --version 4711 --dry-run
archiver restore status --job 3
archiver restore cancel --job 3
```

Audit actor `cli` (creation, cancel); the runner audits start/finish as `restore`.

## Research sources

- CalDAV `MKCALENDAR`, `PUT` preconditions (`no-uid-conflict`, `valid-calendar-data`, `max-resource-size`): [RFC 4791 §5.3.1, §5.3.2.1](https://www.rfc-editor.org/rfc/rfc4791#section-5.3.1)
- Extended `MKCOL`: [RFC 5689](https://www.rfc-editor.org/rfc/rfc5689); CardDAV preconditions: [RFC 6352 §6.3.2.1](https://www.rfc-editor.org/rfc/rfc6352#section-6.3.2.1)
- Scheduling, `SCHEDULE-AGENT`, `Schedule-Reply`: [RFC 6638 §7.1, §8.1](https://www.rfc-editor.org/rfc/rfc6638)
- `If-None-Match: *`: [RFC 9110 §13.1.2](https://www.rfc-editor.org/rfc/rfc9110#section-13.1.2); `current-user-privilege-set`: [RFC 3744 §5.4](https://www.rfc-editor.org/rfc/rfc3744#section-5.4)
- Stalwart: [scheduling](https://stalw.art/docs/collaboration/scheduling/), [permissions](https://stalw.art/docs/ref/permissions/); behavior above verified against v1.2.3 on 2026-12-06
- SOGo: [SOGoAppointmentFolders.m](https://github.com/Alinto/sogo/blob/master/SoObjects/Appointments/SOGoAppointmentFolders.m) (`davCreateCalendarCollection`), [SOGoParentFolder.m](https://github.com/Alinto/sogo/blob/master/SoObjects/SOGo/SOGoParentFolder.m) (`davCreateCollection`), [SOGoContentObject.m](https://github.com/Alinto/sogo/blob/master/SoObjects/SOGo/SOGoContentObject.m) (`PUTAction`), bugs [#4813](https://bugs.sogo.nu/view.php?id=4813) (MKCALENDAR fixed in 4.1.1) and [#5276](https://bugs.sogo.nu/view.php?id=5276) (501 when WebDAV is disabled on the host)
