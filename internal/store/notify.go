// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

// Severities are the notification severities, lowest first.
var Severities = []string{"info", "warning", "error"}

// Notification event kinds.
const (
	EvSyncFailed     = "sync_failed"
	EvSyncRecovered  = "sync_recovered"
	EvGuard          = "guard_triggered"
	EvAccountRemoved = "account_removed"
	EvRetention      = "retention_done"
	EvKeyRotated     = "key_rotated"
	EvLoginLockout   = "login_lockout"
	EvAdminCreated   = "admin_created"
	EvRestoreDone    = "restore_finished"
	EvRestoreFailed  = "restore_failed"
	EvTest           = "test"
)

// EventKinds are the kinds a channel can subscribe to.
var EventKinds = []string{EvSyncFailed, EvSyncRecovered, EvGuard, EvAccountRemoved, EvRetention, EvKeyRotated, EvLoginLockout, EvAdminCreated,
	EvRestoreDone, EvRestoreFailed}

// ChannelConfig holds the non-secret settings of a notification channel.
// Unused fields stay empty for a kind.
type ChannelConfig struct {
	// smtp
	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	TLS      string   `json:"tls,omitempty"` // starttls, tls, none
	Username string   `json:"username,omitempty"`
	From     string   `json:"from,omitempty"`
	To       []string `json:"to,omitempty"`
	CAPEM    string   `json:"ca_pem,omitempty"`
	// gotify, ntfy, webhook
	URL        string   `json:"url,omitempty"`
	Topic      string   `json:"topic,omitempty"`    // ntfy
	Priority   int      `json:"priority,omitempty"` // gotify 0-10, ntfy 1-5 (0 = default)
	Tags       []string `json:"tags,omitempty"`     // ntfy
	Auth       string   `json:"auth,omitempty"`     // ntfy: none, token, basic; webhook: none, bearer, header
	BasicUser  string   `json:"basic_user,omitempty"`
	HeaderName string   `json:"header_name,omitempty"` // webhook custom auth header
	Sign       bool     `json:"sign,omitempty"`        // webhook HMAC-SHA256 signature
}

// ChannelSecrets are encrypted as one JSON object (AAD
// "notification_channels:<id>:secrets") and never shown again.
type ChannelSecrets struct {
	Password    string `json:"password,omitempty"`     // smtp, ntfy basic auth
	Token       string `json:"token,omitempty"`        // gotify app token, ntfy token, webhook bearer
	HeaderValue string `json:"header_value,omitempty"` // webhook custom header
	HMACSecret  string `json:"hmac_secret,omitempty"`  // webhook signature
}

// Empty reports whether no secret is set.
func (c ChannelSecrets) Empty() bool { return c == ChannelSecrets{} }

// Channel is a notification channel. Secrets are only available via Secrets.
type Channel struct {
	ID          int64
	Name        string
	Kind        string
	Enabled     bool
	Config      ChannelConfig
	Events      []string
	MinSeverity string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// latest finished delivery
	LastStatus string
	LastAt     *time.Time
	LastError  string
	Pending    int

	secretsEnc   []byte
	secretsKeyID string
}

// HasSecrets reports whether secrets are stored.
func (c *Channel) HasSecrets() bool { return c.secretsEnc != nil }

// ChannelAAD binds a channel's secrets to its row.
func ChannelAAD(id int64) []byte { return fmt.Appendf(nil, "notification_channels:%d:secrets", id) }

// Secrets decrypts the channel secrets (zero value if none).
func (c *Channel) Secrets(box *secrets.Box) (ChannelSecrets, error) {
	var sec ChannelSecrets
	if c.secretsEnc == nil {
		return sec, nil
	}
	pt, err := box.Decrypt(c.secretsEnc, c.secretsKeyID, ChannelAAD(c.ID))
	if err != nil {
		return sec, fmt.Errorf("channel %d secrets: %w", c.ID, err)
	}
	return sec, json.Unmarshal(pt, &sec)
}

func encryptSecrets(box *secrets.Box, id int64, sec ChannelSecrets) ([]byte, *string, error) {
	if sec.Empty() {
		return nil, nil, nil
	}
	b, err := json.Marshal(sec) //nolint:gosec // encrypted right below, never stored or logged in plaintext
	if err != nil {
		return nil, nil, err
	}
	ct, keyID, err := box.Encrypt(b, ChannelAAD(id))
	return ct, &keyID, err
}

