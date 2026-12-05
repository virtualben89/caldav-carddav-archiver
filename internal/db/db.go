// SPDX-License-Identifier: AGPL-3.0-only

// Package db opens the PostgreSQL pool and applies the embedded migrations.
package db

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationLockID is the advisory lock key serializing concurrent migrators.
const migrationLockID = 0x61726368 // "arch"

// PoolSize is the default max pool size for a sync concurrency: syncs hold one
// connection each (advisory lock) plus headroom for queries and the web UI.
func PoolSize(syncConcurrency int) int32 {
	return int32(max(syncConcurrency*2+4, 10)) //nolint:gosec // concurrency is validated <= 64
}

// Open connects to url and verifies the connection. The pool is sized from
// syncConcurrency unless the URL sets pool_max_conns explicitly. Errors never
// contain the URL, which holds the database password.
func Open(ctx context.Context, url string, syncConcurrency int) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("database URL is invalid")
	}
	if !strings.Contains(url, "pool_max_conns") {
		cfg.MaxConns = PoolSize(syncConcurrency)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("database pool setup failed")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database ping: %w", err) // pgconn errors omit the password
	}
	return pool, nil
}

// Migrate applies pending migrations in lexical order, each in its own
// transaction, and returns the names of the applied ones.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	return MigrateTo(ctx, pool, "")
}

// MigrateTo is Migrate stopping after the migration named last ("" = all);
// used by upgrade tests.
func MigrateTo(ctx context.Context, pool *pgxpool.Pool, last string) ([]string, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockID); err != nil {
		return nil, err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLockID) }()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var applied []string
	for _, path := range names {
		name := strings.TrimPrefix(path, "migrations/")
		if last != "" && name > last {
			break
		}
		var done bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)", name).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		sql, err := migrationFS.ReadFile(path)
		if err != nil {
			return applied, err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name) VALUES ($1)", name)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		applied = append(applied, name)
	}
	return applied, nil
}
