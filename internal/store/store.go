// SPDX-License-Identifier: AGPL-3.0-only

// Package store holds all SQL for servers, archive accounts, the versioned
// archive, sync runs and the audit log. Nothing here ever hard-deletes
// archive data.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// DBTX is satisfied by *pgxpool.Pool, *pgxpool.Conn and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store wraps the pool.
type Store struct {
	Pool *pgxpool.Pool
}

// Server is a source DAV server.
type Server struct {
	ID            int64
	Kind          string
	Name          string
	BaseURL       string
	TLSSkipVerify bool
	CAPEM         string
	CreatedAt     time.Time
}

// Account is an archived DAV account. The secret is only available through
// Secret, never as a plain field.
type Account struct {
	ID           int64
	ServerID     int64
	Email        string
	DisplayName  string
	AuthMode     string
	Username     string
	PrincipalURL string
	SyncInterval time.Duration // 0 = global default
	Enabled      bool
	LastSyncAt   *time.Time
	LastStatus   string
	LastError    string

	secretEnc   []byte
	secretKeyID string
}

// Audit writes an audit log entry. details must not contain secrets.
func Audit(ctx context.Context, q DBTX, actor, action, targetType, targetID string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	b, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO audit_log (actor, action, target_type, target_id, details) VALUES ($1,$2,$3,$4,$5)`,
		actor, action, targetType, targetID, b)
	return err
}

// CreateServer inserts a server and audits it.
func (s *Store) CreateServer(ctx context.Context, actor string, sv Server) (int64, error) {
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO source_servers (kind, name, base_url, tls_skip_verify, ca_pem)
			VALUES ($1,$2,$3,$4,NULLIF($5,'')) RETURNING id`, sv.Kind, sv.Name, sv.BaseURL, sv.TLSSkipVerify, sv.CAPEM).Scan(&id)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "server.create", "server", fmt.Sprint(id),
			map[string]any{"name": sv.Name, "kind": sv.Kind, "base_url": sv.BaseURL, "tls_skip_verify": sv.TLSSkipVerify})
	})
	return id, err
}

const serverCols = `id, kind, name, base_url, tls_skip_verify, coalesce(ca_pem,''), created_at`

func scanServer(row pgx.Row) (Server, error) {
	var sv Server
	err := row.Scan(&sv.ID, &sv.Kind, &sv.Name, &sv.BaseURL, &sv.TLSSkipVerify, &sv.CAPEM, &sv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return sv, ErrNotFound
	}
	return sv, err
}

// GetServer loads one server.
func (s *Store) GetServer(ctx context.Context, id int64) (Server, error) {
	return scanServer(s.Pool.QueryRow(ctx, `SELECT `+serverCols+` FROM source_servers WHERE id=$1`, id))
}

// ListServers returns all servers ordered by id.
func (s *Store) ListServers(ctx context.Context) ([]Server, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+serverCols+` FROM source_servers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Server, error) { return scanServer(r) })
}

// CreateAccount inserts an account with its secret encrypted under AAD
// "archive_accounts:<id>:secret". The id is only known after the INSERT, so
// the row is inserted with a placeholder and updated in the same transaction.
func (s *Store) CreateAccount(ctx context.Context, actor string, box *secrets.Box, a Account, secret string) (int64, error) {
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO archive_accounts
			(server_id, email, display_name, auth_mode, username, secret_enc, secret_key_id, principal_url, sync_interval)
			VALUES ($1,$2,$3,$4,$5,'\x','',NULLIF($6,''), CASE WHEN $7::bigint > 0 THEN make_interval(secs => $7::bigint) END)
			RETURNING id`,
			a.ServerID, a.Email, a.DisplayName, a.AuthMode, a.Username, a.PrincipalURL, int64(a.SyncInterval/time.Second)).Scan(&id)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		ct, keyID, err := box.Encrypt([]byte(secret), secrets.AccountAAD(id, "secret"))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE archive_accounts SET secret_enc=$2, secret_key_id=$3 WHERE id=$1`, id, ct, keyID); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "account.create", "account", fmt.Sprint(id),
			map[string]any{"server_id": a.ServerID, "email": a.Email, "auth_mode": a.AuthMode, "username": a.Username})
	})
	return id, err
}

const accountCols = `id, server_id, email, display_name, auth_mode, username, coalesce(principal_url,''),
	coalesce(extract(epoch FROM sync_interval)::bigint, 0), enabled, last_sync_at, coalesce(last_status,''),
	coalesce(last_error,''), secret_enc, secret_key_id`

func scanAccount(row pgx.Row) (Account, error) {
	var a Account
	var secs int64
	err := row.Scan(&a.ID, &a.ServerID, &a.Email, &a.DisplayName, &a.AuthMode, &a.Username, &a.PrincipalURL,
		&secs, &a.Enabled, &a.LastSyncAt, &a.LastStatus, &a.LastError, &a.secretEnc, &a.secretKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	a.SyncInterval = time.Duration(secs) * time.Second
	return a, err
}

// GetAccount loads one account.
func (s *Store) GetAccount(ctx context.Context, id int64) (Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, `SELECT `+accountCols+` FROM archive_accounts WHERE id=$1`, id))
}

// ListAccounts returns all accounts ordered by id.
func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+accountCols+` FROM archive_accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Account, error) { return scanAccount(r) })
}