func channelAudit(c Channel) map[string]any {
	return map[string]any{"name": c.Name, "kind": c.Kind, "enabled": c.Enabled, "events": c.Events, "min_severity": c.MinSeverity}
}

// CreateChannel inserts a channel with its secrets encrypted.
func (s *Store) CreateChannel(ctx context.Context, actor string, box *secrets.Box, c Channel, sec ChannelSecrets) (int64, error) {
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO notification_channels (name, kind, enabled, config, events, min_severity)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, c.Name, c.Kind, c.Enabled, c.Config, nonNil(c.Events), c.MinSeverity).Scan(&id)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return mapCheck(err)
		}
		ct, keyID, err := encryptSecrets(box, id, sec)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE notification_channels SET secrets_enc=$2, secrets_key_id=$3 WHERE id=$1`, id, ct, keyID); err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "notify.channel_create", "channel", fmt.Sprint(id), channelAudit(c))
	})
	return id, err
}

// UpdateChannel replaces a channel's settings and secrets.
func (s *Store) UpdateChannel(ctx context.Context, actor string, box *secrets.Box, c Channel, sec ChannelSecrets) error {
	ct, keyID, err := encryptSecrets(box, c.ID, sec)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE notification_channels SET name=$2, kind=$3, enabled=$4, config=$5, events=$6, min_severity=$7,
			secrets_enc=$8, secrets_key_id=$9, updated_at=now() WHERE id=$1`,
			c.ID, c.Name, c.Kind, c.Enabled, c.Config, nonNil(c.Events), c.MinSeverity, ct, keyID)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return mapCheck(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "notify.channel_update", "channel", fmt.Sprint(c.ID), channelAudit(c))
	})
}

// DeleteChannel removes a channel and its delivery log.
func (s *Store) DeleteChannel(ctx context.Context, actor string, id int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `DELETE FROM notification_channels WHERE id=$1 RETURNING name`, id).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "notify.channel_delete", "channel", fmt.Sprint(id), map[string]any{"name": name})
	})
}

const channelCols = `c.id, c.name, c.kind, c.enabled, c.config, c.events, c.min_severity, c.created_at, c.updated_at,
	c.secrets_enc, coalesce(c.secrets_key_id,''), coalesce(l.status,''), l.finished_at, coalesce(l.last_error,''),
	(SELECT count(*) FROM notification_deliveries p WHERE p.channel_id = c.id AND p.status = 'pending')
	FROM notification_channels c LEFT JOIN LATERAL (SELECT d.status, d.finished_at, d.last_error FROM notification_deliveries d
		WHERE d.channel_id = c.id AND d.status <> 'pending' ORDER BY d.id DESC LIMIT 1) l ON true`

func scanChannel(r pgx.Row) (Channel, error) {
	var c Channel
	err := r.Scan(&c.ID, &c.Name, &c.Kind, &c.Enabled, &c.Config, &c.Events, &c.MinSeverity, &c.CreatedAt, &c.UpdatedAt,
		&c.secretsEnc, &c.secretsKeyID, &c.LastStatus, &c.LastAt, &c.LastError, &c.Pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// ListChannels returns all channels with their latest delivery outcome.
func (s *Store) ListChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+channelCols+` ORDER BY lower(c.name), c.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Channel, error) { return scanChannel(r) })
}

// GetChannel loads one channel.
func (s *Store) GetChannel(ctx context.Context, id int64) (Channel, error) {
	return scanChannel(s.Pool.QueryRow(ctx, `SELECT `+channelCols+` WHERE c.id=$1`, id))
}

// rotateChannels re-encrypts channel secrets (part of RotateSecrets).
func rotateChannels(ctx context.Context, tx pgx.Tx, box *secrets.Box) (int, error) {
	type row struct {
		id    int64
		enc   []byte
		keyID string
	}
	rows, err := tx.Query(ctx, `SELECT id, secrets_enc, secrets_key_id FROM notification_channels
		WHERE secrets_enc IS NOT NULL AND secrets_key_id <> $1 ORDER BY id FOR UPDATE`, box.CurrentKeyID())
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
		pt, err := box.Decrypt(x.enc, x.keyID, ChannelAAD(x.id))
		if err != nil {
			return 0, fmt.Errorf("channel %d secrets: %w", x.id, err)
		}
		ct, keyID, err := box.Encrypt(pt, ChannelAAD(x.id))
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE notification_channels SET secrets_enc=$2, secrets_key_id=$3 WHERE id=$1`, x.id, ct, keyID); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// --- events and deliveries ---

// Event is something to notify about. Params must never hold secrets or
// archive content (account e-mail, counts and ids are fine).
type Event struct {
	Kind     string
	Severity string
	Params   map[string]any
	// Open names a condition (e.g. "sync_failed:7"): while it is open (and not
	// expired, see OpenFor) further events with the same key are dropped.
	Open    string
	OpenFor time.Duration // 0 = until resolved
	// Resolve closes a condition; the event is only sent if it was open
	// ("recovered" exactly once).
	Resolve string
}

// MaxPendingPerChannel bounds the delivery queue: beyond it new deliveries
// are logged as failed ("queue full") instead of queued.
const MaxPendingPerChannel = 200

// Emit records an event and queues a delivery for every enabled channel that
// subscribed to its kind at or above its severity. It returns whether the
// event was recorded (false: deduplicated).
func (s *Store) Emit(ctx context.Context, ev Event) (bool, error) {
	var ok bool
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		ok, err = EmitTx(ctx, tx, ev)
		return err
	})
	return ok, err
}

