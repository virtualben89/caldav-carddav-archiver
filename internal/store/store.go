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

// ErrInvalid means a combination of values the store refuses (e.g. an
// app-password account without a secret).
var ErrInvalid = errors.New("invalid combination")

// Server is a source DAV server. Its API key and service secret are only
// available through APIKey / ServiceSecret.
type Server struct {
	ID              int64
	Kind            string
	Name            string
	BaseURL         string
	TLSSkipVerify   bool
	CAPEM           string
	APIURL          string // "" = derived from BaseURL
	ServiceUsername string // "" = no service account
	LastAPICheckAt  *time.Time
	LastAPIError    string
	CreatedAt       time.Time

	apiKeyEnc, serviceEnc     []byte
	apiKeyKeyID, serviceKeyID string
}

// HasAPIKey reports whether a provider API key is stored.
func (sv Server) HasAPIKey() bool { return sv.apiKeyEnc != nil }

// HasServiceAccount reports whether a service credential is stored.
func (sv Server) HasServiceAccount() bool { return sv.ServiceUsername != "" && sv.serviceEnc != nil }

// APIKey decrypts the provider API key ("" if none).
func (sv *Server) APIKey(box *secrets.Box) (string, error) {
	if sv.apiKeyEnc == nil {
		return "", nil
	}
	pt, err := box.Decrypt(sv.apiKeyEnc, sv.apiKeyKeyID, secrets.ServerAAD(sv.ID, "api_key"))
	if err != nil {
		return "", fmt.Errorf("server %d api key: %w", sv.ID, err)
	}
	return string(pt), nil
}

// ServiceSecret decrypts the service account secret.
func (sv *Server) ServiceSecret(box *secrets.Box) (string, error) {
	if sv.serviceEnc == nil {
		return "", fmt.Errorf("server %d has no service account", sv.ID)
	}
	pt, err := box.Decrypt(sv.serviceEnc, sv.serviceKeyID, secrets.ServerAAD(sv.ID, "service_secret"))
	if err != nil {
		return "", fmt.Errorf("server %d service secret: %w", sv.ID, err)
	}
	return string(pt), nil
}

// Account is an archived DAV account. The secret is only available through
// Secret, never as a plain field.
type Account struct {
	ID            int64
	ServerID      int64
	Email         string
	DisplayName   string
	AuthMode      string
	Username      string
	PrincipalURL  string
	SyncInterval  time.Duration // 0 = global default
	Enabled       bool
	LastSyncAt    *time.Time
	LastStatus    string
	LastError     string
	RemoteID      string // provider account id ("" = unknown)
	ImportSource  string // manual or provider
	Failures      int    // consecutive failed runs
	RetentionDays int    // 0 = global default

	RestoreMode     string // "" = no restore credential, app_password or service_account
	RestoreUsername string

	secretEnc, restoreEnc     []byte
	secretKeyID, restoreKeyID string
}

// RestoreSecret decrypts the restore (write) secret of an app_password restore credential.
func (a *Account) RestoreSecret(box *secrets.Box) (string, error) {
	if a.restoreEnc == nil {
		return "", fmt.Errorf("account %d has no restore secret", a.ID)
	}
	pt, err := box.Decrypt(a.restoreEnc, a.restoreKeyID, secrets.AccountAAD(a.ID, "restore_secret"))
	if err != nil {
		return "", fmt.Errorf("account %d restore secret: %w", a.ID, err)
	}
	return string(pt), nil
}

// UsesServerCredential reports whether the account logs in with the
// server's service account (service_account mode without own secret).
func (a *Account) UsesServerCredential() bool {
	return a.AuthMode == "service_account" && a.secretEnc == nil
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
		err := tx.QueryRow(ctx, `INSERT INTO source_servers (kind, name, base_url, tls_skip_verify, ca_pem, api_url)
			VALUES ($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,'')) RETURNING id`, sv.Kind, sv.Name, sv.BaseURL, sv.TLSSkipVerify, sv.CAPEM, sv.APIURL).Scan(&id)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "server.create", "server", fmt.Sprint(id),
			map[string]any{"name": sv.Name, "kind": sv.Kind, "base_url": sv.BaseURL, "api_url": sv.APIURL, "tls_skip_verify": sv.TLSSkipVerify})
	})
	return id, err
}

