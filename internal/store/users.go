// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

// Errors for user management.
var (
	ErrConflict  = errors.New("already exists")
	ErrLastAdmin = errors.New("the last active admin cannot be removed, demoted or disabled")
	ErrInUse     = errors.New("still in use")
)

// Roles.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

var usernameRE = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)

// ValidUsername mirrors the users.username CHECK constraint.
func ValidUsername(s string) bool { return usernameRE.MatchString(s) }

// User is a web UI account. The TOTP secret is only available via TOTPSecret.
type User struct {
	ID                 int64
	Username           string
	Email              string
	DisplayName        string
	Role               string
	PasswordHash       string
	MustChangePassword bool
	Disabled           bool
	Language           string // "" = browser preference
	TOTPEnabled        bool
	TOTPPending        bool // secret stored, enrollment not confirmed
	TOTPLastStep       int64
	FailedLogins       int
	LockedUntil        *time.Time
	PasswordChangedAt  time.Time
	CreatedAt          time.Time
	LastLoginAt        *time.Time

	totpEnc   []byte
	totpKeyID string
}

// IsAdmin reports the admin role.
func (u User) IsAdmin() bool { return u.Role == RoleAdmin }

// Name is the display name, falling back to the username.
func (u User) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// Actor is the audit log actor string for this user.
func (u User) Actor() string { return fmt.Sprintf("user:%d:%s", u.ID, u.Username) }

const userCols = `id, username, coalesce(email,''), display_name, role, password_hash, password_must_change, disabled,
	coalesce(language,''), totp_enabled, totp_secret_enc, coalesce(totp_key_id,''), coalesce(totp_last_step,0),
	failed_logins, locked_until, password_changed_at, created_at, last_login_at`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Role, &u.PasswordHash, &u.MustChangePassword,
		&u.Disabled, &u.Language, &u.TOTPEnabled, &u.totpEnc, &u.totpKeyID, &u.TOTPLastStep, &u.FailedLogins,
		&u.LockedUntil, &u.PasswordChangedAt, &u.CreatedAt, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	u.TOTPPending = !u.TOTPEnabled && u.totpEnc != nil
	return u, err
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// CreateUser inserts a user (PasswordHash must be set) and audits it.
func (s *Store) CreateUser(ctx context.Context, actor string, u User) (int64, error) {
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO users (username, email, display_name, role, password_hash, password_must_change, language)
			VALUES ($1, NULLIF($2,''), $3, $4, $5, $6, NULLIF($7,'')) RETURNING id`,
			u.Username, u.Email, u.DisplayName, u.Role, u.PasswordHash, u.MustChangePassword, u.Language).Scan(&id)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if u.Role == RoleAdmin {
			if err := emitAdmin(ctx, tx, actor, id, u.Username); err != nil {
				return err
			}
		}
		return Audit(ctx, tx, actor, "user.create", "user", fmt.Sprint(id), map[string]any{"username": u.Username, "role": u.Role})
	})
	return id, err
}

// GetUser loads a user by id.
func (s *Store) GetUser(ctx context.Context, id int64) (User, error) {
	return scanUser(s.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

// GetUserByUsername loads a user by case-insensitive username.
func (s *Store) GetUserByUsername(ctx context.Context, username string) (User, error) {
	return scanUser(s.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE lower(username)=lower($1)`, username))
}

// ListUsers returns all users ordered by username.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY lower(username)`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) { return scanUser(r) })
}

// guardLastAdmin fails with ErrLastAdmin if id is the only active admin.
// It locks all active admin rows, so concurrent demotions serialize.
func guardLastAdmin(ctx context.Context, tx pgx.Tx, id int64) error {
	rows, err := tx.Query(ctx, `SELECT id FROM users WHERE role='admin' AND NOT disabled ORDER BY id FOR UPDATE`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	if len(ids) == 1 && ids[0] == id {
		return ErrLastAdmin
	}
	return nil
}

// UpdateUser changes email, display name, role and language.
func (s *Store) UpdateUser(ctx context.Context, actor string, u User) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if u.Role != RoleAdmin {
			if err := guardLastAdmin(ctx, tx, u.ID); err != nil {
				return err
			}
		}
		var oldRole, username string
		err := tx.QueryRow(ctx, `SELECT role, username FROM users WHERE id=$1 FOR UPDATE`, u.ID).Scan(&oldRole, &username)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET email=NULLIF($2,''), display_name=$3, role=$4, language=NULLIF($5,''),
			updated_at=now() WHERE id=$1`, u.ID, u.Email, u.DisplayName, u.Role, u.Language); err != nil {
			return err
		}
		if oldRole != RoleAdmin && u.Role == RoleAdmin {
			if err := emitAdmin(ctx, tx, actor, u.ID, username); err != nil {
				return err
			}
		}
		return Audit(ctx, tx, actor, "user.update", "user", fmt.Sprint(u.ID),
			map[string]any{"email": u.Email, "display_name": u.DisplayName, "role": u.Role, "language": u.Language})
	})
}

// emitAdmin notifies that a user became admin (created or promoted).
func emitAdmin(ctx context.Context, tx pgx.Tx, actor string, id int64, username string) error {
	_, err := EmitTx(ctx, tx, Event{Kind: EvAdminCreated, Severity: "warning",
		Params: map[string]any{"user_id": id, "username": username, "actor": actor}})
	return err
}

// SetLanguage changes only the language preference ("" = browser).
func (s *Store) SetLanguage(ctx context.Context, actor string, id int64, lang string) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET language=NULLIF($2,''), updated_at=now() WHERE id=$1`, id, lang); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "user.language", "user", fmt.Sprint(id), map[string]any{"language": lang})
	})
}