// Secret decrypts the account's DAV secret.
func (a *Account) Secret(box *secrets.Box) (string, error) {
	pt, err := box.Decrypt(a.secretEnc, a.secretKeyID, secrets.AccountAAD(a.ID, "secret"))
	if err != nil {
		return "", fmt.Errorf("account %d: %w", a.ID, err)
	}
	return string(pt), nil
}

// SetAccountEnabled enables or disables an account and audits it.
func (s *Store) SetAccountEnabled(ctx context.Context, actor string, id int64, enabled bool) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE archive_accounts SET enabled=$2, updated_at=now() WHERE id=$1`, id, enabled)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		action := "account.disable"
		if enabled {
			action = "account.enable"
		}
		return Audit(ctx, tx, actor, action, "account", fmt.Sprint(id), nil)
	})
}

// DueAccounts returns enabled accounts whose interval (own or def) has
// elapsed since the last sync, oldest first.
func (s *Store) DueAccounts(ctx context.Context, def time.Duration) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id FROM archive_accounts
		WHERE enabled AND (last_sync_at IS NULL OR
			last_sync_at + coalesce(sync_interval, make_interval(secs => $1::bigint)) <= now())
		ORDER BY last_sync_at NULLS FIRST, id`, int64(def/time.Second))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// RotateSecrets re-encrypts every account secret (and restore secret) not