// EmitTx is Emit inside an existing transaction (e.g. with the change that
// caused the event).
func EmitTx(ctx context.Context, tx pgx.Tx, ev Event) (bool, error) {
	if ev.Open != "" {
		tag, err := tx.Exec(ctx, `INSERT INTO notification_conditions (key, expires_at)
			VALUES ($1, CASE WHEN $2::bigint > 0 THEN now() + make_interval(secs => $2::bigint) END)
			ON CONFLICT (key) DO UPDATE SET opened_at=now(), expires_at=EXCLUDED.expires_at
			WHERE notification_conditions.expires_at IS NOT NULL AND notification_conditions.expires_at <= now()`,
			ev.Open, int64(ev.OpenFor/time.Second))
		if err != nil || tag.RowsAffected() == 0 {
			return false, err
		}
	}
	if ev.Resolve != "" {
		tag, err := tx.Exec(ctx, `DELETE FROM notification_conditions WHERE key=$1`, ev.Resolve)
		if err != nil || tag.RowsAffected() == 0 {
			return false, err
		}
	}
	if ev.Params == nil {
		ev.Params = map[string]any{}
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO notification_events (kind, severity, params) VALUES ($1,$2,$3) RETURNING id`,
		ev.Kind, ev.Severity, ev.Params).Scan(&id); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx, `INSERT INTO notification_deliveries (channel_id, event_id, status, last_error, finished_at)
		SELECT c.id, $1, CASE WHEN q.n >= $4 THEN 'failed' ELSE 'pending' END,
			CASE WHEN q.n >= $4 THEN 'queue full' END, CASE WHEN q.n >= $4 THEN now() END
		FROM notification_channels c,
			LATERAL (SELECT count(*) AS n FROM notification_deliveries p WHERE p.channel_id = c.id AND p.status = 'pending') q
		WHERE c.enabled AND $2 = ANY(c.events)
			AND array_position(ARRAY['info','warning','error'], c.min_severity) <= array_position(ARRAY['info','warning','error'], $3::text)`,
		id, ev.Kind, ev.Severity, MaxPendingPerChannel)
	return true, err
}

// ResolveCondition closes a condition without notifying.
func (s *Store) ResolveCondition(ctx context.Context, key string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM notification_conditions WHERE key=$1`, key)
	return err
}

