// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Search limits.
const (
	SearchPageSize = 25
	SearchMaxTotal = 1000 // counting stops here ("1000+"), also the deepest reachable result
	SearchMaxQuery = 256  // characters
	maxTrgmTerms   = 8
)

// Snippet highlight sentinels (Unicode private use, never produced by
// escaping); the web layer escapes the snippet and then turns them into <mark>.
const (
	HLStart = ""
	HLStop  = ""
)

// Search modes reported in SearchResult.Mode.
const (
	ModeFTS  = "fts"
	ModeTrgm = "trgm"
)

// searchTimeout is the statement_timeout of search queries (a var for tests).
var searchTimeout = "5s"

// ErrSearchTimeout is returned when a search exceeds the statement timeout.
var ErrSearchTimeout = errors.New("search timed out")

// SearchQuery is a validated search request. From/To bound the date range
// [From, To) for events and tasks; contacts ignore it.
type SearchQuery struct {
	Text           string
	AccountID      int64 // 0 = all visible
	CollectionID   int64 // 0 = all visible
	Kind           string
	From, To       *time.Time
	IncludeDeleted bool
	AllVersions    bool // search every version, not only the current one
	Page           int  // 1-based
	Trgm           bool // trigram fallback available (see HasTrigramIndex)
}

// SearchHit is one result item; VersionID is the matched version.
type SearchHit struct {
	ItemID, VersionID   int64
	VersionNo, Versions int
	Current             bool
	Kind, Title         string
	Start, Due          *time.Time
	Org, Email          string
	DeletedAt           *time.Time
	AccountID           int64
	AccountEmail        string
	CollectionID        int64
	CollectionName      string
	Snippet             string // plain text with HLStart/HLStop markers
	TitleHL             string // Title with HLStart/HLStop markers (empty without a text query)
}

// SearchResult is one result page. Total is capped at SearchMaxTotal; Capped
// reports that there are more.
type SearchResult struct {
	Hits   []SearchHit
	Total  int
	Capped bool
	Mode   string
}

// HasTrigramIndex reports whether migration 0003 could create the pg_trgm index.
func (s *Store) HasTrigramIndex(ctx context.Context) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT to_regclass('item_versions_trgm_idx') IS NOT NULL`).Scan(&ok)
	return ok, err
}

// Search runs a full-text search over the archive v may see. If it finds
// nothing and q.Trgm is set, a trigram (substring / typo tolerant) search
// over the short fields follows. All of it runs read-only with a 5 s
// statement timeout.
func (s *Store) Search(ctx context.Context, v Viewer, q SearchQuery) (SearchResult, error) {
	res := SearchResult{Mode: ModeFTS}
	q.Page = min(max(q.Page, 1), SearchMaxTotal/SearchPageSize)
	err := pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// JIT compilation costs ~100 ms per search and never pays off here.
		// Custom plans: after five runs of a cached statement Postgres may pick a
		// generic plan that cannot see the dates/words (seq scans, 0.2 s -> 1 s).
		if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true), set_config('jit', 'off', true),
			set_config('plan_cache_mode', 'force_custom_plan', true)`, searchTimeout); err != nil {
			return err
		}
		if err := runSearch(ctx, tx, v, q, ModeFTS, &res); err != nil || res.Total > 0 {
			return err
		}
		// Only plain-word queries fall back: phrases, OR and -exclusion are
		// explicit and would be ignored by the trigram match.
		if q.Trgm && prefixQuery(q.Text) != "" && len(trgmTerms(q.Text)) > 0 {
			res.Mode = ModeTrgm
			return runSearch(ctx, tx, v, q, ModeTrgm, &res)
		}
		return nil
	})
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "57014" { // query_canceled (statement_timeout)
		return res, ErrSearchTimeout
	}
	return res, err
}

// hlOptions is a constant (no user input), so it is inlined into the SQL.
const hlOptions = `'StartSel=` + HLStart + `, StopSel=` + HLStop + `, MaxWords=30, MinWords=12, MaxFragments=2, FragmentDelimiter=" … "'`

const hlAllOptions = `'StartSel=` + HLStart + `, StopSel=` + HLStop + `, HighlightAll=true'`

// snippetSQL shows texts of up to 30 words in full; longer ones get
// fragments with an ellipsis at every cut end (a fragment that starts or ends
// the document gets none). Fragments are joined by " … " (hlOptions).
func snippetSQL(tsq string) string {
	return `(SELECT CASE WHEN x.short THEN x.h
		ELSE CASE WHEN starts_with(s.t, regexp_replace(y.p, ' … .*$', '')) THEN '' ELSE '… ' END || x.h ||
			CASE WHEN right(s.t, length(regexp_replace(y.p, '^.* … ', ''))) = regexp_replace(y.p, '^.* … ', '') THEN '' ELSE ' …' END END
		FROM (SELECT btrim(` + snippetDoc + `) AS t) s,
		LATERAL (SELECT cardinality(regexp_split_to_array(s.t, '\s+')) <= 30 AS short) f,
		LATERAL (SELECT CASE WHEN f.short THEN ts_headline('archive_hl', s.t, ` + tsq + `, ` + hlAllOptions + `)
			ELSE ts_headline('archive_hl', s.t, ` + tsq + `, ` + hlOptions + `) END AS h, f.short) x,
		LATERAL (SELECT replace(replace(x.h, '` + HLStart + `', ''), '` + HLStop + `', '') AS p) y)`
}