// yet under box's current key, in one transaction. Returns the count.
func (s *Store) RotateSecrets(ctx context.Context, actor string, box *secrets.Box) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		type row struct {
			id     int64
			column string
			enc    []byte
			keyID  string
		}
		rows, err := tx.Query(ctx, `SELECT id, secret_enc, secret_key_id, restore_secret_enc, coalesce(restore_secret_key_id,'')
			FROM archive_accounts ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		var todo []row
		for rows.Next() {
			var id int64
			var enc, renc []byte
			var keyID, rkeyID string
			if err := rows.Scan(&id, &enc, &keyID, &renc, &rkeyID); err != nil {
				rows.Close()
				return err
			}
			if keyID != box.CurrentKeyID() {
				todo = append(todo, row{id, "secret", enc, keyID})
			}
			if renc != nil && rkeyID != box.CurrentKeyID() {
				todo = append(todo, row{id, "restore_secret", renc, rkeyID})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range todo {
			aad := secrets.AccountAAD(x.id, x.column)
			pt, err := box.Decrypt(x.enc, x.keyID, aad)
			if err != nil {
				return fmt.Errorf("account %d %s: %w", x.id, x.column, err)
			}
			ct, keyID, err := box.Encrypt(pt, aad)
			if err != nil {
				return err
			}
			// column is one of two constants above, never user input.
			q := fmt.Sprintf(`UPDATE archive_accounts SET %[1]s_enc=$2, %[1]s_key_id=$3, updated_at=now() WHERE id=$1`, x.column)
			if _, err := tx.Exec(ctx, q, x.id, ct, keyID); err != nil {
				return err
			}
			n++
		}
		m, err := rotateTOTP(ctx, tx, box)
		if err != nil {
			return err
		}
		n += m
		return Audit(ctx, tx, actor, "key.rotate", "", "", map[string]any{"secrets": n, "key_id": box.CurrentKeyID()})
	})
	return n, err
}

// rotateTOTP re-encrypts users' TOTP secrets (AAD "users:<id>:totp").
func rotateTOTP(ctx context.Context, tx pgx.Tx, box *secrets.Box) (int, error) {
	type row struct {
		id    int64
		enc   []byte
		keyID string
	}
	rows, err := tx.Query(ctx, `SELECT id, totp_secret_enc, totp_key_id FROM users
		WHERE totp_secret_enc IS NOT NULL AND totp_key_id <> $1 ORDER BY id FOR UPDATE`, box.CurrentKeyID())
	if err != nil {
		return 0, err
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.enc, &x.keyID)
	})
	if err != nil {
		return 0, err
	}
	for _, x := range todo {
		aad := secrets.UserAAD(x.id, "totp")
		pt, err := box.Decrypt(x.enc, x.keyID, aad)
		if err != nil {
			return 0, fmt.Errorf("user %d totp: %w", x.id, err)
		}
		ct, keyID, err := box.Encrypt(pt, aad)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET totp_secret_enc=$2, totp_key_id=$3 WHERE id=$1`, x.id, ct, keyID); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// UpdateServer changes a server's editable fields (kind, name, URL, TLS options).
func (s *Store) UpdateServer(ctx context.Context, actor string, sv Server) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE source_servers SET kind=$2, name=$3, base_url=$4, tls_skip_verify=$5,
			ca_pem=NULLIF($6,''), updated_at=now() WHERE id=$1`, sv.ID, sv.Kind, sv.Name, sv.BaseURL, sv.TLSSkipVerify, sv.CAPEM)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "server.update", "server", fmt.Sprint(sv.ID),
			map[string]any{"name": sv.Name, "kind": sv.Kind, "base_url": sv.BaseURL, "tls_skip_verify": sv.TLSSkipVerify, "ca": sv.CAPEM != ""})
	})
}

// DeleteServer removes a server that has no accounts (ErrInUse otherwise).
func (s *Store) DeleteServer(ctx context.Context, actor string, id int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM archive_accounts WHERE server_id=$1`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrInUse
		}
		var name string
		err := tx.QueryRow(ctx, `DELETE FROM source_servers WHERE id=$1 RETURNING name`, id).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "server.delete", "server", fmt.Sprint(id), map[string]any{"name": name})
	})
}

// UpdateAccount changes an account's editable fields (not server or secret).
func (s *Store) UpdateAccount(ctx context.Context, actor string, a Account) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE archive_accounts SET email=$2, display_name=$3, auth_mode=$4, username=$5,
			principal_url=NULLIF($6,''), sync_interval=CASE WHEN $7::bigint > 0 THEN make_interval(secs => $7::bigint) END,
			updated_at=now() WHERE id=$1`,
			a.ID, a.Email, a.DisplayName, a.AuthMode, a.Username, a.PrincipalURL, int64(a.SyncInterval/time.Second))
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "account.update", "account", fmt.Sprint(a.ID), map[string]any{
			"email": a.Email, "auth_mode": a.AuthMode, "username": a.Username, "principal_url": a.PrincipalURL,
			"sync_interval": a.SyncInterval.String()})
	})
}

// SetAccountSecret replaces an account's DAV secret.
func (s *Store) SetAccountSecret(ctx context.Context, actor string, box *secrets.Box, id int64, secret string) error {
	ct, keyID, err := box.Encrypt([]byte(secret), secrets.AccountAAD(id, "secret"))
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE archive_accounts SET secret_enc=$2, secret_key_id=$3, updated_at=now() WHERE id=$1`, id, ct, keyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "account.secret_replace", "account", fmt.Sprint(id), nil)
	})
}
