// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

// SetServerAPIKey stores (or with key "" removes) the provider API key,
// encrypted under AAD "source_servers:<id>:api_key".
func (s *Store) SetServerAPIKey(ctx context.Context, actor string, box *secrets.Box, id int64, key string) error {
	var ct []byte
	var keyID *string
	if key != "" {
		c, k, err := box.Encrypt([]byte(key), secrets.ServerAAD(id, "api_key"))
		if err != nil {
			return err
		}
		ct, keyID = c, &k
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE source_servers SET api_key_enc=$2, api_key_key_id=$3, last_api_check_at=NULL,
			last_api_error=NULL, updated_at=now() WHERE id=$1`, id, ct, keyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		action := "server.api_key_set"
		if key == "" {
			action = "server.api_key_clear"
		}
		return Audit(ctx, tx, actor, action, "server", fmt.Sprint(id), nil)
	})
}

// SetServerServiceAccount stores the service-account login and secret
// (AAD "source_servers:<id>:service_secret"). username "" removes it, which
// fails with ErrInUse while accounts rely on it.
func (s *Store) SetServerServiceAccount(ctx context.Context, actor string, box *secrets.Box, id int64, username, secret string) error {
	if (username == "") != (secret == "") {
		return ErrInvalid
	}
	var ct []byte
	var keyID, user *string
	if username != "" {
		c, k, err := box.Encrypt([]byte(secret), secrets.ServerAAD(id, "service_secret"))
		if err != nil {
			return err
		}
		ct, keyID, user = c, &k, &username
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if username == "" {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM archive_accounts WHERE server_id=$1 AND auth_mode='service_account'
				AND secret_enc IS NULL`, id).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrInUse
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE source_servers SET service_username=$2, service_secret_enc=$3, service_secret_key_id=$4,
			updated_at=now() WHERE id=$1`, id, user, ct, keyID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if username == "" {
			return Audit(ctx, tx, actor, "server.service_account_clear", "server", fmt.Sprint(id), nil)
		}
		return Audit(ctx, tx, actor, "server.service_account_set", "server", fmt.Sprint(id), map[string]any{"username": username})
	})
}

// RecordAPICheck stores the outcome of an API test ("" = ok).
func (s *Store) RecordAPICheck(ctx context.Context, id int64, errText string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE source_servers SET last_api_check_at=now(), last_api_error=NULLIF($2,'') WHERE id=$1`, id, errText)
	return err
}

// ServerAccount is an archived account of a server (for import matching).
type ServerAccount struct {
	ID       int64
	Email    string
	Enabled  bool
	RemoteID string
}

// ServerAccounts lists the archived accounts of a server.
func (s *Store) ServerAccounts(ctx context.Context, serverID int64) ([]ServerAccount, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, email, enabled, coalesce(remote_id,'') FROM archive_accounts
		WHERE server_id=$1 ORDER BY lower(email), id`, serverID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ServerAccount, error) {
		var a ServerAccount
		return a, r.Scan(&a.ID, &a.Email, &a.Enabled, &a.RemoteID)
	})
}

// AddAccountUsers assigns users to an account in addition to existing ones.
func (s *Store) AddAccountUsers(ctx context.Context, actor string, accountID int64, userIDs []int64) error {
	if len(userIDs) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO user_account_access (user_id, account_id)
			SELECT u.id, $1 FROM users u WHERE u.id = ANY($2) ON CONFLICT DO NOTHING`, accountID, userIDs)
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "account.access_add", "account", fmt.Sprint(accountID), map[string]any{"user_ids": userIDs})
	})
}

// --- import wizard ---

// WizardTTL is how long an untouched import wizard is kept.
const WizardTTL = time.Hour

// Wizard is the server-side state of one import wizard run. It never holds
// secrets.
type Wizard struct {
	ID       int64
	ServerID int64
	Remote   []provider.RemoteAccount
	Selected []string // lower-cased e-mail addresses
	Results  json.RawMessage
}

// CreateWizard starts a wizard bound to a session.
func (s *Store) CreateWizard(ctx context.Context, sessionID []byte, serverID int64, remote []provider.RemoteAccount) (int64, error) {
	b, err := json.Marshal(remote)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.Pool.QueryRow(ctx, `INSERT INTO import_wizards (session_id, server_id, remote, expires_at)
		VALUES ($1,$2,$3, now() + make_interval(secs => $4::bigint)) RETURNING id`,
		sessionID, serverID, b, int64(WizardTTL/time.Second)).Scan(&id)
	return id, err
}

// GetWizard loads a wizard of this session; expired or foreign ones are
// ErrNotFound. Loading extends the expiry.
func (s *Store) GetWizard(ctx context.Context, sessionID []byte, id int64) (Wizard, error) {
	w := Wizard{ID: id}
	var remote []byte
	err := s.Pool.QueryRow(ctx, `UPDATE import_wizards SET expires_at = now() + make_interval(secs => $3::bigint)
		WHERE id=$1 AND session_id=$2 AND expires_at > now() RETURNING server_id, remote, selected, results`,
		id, sessionID, int64(WizardTTL/time.Second)).Scan(&w.ServerID, &remote, &w.Selected, &w.Results)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, ErrNotFound
	}
	if err != nil {
		return w, err
	}
	return w, json.Unmarshal(remote, &w.Remote)
}

// SetWizardSelection replaces the selected addresses.
func (s *Store) SetWizardSelection(ctx context.Context, sessionID []byte, id int64, selected []string) error {
	if selected == nil {
		selected = []string{}
	}
	return s.updateWizard(ctx, `selected=$3`, sessionID, id, selected)
}

// SetWizardResults stores the (non-secret) import results.
func (s *Store) SetWizardResults(ctx context.Context, sessionID []byte, id int64, results any) error {
	b, err := json.Marshal(results)
	if err != nil {
		return err
	}
	return s.updateWizard(ctx, `results=$3`, sessionID, id, b)
}

func (s *Store) updateWizard(ctx context.Context, set string, sessionID []byte, id int64, v any) error {
	// set is one of the constants above, never user input.
	tag, err := s.Pool.Exec(ctx, `UPDATE import_wizards SET `+set+` WHERE id=$1 AND session_id=$2 AND expires_at > now()`, id, sessionID, v)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteExpiredWizards removes abandoned wizard state.
func (s *Store) DeleteExpiredWizards(ctx context.Context) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM import_wizards WHERE expires_at <= now()`)
	return tag.RowsAffected(), err
}