// snippetDoc is the text snippets are taken from (original, unfolded).
const snippetDoc = `concat_ws(' · ', v.summary, v.location, v.fn, v.org, nullif(archive_join(v.emails), ''), v.description,
	nullif(archive_join(v.categories), ''))`

const trgmDoc = `v.trgm_doc` // stored archive_trgm_doc(...), migration 0013

// buildSearch returns the "hits" CTE (item, matched version, rank, fetch
// time) and the snippet expression for page rows. User input only ever
// travels as bind parameters; the SQL text is assembled from constants.
func buildSearch(v Viewer, q SearchQuery, mode string) (cte, snippet, title string, args []any) {
	args = []any{v.Admin, v.UserID}
	arg := func(x any) string { args = append(args, x); return "$" + strconv.Itoa(len(args)) }
	where := []string{visible}
	with := "WITH "
	rank, snippet, title := "0::real", "NULL::text", "NULL::text"
	switch text := strings.TrimSpace(q.Text); {
	case text == "":
	case mode == ModeTrgm:
		terms := trgmTerms(text)
		var cond []string
		for _, t := range terms {
			p := arg(t)
			cond = append(cond, fmt.Sprintf(`(%[1]s LIKE '%%' || lower(archive_fold(%[2]s)) || '%%' OR lower(archive_fold(%[2]s)) <%% %[1]s)`, trgmDoc, p))
		}
		// Candidates come from the trigram index alone (materialized): joined
		// with the other filters the planner walked all items instead.
		with = `WITH cand AS MATERIALIZED (SELECT v.id FROM item_versions v WHERE ` + strings.Join(cond, ` AND `) + `), `
		where = append(where, `v.id IN (SELECT id FROM cand)`)
		rank = fmt.Sprintf(`word_similarity(lower(archive_fold(%s)), %s)`, arg(strings.Join(terms, " ")), trgmDoc)
		snippet = `(SELECT CASE WHEN length(t) > 240 THEN left(t, 240) || ' …' ELSE t END FROM (SELECT ` + snippetDoc + ` AS t) d)`
	default:
		var tsq string
		if prefixQuery(text) != "" {
			// Each word is folded, then quoted: unaccent may turn a letter into
			// tsquery syntax (U+0149 "ŉ" folds to "'n").
			tsq = `to_tsquery('simple', (SELECT string_agg('''' || replace(replace(archive_fold(t), '\', '\\'), '''', '\''') || '''',
				' & ' ORDER BY o) FROM unnest(` + arg(strings.Fields(text)) + `::text[]) WITH ORDINALITY u(t, o)) || ':*')`
		} else {
			tsq = `websearch_to_tsquery('simple', archive_fold(` + arg(text) + `))`
		}
		where = append(where, `v.search @@ `+tsq)
		// ts_rank, not ts_rank_cd: cover density costs ~12x more per hit (1 s for 50k hits).
		rank = `ts_rank(v.search, ` + tsq + `)`
		snippet = snippetSQL(tsq)
		title = `ts_headline('archive_hl', coalesce(v.summary, v.fn, ''), ` + tsq + `, ` + hlAllOptions + `)`
	}
	if q.AccountID > 0 {
		where = append(where, `a.id = `+arg(q.AccountID))
	}
	if q.CollectionID > 0 {
		where = append(where, `c.id = `+arg(q.CollectionID))
	}
	if q.Kind != "" {
		where = append(where, `i.kind = `+arg(q.Kind))
	}
	if !q.IncludeDeleted {
		where = append(where, `i.deleted_at IS NULL`)
	}
	// Any occurrence (series expanded at extraction, see migration 0009)
	// overlapping [From, To); contacts have no dates and pass.
	// Current versions go through item_occ (migration 0012, hashed subplan).
	if q.From != nil || q.To != nil {
		rng := `tstzrange(` + arg(q.From) + `::timestamptz, ` + arg(q.To) + `::timestamptz, '[)')`
		if q.AllVersions {
			where = append(where, `(i.kind = 'contact' OR v.occ && `+rng+`)`)
		} else {
			where = append(where, `(i.kind = 'contact' OR i.id IN (SELECT o.item_id FROM item_occ o WHERE o.occ && `+rng+`))`)
		}
	}
	join, distinct, order := `v.id = i.current_version_id`, ``, ``
	if q.AllVersions {
		// Per item the best matching version (newest on ties).
		join, distinct, order = `v.item_id = i.id`, `DISTINCT ON (i.id) `, ` ORDER BY i.id, r DESC, v.version_no DESC`
	}
	cte = with + `hits AS (SELECT ` + distinct + `i.id AS item_id, v.id AS version_id, ` + rank + ` AS r, v.fetched_at AS f
		FROM items i JOIN collections c ON c.id = i.collection_id JOIN archive_accounts a ON a.id = c.account_id
		JOIN item_versions v ON ` + join + `
		WHERE ` + strings.Join(where, ` AND `) + order + `) `
	return cte, snippet, title, args
}