const serverCols = `id, kind, name, base_url, tls_skip_verify, coalesce(ca_pem,''), created_at, coalesce(api_url,''),
	coalesce(service_username,''), last_api_check_at, coalesce(last_api_error,''), api_key_enc, coalesce(api_key_key_id,''),
	service_secret_enc, coalesce(service_secret_key_id,'')`

func scanServer(row pgx.Row) (Server, error) {
	var sv Server
	err := row.Scan(&sv.ID, &sv.Kind, &sv.Name, &sv.BaseURL, &sv.TLSSkipVerify, &sv.CAPEM, &sv.CreatedAt, &sv.APIURL,
		&sv.ServiceUsername, &sv.LastAPICheckAt, &sv.LastAPIError, &sv.apiKeyEnc, &sv.apiKeyKeyID, &sv.serviceEnc, &sv.serviceKeyID)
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
//
// An empty secret is only allowed in service_account mode and means "use the
// server's service credential" (the server must have one; ErrInvalid
// otherwise). An address already archived on the server (case-insensitive)
// yields ErrConflict. New accounts are always enabled.
func (s *Store) CreateAccount(ctx context.Context, actor string, box *secrets.Box, a Account, secret string) (int64, error) {
	if a.ImportSource == "" {
		a.ImportSource = "manual"
	}
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if secret == "" {
			var svc bool
			err := tx.QueryRow(ctx, `SELECT service_username IS NOT NULL FROM source_servers WHERE id=$1 FOR SHARE`, a.ServerID).Scan(&svc)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if a.AuthMode != "service_account" || !svc {
				return ErrInvalid
			}
		}
		var dup bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM archive_accounts WHERE server_id=$1 AND lower(email)=lower($2))`,
			a.ServerID, a.Email).Scan(&dup); err != nil {
			return err
		}
		if dup {
			return ErrConflict
		}
		err := tx.QueryRow(ctx, `INSERT INTO archive_accounts
			(server_id, email, display_name, auth_mode, username, secret_enc, secret_key_id, principal_url, sync_interval,
			 remote_id, import_source)
			VALUES ($1,$2,$3,$4,$5,'\x','',NULLIF($6,''), CASE WHEN $7::bigint > 0 THEN make_interval(secs => $7::bigint) END,
			 NULLIF($8,''), $9)
			RETURNING id`,
			a.ServerID, a.Email, a.DisplayName, a.AuthMode, a.Username, a.PrincipalURL, int64(a.SyncInterval/time.Second),
			a.RemoteID, a.ImportSource).Scan(&id)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return mapCheck(err)
		}
		if secret == "" {
			_, err = tx.Exec(ctx, `UPDATE archive_accounts SET secret_enc=NULL WHERE id=$1`, id)
		} else {
			ct, keyID, eerr := box.Encrypt([]byte(secret), secrets.AccountAAD(id, "secret"))
			if eerr != nil {
				return eerr
			}
			_, err = tx.Exec(ctx, `UPDATE archive_accounts SET secret_enc=$2, secret_key_id=$3 WHERE id=$1`, id, ct, keyID)
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "account.create", "account", fmt.Sprint(id),
			map[string]any{"server_id": a.ServerID, "email": a.Email, "auth_mode": a.AuthMode, "username": a.Username,
				"server_credential": secret == "", "import_source": a.ImportSource, "remote_id": a.RemoteID})
	})
	return id, err
}

// mapCheck turns a CHECK violation into ErrInvalid.
func mapCheck(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23514" {
		return ErrInvalid
	}
	return err
}

const accountCols = `id, server_id, email, display_name, auth_mode, username, coalesce(principal_url,''),
	coalesce(extract(epoch FROM sync_interval)::bigint, 0), enabled, last_sync_at, coalesce(last_status,''),
	coalesce(last_error,''), coalesce(remote_id,''), import_source, consecutive_failures, coalesce(retention_days,0), secret_enc, secret_key_id,
	coalesce(restore_mode,''), coalesce(restore_username,''), restore_secret_enc, coalesce(restore_secret_key_id,'')`

func scanAccount(row pgx.Row) (Account, error) {
	var a Account
	var secs int64
	err := row.Scan(&a.ID, &a.ServerID, &a.Email, &a.DisplayName, &a.AuthMode, &a.Username, &a.PrincipalURL,
		&secs, &a.Enabled, &a.LastSyncAt, &a.LastStatus, &a.LastError, &a.RemoteID, &a.ImportSource, &a.Failures, &a.RetentionDays, &a.secretEnc, &a.secretKeyID,
		&a.RestoreMode, &a.RestoreUsername, &a.restoreEnc, &a.restoreKeyID)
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
	if a.secretEnc == nil {
		return "", fmt.Errorf("account %d has no own secret (uses the server's service account)", a.ID)
	}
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
			if enc != nil && keyID != box.CurrentKeyID() {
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
		if m, err = rotateServers(ctx, tx, box); err != nil {
			return err
		}
		n += m
		if m, err = rotateChannels(ctx, tx, box); err != nil {
			return err
		}
		n += m
		if _, err := EmitTx(ctx, tx, Event{Kind: EvKeyRotated, Severity: "info",
			Params: map[string]any{"secrets": n, "key_id": box.CurrentKeyID()}}); err != nil {
			return err
		}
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

// rotateServers re-encrypts server API keys and service secrets
// (AAD "source_servers:<id>:api_key|service_secret").
func rotateServers(ctx context.Context, tx pgx.Tx, box *secrets.Box) (int, error) {
	type row struct {
		id     int64
		column string
		enc    []byte
		keyID  string
	}
	rows, err := tx.Query(ctx, `SELECT id, api_key_enc, coalesce(api_key_key_id,''), service_secret_enc, coalesce(service_secret_key_id,'')
		FROM source_servers ORDER BY id FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	var todo []row
	for rows.Next() {
		var id int64
		var a, sv []byte
		var ak, sk string
		if err := rows.Scan(&id, &a, &ak, &sv, &sk); err != nil {
			rows.Close()
			return 0, err
		}
		if a != nil && ak != box.CurrentKeyID() {
			todo = append(todo, row{id, "api_key", a, ak})
		}
		if sv != nil && sk != box.CurrentKeyID() {
			todo = append(todo, row{id, "service_secret", sv, sk})
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, x := range todo {
		aad := secrets.ServerAAD(x.id, x.column)
		pt, err := box.Decrypt(x.enc, x.keyID, aad)
		if err != nil {
			return 0, fmt.Errorf("server %d %s: %w", x.id, x.column, err)
		}
		ct, keyID, err := box.Encrypt(pt, aad)
		if err != nil {
			return 0, err
		}
		// column is one of two constants above, never user input.
		q := fmt.Sprintf(`UPDATE source_servers SET %[1]s_enc=$2, %[1]s_key_id=$3, updated_at=now() WHERE id=$1`, x.column)
		if _, err := tx.Exec(ctx, q, x.id, ct, keyID); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// UpdateServer changes a server's editable fields (kind, name, URLs, TLS options).
func (s *Store) UpdateServer(ctx context.Context, actor string, sv Server) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE source_servers SET kind=$2, name=$3, base_url=$4, tls_skip_verify=$5,
			ca_pem=NULLIF($6,''), api_url=NULLIF($7,''), updated_at=now() WHERE id=$1`,
			sv.ID, sv.Kind, sv.Name, sv.BaseURL, sv.TLSSkipVerify, sv.CAPEM, sv.APIURL)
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
			map[string]any{"name": sv.Name, "kind": sv.Kind, "base_url": sv.BaseURL, "api_url": sv.APIURL, "tls_skip_verify": sv.TLSSkipVerify, "ca": sv.CAPEM != ""})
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
			return mapCheck(err) // e.g. app_password without own secret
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