// SetPassword stores a new hash and revokes all of the user's sessions except
// keepSession (nil revokes all). action is the audit action.
func (s *Store) SetPassword(ctx context.Context, actor, action string, id int64, hash string, mustChange bool, keepSession []byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2, password_must_change=$3, password_changed_at=now(),
			failed_logins=0, locked_until=NULL, updated_at=now() WHERE id=$1`, id, hash, mustChange)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND ($2::bytea IS NULL OR id<>$2)`, id, keepSession); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, action, "user", fmt.Sprint(id), map[string]any{"must_change": mustChange})
	})
}

// UpdatePasswordHash replaces the hash after a parameter upgrade (same password).
func (s *Store) UpdatePasswordHash(ctx context.Context, id int64, hash string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE users SET password_hash=$2 WHERE id=$1`, id, hash)
	return err
}

// SetUserDisabled disables (revoking all sessions) or enables a user.
func (s *Store) SetUserDisabled(ctx context.Context, actor string, id int64, disabled bool) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if disabled {
			if err := guardLastAdmin(ctx, tx, id); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE users SET disabled=$2, failed_logins=0, locked_until=NULL, updated_at=now() WHERE id=$1`, id, disabled)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		action := "user.enable"
		if disabled {
			action = "user.disable"
			if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, id); err != nil {
				return err
			}
		}
		return Audit(ctx, tx, actor, action, "user", fmt.Sprint(id), nil)
	})
}

// DeleteUser removes a web user (sessions, codes, assignments cascade).
// Archive data is not affected.
func (s *Store) DeleteUser(ctx context.Context, actor string, id int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := guardLastAdmin(ctx, tx, id); err != nil {
			return err
		}
		var username string
		err := tx.QueryRow(ctx, `DELETE FROM users WHERE id=$1 RETURNING username`, id).Scan(&username)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "user.delete", "user", fmt.Sprint(id), map[string]any{"username": username})
	})
}

// RecordLoginFailure counts a failed login; at maxFails the account is
// locked for lockFor and the counter restarts. Returns whether it is locked now.
func (s *Store) RecordLoginFailure(ctx context.Context, id int64, maxFails int, lockFor time.Duration) (bool, error) {
	var locked bool
	err := s.Pool.QueryRow(ctx, `UPDATE users SET
			locked_until = CASE WHEN failed_logins + 1 >= $2 THEN now() + make_interval(secs => $3::bigint) ELSE locked_until END,
			failed_logins = CASE WHEN failed_logins + 1 >= $2 THEN 0 ELSE failed_logins + 1 END
		WHERE id=$1 RETURNING coalesce(locked_until > now(), false)`, id, maxFails, int64(lockFor/time.Second)).Scan(&locked)
	return locked, err
}

