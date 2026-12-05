// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// AuditEntry is one audit log row.
type AuditEntry struct {
	ID         int64
	TS         time.Time
	Actor      string
	Action     string
	TargetType string
	TargetID   string
	Details    json.RawMessage
}

// AuditFilter selects audit entries. Empty fields do not filter.
type AuditFilter struct {
	Actor      string // substring, case-insensitive
	Action     string // exact, or prefix when ending in "."
	TargetType string
	TargetID   string
	From, To   *time.Time // [From, To)
	Text       string     // substring of actor, action, target or the details JSON
	Before     int64      // keyset: only ids < Before (0 = newest)
}

func (f AuditFilter) where() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	if f.Actor != "" {
		add(`actor ILIKE ?`, likePattern(f.Actor))
	}
	switch {
	case strings.HasSuffix(f.Action, "."):
		add(`starts_with(action, ?)`, f.Action)
	case f.Action != "":
		add(`action = ?`, f.Action)
	}
	if f.TargetType != "" {
		add(`target_type = ?`, f.TargetType)
	}
	if f.TargetID != "" {
		add(`target_id = ?`, f.TargetID)
	}
	if f.From != nil {
		add(`ts >= ?`, *f.From)
	}
	if f.To != nil {
		add(`ts < ?`, *f.To)
	}
	if f.Text != "" {
		add(`(actor || ' ' || action || ' ' || target_type || ' ' || target_id || ' ' || details::text) ILIKE ?`, likePattern(f.Text))
	}
	if f.Before > 0 {
		add(`id < ?`, f.Before)
	}
	if len(conds) == 0 {
		return "", nil
	}
	// Only the constant fragments above are concatenated; values are bind parameters.
	return " WHERE " + strings.Join(conds, " AND "), args
}

func scanAudit(r pgx.CollectableRow) (AuditEntry, error) {
	var e AuditEntry
	return e, r.Scan(&e.ID, &e.TS, &e.Actor, &e.Action, &e.TargetType, &e.TargetID, &e.Details)
}

const auditCols = `SELECT id, ts, actor, action, target_type, target_id, details FROM audit_log`

// AuditPage returns up to limit entries (newest first) and whether more exist.
func (s *Store) AuditPage(ctx context.Context, f AuditFilter, limit int) ([]AuditEntry, bool, error) {
	where, args := f.where()
	rows, err := s.Pool.Query(ctx, auditCols+where+fmt.Sprintf(` ORDER BY id DESC LIMIT %d`, limit+1), args...)
	if err != nil {
		return nil, false, err
	}
	out, err := pgx.CollectRows(rows, scanAudit)
	if err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// AuditEach streams all matching entries (newest first) to fn.
func (s *Store) AuditEach(ctx context.Context, f AuditFilter, fn func(AuditEntry) error) error {
	where, args := f.where()
	rows, err := s.Pool.Query(ctx, auditCols+where+` ORDER BY id DESC`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

// AuditActions lists the distinct actions present (for the filter select).
func (s *Store) AuditActions(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT DISTINCT action FROM audit_log ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SecurityActions are the events a user sees about their own account.
var SecurityActions = []string{"login.success", "login.failure", "logout", "user.2fa_enroll", "user.2fa_disable", "user.2fa_reset",
	"user.recovery_code_used", "user.recovery_regenerate", "user.password_change", "user.password_reset", "session.revoke"}

// SecurityEvents returns a user's latest own security events.
func (s *Store) SecurityEvents(ctx context.Context, userID int64, limit int) ([]AuditEntry, error) {
	rows, err := s.Pool.Query(ctx, auditCols+` WHERE target_type = 'user' AND target_id = $1 AND action = ANY($2)
		ORDER BY id DESC LIMIT $3`, fmt.Sprint(userID), SecurityActions, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanAudit)
}

// DeleteOldAudit removes audit entries older than days and records that
// (with the count) as a new entry.
func (s *Store) DeleteOldAudit(ctx context.Context, actor string, days int) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM audit_log WHERE ts < now() - make_interval(days => $1)`, days)
		if err != nil {
			return err
		}
		if n = tag.RowsAffected(); n == 0 {
			return nil
		}
		return Audit(ctx, tx, actor, "audit.retention", "", "", map[string]any{"days": days, "deleted": n})
	})
	return n, err
}