func runSearch(ctx context.Context, tx pgx.Tx, v Viewer, q SearchQuery, mode string, res *SearchResult) error {
	cte, snippet, title, args := buildSearch(v, q, mode)
	count := func() error {
		err := tx.QueryRow(ctx, cte+`SELECT count(*) FROM (SELECT 1 FROM hits LIMIT `+strconv.Itoa(SearchMaxTotal+1)+`) t`, args...).Scan(&res.Total)
		res.Capped = res.Total > SearchMaxTotal
		res.Total = min(res.Total, SearchMaxTotal)
		return err
	}
	// A text search ranks every hit anyway, so the page query also counts
	// them (window); without text the count can stop at 1001 rows and the
	// page walks the newest versions, so they stay separate.
	text := strings.TrimSpace(q.Text) != ""
	if !text {
		if err := count(); err != nil || res.Total == 0 {
			res.Hits = nil
			return err
		}
	}
	totalSQL := "0::bigint"
	if text {
		totalSQL = "count(*) OVER ()"
	} else if q.From != nil || q.To != nil {
		// The date filter matches all contacts (~15% of items); the planner then
		// hash-joins every version (seq scan of the largest table, 0.3-0.9 s)
		// instead of fetching the matching ones by key (0.1 s).
		if _, err := tx.Exec(ctx, `SELECT set_config('enable_hashjoin', 'off', true)`); err != nil {
			return err
		}
	}
	n := len(args)
	args = append(args, SearchPageSize, (q.Page-1)*SearchPageSize)
	// Snippets (ts_headline is expensive) are computed for the page rows only.
	rows, err := tx.Query(ctx, cte+`SELECT i.id, v.id, v.version_no, (SELECT max(x.version_no) FROM item_versions x WHERE x.item_id = i.id),
		i.current_version_id = v.id, i.kind, coalesce(v.summary, v.fn, ''), v.dtstart, v.due, coalesce(v.org, ''),
		coalesce(v.emails[1], ''), i.deleted_at, a.id, a.email, c.id, coalesce(nullif(c.display_name, ''), c.href),
		coalesce(`+snippet+`, ''), coalesce(`+title+`, '')
		, h.total
		FROM (SELECT *, `+totalSQL+` AS total FROM hits ORDER BY r DESC, f DESC, item_id DESC LIMIT $`+strconv.Itoa(n+1)+` OFFSET $`+strconv.Itoa(n+2)+`) h
		JOIN items i ON i.id = h.item_id JOIN item_versions v ON v.id = h.version_id
		JOIN collections c ON c.id = i.collection_id JOIN archive_accounts a ON a.id = c.account_id
		ORDER BY h.r DESC, h.f DESC, h.item_id DESC`, args...)
	if err != nil {
		return err
	}
	total := 0
	res.Hits, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (SearchHit, error) {
		var h SearchHit
		err := r.Scan(&h.ItemID, &h.VersionID, &h.VersionNo, &h.Versions, &h.Current, &h.Kind, &h.Title, &h.Start, &h.Due,
			&h.Org, &h.Email, &h.DeletedAt, &h.AccountID, &h.AccountEmail, &h.CollectionID, &h.CollectionName, &h.Snippet, &h.TitleHL, &total)
		return h, err
	})
	if err != nil || !text {
		return err
	}
	if len(res.Hits) == 0 && q.Page > 1 {
		return count() // page beyond the end: the window saw no rows
	}
	res.Total, res.Capped = min(total, SearchMaxTotal), total > SearchMaxTotal
	return nil
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// prefixQuery turns a query of plain words ("team besprech") into the
// to_tsquery input "team & besprech:*" (prefix match on the last word).
// Anything else (quotes, OR, -exclusion, punctuation) returns "" and goes
// through websearch_to_tsquery. Terms contain only letters and digits, so
// the result cannot carry tsquery operators from the user.
func prefixQuery(text string) string {
	terms := strings.Fields(text)
	if len(terms) == 0 {
		return ""
	}
	for _, t := range terms {
		if strings.IndexFunc(t, func(r rune) bool { return !isWordRune(r) }) >= 0 || t == "OR" {
			return ""
		}
	}
	return strings.Join(terms, " & ") + ":*"
}

// trgmTerms returns the words of a plain-word query (see prefixQuery) with
// at least 3 runes for the trigram fallback; shorter words carry too few
// trigrams to match meaningfully.
func trgmTerms(text string) []string {
	var out []string
	for _, t := range strings.Fields(text) {
		if utf8.RuneCountInString(t) >= 3 && len(out) < maxTrgmTerms {
			out = append(out, t)
		}
	}
	return out
}