// RecordLogin resets the failure counter and sets last_login_at.
func (s *Store) RecordLogin(ctx context.Context, id int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE users SET failed_logins=0, locked_until=NULL, last_login_at=now() WHERE id=$1`, id)
	return err
}

// --- TOTP and recovery codes ---

// TOTPSecret decrypts the user's (pending or enabled) TOTP secret.
func (u *User) TOTPSecret(box *secrets.Box) ([]byte, error) {
	if u.totpEnc == nil {
		return nil, ErrNotFound
	}
	return box.Decrypt(u.totpEnc, u.totpKeyID, secrets.UserAAD(u.ID, "totp"))
}

// SetPendingTOTP stores a new, not yet confirmed TOTP secret. It never
// replaces an enabled secret.
func (s *Store) SetPendingTOTP(ctx context.Context, box *secrets.Box, id int64, secret []byte) error {
	ct, keyID, err := box.Encrypt(secret, secrets.UserAAD(id, "totp"))
	if err != nil {
		return err
	}
	tag, err := s.Pool.Exec(ctx, `UPDATE users SET totp_secret_enc=$2, totp_key_id=$3, totp_last_step=NULL
		WHERE id=$1 AND NOT totp_enabled`, id, ct, keyID)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrConflict
	}
	return err
}

func replaceCodes(ctx context.Context, tx pgx.Tx, id int64, hashes [][]byte) error {
	if _, err := tx.Exec(ctx, `DELETE FROM recovery_codes WHERE user_id=$1`, id); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := tx.Exec(ctx, `INSERT INTO recovery_codes (user_id, code_hash) VALUES ($1,$2)`, id, h); err != nil {
			return err
		}
	}
	return nil
}

// EnableTOTP confirms the pending secret (step = the verified code's step)
// and stores the recovery code hashes.
func (s *Store) EnableTOTP(ctx context.Context, actor string, id, step int64, codeHashes [][]byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET totp_enabled=true, totp_last_step=$2, updated_at=now()
			WHERE id=$1 AND NOT totp_enabled AND totp_secret_enc IS NOT NULL`, id, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrConflict
		}
		if err := replaceCodes(ctx, tx, id, codeHashes); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "user.2fa_enroll", "user", fmt.Sprint(id), nil)
	})
}

// DisableTOTP removes the secret and all recovery codes. action is
// "user.2fa_disable" (own) or "user.2fa_reset" (admin/CLI).
func (s *Store) DisableTOTP(ctx context.Context, actor, action string, id int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET totp_enabled=false, totp_secret_enc=NULL, totp_key_id=NULL,
			totp_last_step=NULL, updated_at=now() WHERE id=$1`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM recovery_codes WHERE user_id=$1`, id); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, action, "user", fmt.Sprint(id), nil)
	})
}

// UseTOTPStep atomically records step as used. False means the step (or a
// later one) was already used: a replay.
func (s *Store) UseTOTPStep(ctx context.Context, id, step int64) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE users SET totp_last_step=$2
		WHERE id=$1 AND totp_enabled AND (totp_last_step IS NULL OR totp_last_step < $2)`, id, step)
	return err == nil && tag.RowsAffected() == 1, err
}

// ReplaceRecoveryCodes regenerates the recovery codes (hashes only).
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, actor string, id int64, hashes [][]byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if err := replaceCodes(ctx, tx, id, hashes); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "user.recovery_regenerate", "user", fmt.Sprint(id), nil)
	})
}

// UseRecoveryCode consumes an unused code; false if none matched.
func (s *Store) UseRecoveryCode(ctx context.Context, actor string, id int64, hash []byte) (bool, error) {
	ok := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE recovery_codes SET used_at=now() WHERE user_id=$1 AND code_hash=$2 AND used_at IS NULL`, id, hash)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		ok = true
		var left int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM recovery_codes WHERE user_id=$1 AND used_at IS NULL`, id).Scan(&left); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "user.recovery_code_used", "user", fmt.Sprint(id), map[string]any{"remaining": left})
	})
	return ok, err
}

// RecoveryCodesLeft counts unused recovery codes.
func (s *Store) RecoveryCodesLeft(ctx context.Context, id int64) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM recovery_codes WHERE user_id=$1 AND used_at IS NULL`, id).Scan(&n)
	return n, err
}

// --- sessions ---

// Session states.
const (
	SessionPending2FA = "pending_2fa"
	SessionActive     = "active"
)

// Session is a server-side login session. ID is SHA-256 of the cookie token.
type Session struct {
	ID         []byte
	UserID     int64
	State      string
	CSRF       string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
	IP         string
	UserAgent  string
}

// CreateSession inserts a session.
func (s *Store) CreateSession(ctx context.Context, x Session) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO sessions (id, user_id, state, csrf_token, expires_at, ip, user_agent)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, x.ID, x.UserID, x.State, x.CSRF, x.ExpiresAt, x.IP, x.UserAgent)
	return err
}

const sessionCols = `s.id, s.user_id, s.state, s.csrf_token, s.created_at, s.last_seen_at, s.expires_at, s.ip, s.user_agent`

func scanSession(dst *Session) []any {
	return []any{&dst.ID, &dst.UserID, &dst.State, &dst.CSRF, &dst.CreatedAt, &dst.LastSeenAt, &dst.ExpiresAt, &dst.IP, &dst.UserAgent}
}