// ConditionOpen reports whether a condition is open.
func (s *Store) ConditionOpen(ctx context.Context, key string) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notification_conditions WHERE key=$1 AND (expires_at IS NULL OR expires_at > now()))`, key).Scan(&ok)
	return ok, err
}

// QueueTest queues a test notification for one channel (ignoring its event
// filter) and audits it.
func (s *Store) QueueTest(ctx context.Context, actor string, channelID int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO notification_events (kind, severity, params) VALUES ('test', 'info', '{}') RETURNING id`).Scan(&id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO notification_deliveries (channel_id, event_id) SELECT id, $2 FROM notification_channels WHERE id=$1`, channelID, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "notify.test", "channel", fmt.Sprint(channelID), nil)
	})
}

// Delivery is a queued or finished delivery with its event.
type Delivery struct {
	ID         int64
	ChannelID  int64
	Status     string
	Attempts   int
	LastError  string
	CreatedAt  time.Time
	FinishedAt *time.Time
	EventID    int64
	EventTS    time.Time
	Kind       string
	Severity   string
	Params     map[string]any
}

// ClaimDeliveries leases due deliveries for lease (another dispatcher skips
// them meanwhile): at most perChannel per channel, oldest first, none of the
// channels in skip (they still have a busy worker in this process).
func (s *Store) ClaimDeliveries(ctx context.Context, perChannel int, lease time.Duration, skip []int64) ([]Delivery, error) {
	rows, err := s.Pool.Query(ctx, `WITH cand AS (SELECT id, channel_id FROM notification_deliveries
				WHERE status='pending' AND next_attempt_at <= now() AND NOT (channel_id = ANY($3::bigint[]))
				ORDER BY id LIMIT 500 FOR UPDATE SKIP LOCKED),
			pick AS (SELECT id FROM (SELECT id, row_number() OVER (PARTITION BY channel_id ORDER BY id) AS n FROM cand) x WHERE n <= $1),
			c AS (UPDATE notification_deliveries SET next_attempt_at = now() + make_interval(secs => $2::bigint)
				WHERE id IN (SELECT id FROM pick)
				RETURNING id, channel_id, status, attempts, coalesce(last_error,''), created_at, finished_at, event_id)
		SELECT c.*, e.ts, e.kind, e.severity, e.params FROM c JOIN notification_events e ON e.id = c.event_id ORDER BY c.id`,
		perChannel, int64(lease/time.Second), skip)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDelivery)
}

func scanDelivery(r pgx.CollectableRow) (Delivery, error) {
	var d Delivery
	return d, r.Scan(&d.ID, &d.ChannelID, &d.Status, &d.Attempts, &d.LastError, &d.CreatedAt, &d.FinishedAt, &d.EventID,
		&d.EventTS, &d.Kind, &d.Severity, &d.Params)
}

// FinishDelivery records an attempt: sent, retry at retryAt, or failed for
// good (retryAt nil). errText must not contain secrets.
func (s *Store) FinishDelivery(ctx context.Context, id int64, sent bool, errText string, retryAt *time.Time) error {
	var err error
	switch {
	case sent:
		_, err = s.Pool.Exec(ctx, `UPDATE notification_deliveries SET status='sent', attempts=attempts+1, last_error=NULL, finished_at=now() WHERE id=$1`, id)
	case retryAt != nil:
		_, err = s.Pool.Exec(ctx, `UPDATE notification_deliveries SET attempts=attempts+1, last_error=$2, next_attempt_at=$3 WHERE id=$1`, id, errText, *retryAt)
	default:
		_, err = s.Pool.Exec(ctx, `UPDATE notification_deliveries SET status='failed', attempts=attempts+1, last_error=$2, finished_at=now() WHERE id=$1`, id, errText)
	}
	return err
}

// Deliveries returns a channel's latest deliveries (the delivery log).
func (s *Store) Deliveries(ctx context.Context, channelID int64, limit int) ([]Delivery, error) {
	rows, err := s.Pool.Query(ctx, `SELECT d.id, d.channel_id, d.status, d.attempts, coalesce(d.last_error,''), d.created_at, d.finished_at,
		d.event_id, e.ts, e.kind, e.severity, e.params FROM notification_deliveries d JOIN notification_events e ON e.id = d.event_id
		WHERE d.channel_id=$1 ORDER BY d.id DESC LIMIT $2`, channelID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDelivery)
}

// PruneDeliveries keeps the newest keep finished deliveries per channel and
// removes events nobody references any more.
func (s *Store) PruneDeliveries(ctx context.Context, keep int) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM notification_deliveries WHERE id IN (SELECT id FROM (SELECT id, status,
		row_number() OVER (PARTITION BY channel_id ORDER BY id DESC) AS n FROM notification_deliveries) x WHERE x.n > $1 AND x.status <> 'pending')`, keep); err != nil {
		return err
	}
	_, err := s.Pool.Exec(ctx, `DELETE FROM notification_events e WHERE e.ts < now() - interval '1 day'
		AND NOT EXISTS (SELECT 1 FROM notification_deliveries d WHERE d.event_id = e.id)`)
	return err
}
