# Performance (M7)

Measured on 2026-12-08 on the development VM (4 vCPU, 7.9 GB RAM shared with
other test stacks, PostgreSQL 18 in Docker with default settings,
`shared_buffers` 128 MB) through the real handler chain (session, RBAC,
templates), not just the SQL.

## Method

`internal/web/perf_test.go` (build tags `integration perf`) seeds a throwaway
database and measures every page 20 times after 3 warm-up requests:

```sh
go test -tags 'integration perf' -run TestPerf -v -timeout 90m ./internal/web/
```

- **Dataset**: 20 accounts, 60 collections, 200 000 items (160 000 events,
  40 000 contacts), 600 000 versions (1–5 per item), 5 % deleted items,
  20 000 unbounded weekly series and 20 000 series with 20 occurrences
  (expanded by the regular re-extraction), 14 400 sync runs, 100 000 audit
  entries. Database size after `VACUUM`: about 2 GB.
- `PERF_ITEMS` scales the archive, `PERF_ONLY` (regexp) selects
  measurements, `PERF_EXPLAIN=1` logs plans of statements over 100 ms
  (auto_explain), `PERF_KEEP=<db>` copies the seeded archive for manual
  `EXPLAIN` (drop it afterwards).

## Results (p50 / p95 in ms)

| Page | Before (0.7) | After (0.8) |
|---|---|---|
| Dashboard (admin) | 632 / 746 | 3 / 4 |
| Dashboard (user, 5 accounts) | 148 / 153 | 3 / 7 |
| Archive: accounts | 511 / 529 | 2 / 3 |
| Admin: accounts | 517 / 610 | 2 / 3 |
| Archive: one account | 40 / 47 | 1 / 3 |
| Collection items, page 1 / page 60 / title filter | 32–39 / 39–45 | 33–35 / 36–37 |
| Search: common word (admin) | 1264 / 1427 | 212 / 252 |
| Search: common word (user) | 1851 / 2117 ¹ | 211 / 229 |
| Search: rare word | 689 / 762 | 32 / 36 |
| Search: prefix | 1267 / 1489 | 201–345 / 218–380 ² |
| Search: phrase | 1403 / 2365 | 186 / 197 |
| Search: all versions | 1429 / 1660 | 229 / 252 |
| Search: typo (trigram fallback) | 1864 / 2386 | 955 / 1151 ³ |
| Search: date range only (1 day) | 1978 / 2210 | 262 / 311 |
| Search: word + date range (1 month) | 1291 / 1536 | 280–312 / 300–446 ² |
| Audit log: first page / action filter / text filter | 10 / 12, 10 / 11, 11 / 82 | 10 / 11, 10 / 12, 11 / 84 |
| Retention dry run (30 days) | 150 / 167 | 78 / 87 |
| Point-in-time export of the largest collection (2.7 MB ZIP) | 255–274 | 223–230 |

¹ Before, the user's accounts held no hit for that word, so it measured the
trigram fallback; now a word they do have is used.
² Range over the last two full runs without code changes in between: the VM
shares its page cache with other stacks, so a 2 GB archive is not always
cached. Runs in between showed the same spread for other searches.
³ See "Remaining".

## Changes

- **Maintained counters** (migration 0010): `collection_stats` holds item,
  deleted and version counts per collection, updated by statement-level
  triggers in the writing transaction. Dashboard, account pages and
  `/metrics` read it instead of counting 600 000 rows. Chosen over a cache
  with a TTL because it is always exact and costs one row update per write
  statement. A test compares the counters with `count(*)` after syncs,
  deletions, retention and purge.
- **Date filter** (migration 0012): the GiST index on the occurrence
  multirange of all versions only knows the outer bounds, so every long
  series was a candidate for every date and its full occurrence list (up to
  1000 ranges) had to be rechecked (~28 µs each, 38 000 candidates for one
  day). `item_occ` holds the occurrences of the *current* version of each
  item split per UTC year, kept in sync by row triggers on
  `items.current_version_id` and `item_versions.occ` that fire only when
  those change and use primary-key lookups only. Candidates drop to the
  current versions and a recheck reads one year: one day 440 ms → 15–25 ms
  for the filter itself. "All versions" searches still use the version
  column. Alternatives measured and rejected: monthly chunks (1.5 GB, same
  candidate count), a GIN index on day numbers (still 33 000 candidates,
  and Postgres recomputed the expression in the recheck), statement-level
  triggers with transition tables (~10 ms extra for every `item_versions`
  update, even unrelated ones).
- **Ranking**: `ts_rank` instead of `ts_rank_cd`; cover density cost about
  1 s for 50 000 hits, `ts_rank` 80 ms.
- **Trigram search** (migration 0013): the folded text of the short fields is
  a stored generated column, so the index recheck and the similarity rank no
  longer run unaccent per row (about a third of the CPU time before).
- **Planner**: searches run with JIT off (~100 ms per query that never paid
  off), `plan_cache_mode = force_custom_plan` (cached generic plans cannot
  see dates or words) and, for date searches without text, without hash
  joins (the date filter matches every contact, and the planner then
  scanned all versions instead of fetching the matching ones by key).
  Text searches count with a window function in the page query instead of a
  second scan.
- **Indexes**: `item_versions (fetched_at DESC, id DESC)` and
  `items (current_version_id)` for newest-first listing without text.

## Costs

- `item_occ`: 380 000 rows, about 300 MB for 160 000 current events, of
  which 20 000 are 10-year weekly series.
- Writes: a sync of a changed series refreshes its `item_occ` rows (about
  5 ms for a long series). The one-time re-extraction after the upgrade
  updates every series and took 15 minutes instead of 2 for this archive
  (background, the archive stays usable).
- Migration 0013 rewrites `item_versions` once (35 s for 600 000 versions,
  needs free space of about the table size).

## Remaining

- **Typo fallback** (~1 s here): it only runs when the full-text search finds
  nothing, and the measured typo ("Besprchung") is similar to a word in
  45 000 items; each candidate needs a trigram similarity check for the
  filter and again for the rank. Rare typos are fast. Capping the candidates
  would make the ranking arbitrary, so it is left as is.
- Searches whose hits are a large share of the archive (common words,
  prefixes, a month of a busy calendar) cost 200–450 ms, depending on how
  much of the archive is cached. With enough RAM for the archive they stay
  near the lower end.