// SessionWithUser loads a session and its user.
func (s *Store) SessionWithUser(ctx context.Context, id []byte) (Session, User, error) {
	var x Session
	var u User
	row := s.Pool.QueryRow(ctx, `SELECT `+sessionCols+` FROM sessions s WHERE s.id=$1`, id)
	if err := row.Scan(scanSession(&x)...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrNotFound
		}
		return x, u, err
	}
	u, err := s.GetUser(ctx, x.UserID)
	return x, u, err
}

// TouchSession updates last_seen_at.
func (s *Store) TouchSession(ctx context.Context, id []byte) error {
	_, err := s.Pool.Exec(ctx, `UPDATE sessions SET last_seen_at=now() WHERE id=$1`, id)
	return err
}

// DeleteSession removes a session (logout).
func (s *Store) DeleteSession(ctx context.Context, id []byte) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE id=$1`, id)
	return err
}

// ListSessions returns a user's sessions, newest first.
func (s *Store) ListSessions(ctx context.Context, userID int64) ([]Session, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+sessionCols+` FROM sessions s WHERE s.user_id=$1 ORDER BY s.last_seen_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) {
		var x Session
		return x, r.Scan(scanSession(&x)...)
	})
}

// DeleteUserSession revokes one of userID's own sessions; it cannot touch
// other users' sessions.
func (s *Store) DeleteUserSession(ctx context.Context, actor string, userID int64, id []byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND id=$2`, userID, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "session.revoke", "user", fmt.Sprint(userID), nil)
	})
}

// RevokeSessions deletes all sessions of a user except keep (may be nil).
func (s *Store) RevokeSessions(ctx context.Context, userID int64, keep []byte) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND ($2::bytea IS NULL OR id<>$2)`, userID, keep)
	return err
}

// DeleteExpiredSessions removes sessions past their absolute or idle limit.
func (s *Store) DeleteExpiredSessions(ctx context.Context, idle time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now() OR last_seen_at <= now() - make_interval(secs => $1::bigint)`,
		int64(idle/time.Second))
	return tag.RowsAffected(), err
}

// --- account assignments ---

// AccountUserIDs returns the users assigned to an account.
func (s *Store) AccountUserIDs(ctx context.Context, accountID int64) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT user_id FROM user_account_access WHERE account_id=$1 ORDER BY user_id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// UserAccountIDs returns the accounts assigned to a user.
func (s *Store) UserAccountIDs(ctx context.Context, userID int64) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT account_id FROM user_account_access WHERE user_id=$1 ORDER BY account_id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// SetAccountUsers replaces the users assigned to an account.
func (s *Store) SetAccountUsers(ctx context.Context, actor string, accountID int64, userIDs []int64) error {
	return s.setAccess(ctx, actor, "account", accountID, userIDs)
}

// SetUserAccounts replaces the accounts assigned to a user.
func (s *Store) SetUserAccounts(ctx context.Context, actor string, userID int64, accountIDs []int64) error {
	return s.setAccess(ctx, actor, "user", userID, accountIDs)
}

func (s *Store) setAccess(ctx context.Context, actor, side string, id int64, others []int64) error {
	slices.Sort(others)
	others = slices.Compact(others)
	if others == nil {
		others = []int64{}
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		if side == "account" {
			_, err = tx.Exec(ctx, `DELETE FROM user_account_access WHERE account_id=$1`, id)
			if err == nil {
				_, err = tx.Exec(ctx, `INSERT INTO user_account_access (user_id, account_id) SELECT u, $1 FROM unnest($2::bigint[]) u`, id, others)
			}
		} else {
			_, err = tx.Exec(ctx, `DELETE FROM user_account_access WHERE user_id=$1`, id)
			if err == nil {
				_, err = tx.Exec(ctx, `INSERT INTO user_account_access (user_id, account_id) SELECT $1, a FROM unnest($2::bigint[]) a`, id, others)
			}
		}
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23503" {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		key := "user_ids"
		if side == "user" {
			key = "account_ids"
		}
		return Audit(ctx, tx, actor, side+".access_set", side, fmt.Sprint(id), map[string]any{key: others})
	})
}

// --- settings ---

// SettingRequire2FA is the settings key for "require 2FA for all users".
const SettingRequire2FA = "require_2fa_all"

// BoolSetting reads a boolean setting (false if unset).
func (s *Store) BoolSetting(ctx context.Context, key string) (bool, error) {
	var v bool
	err := s.Pool.QueryRow(ctx, `SELECT value::boolean FROM settings WHERE key=$1 AND jsonb_typeof(value)='boolean'`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return v, err
}

// SetBoolSetting stores a boolean setting and audits it.
func (s *Store) SetBoolSetting(ctx context.Context, actor, key string, v bool) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1, to_jsonb($2::boolean))
			ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, key, v); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "settings.update", "setting", key, map[string]any{"value": v})
	})
}
