// Package migrations embeds the ordered PostgreSQL schema with the server.
package migrations

import (
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed *.sql
var ddl embed.FS

func Apply(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// Serialize concurrent new servers, including the initial history table.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(706050104)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
    name text PRIMARY KEY, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		files, err := fs.Glob(ddl, "*.sql")
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT name, checksum FROM schema_migrations ORDER BY name")
		if err != nil {
			return err
		}
		type revision struct{ Name, Checksum string }
		applied, err := pgx.CollectRows(rows, pgx.RowToStructByPos[revision])
		if err != nil {
			return err
		}
		if len(applied) > len(files) {
			return fmt.Errorf("database newer than server")
		}
		for i, name := range files {
			b, err := ddl.ReadFile(name)
			if err != nil {
				return err
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(b))
			if i < len(applied) {
				if applied[i] != (revision{name, sum}) {
					return fmt.Errorf("migration history mismatch at %s", name)
				}
				continue
			}
			if _, err := tx.Exec(ctx, string(b)); err != nil {
				return fmt.Errorf("apply %s: %w", name, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations(name,checksum) VALUES($1,$2)", name, sum); err != nil {
				return err
			}
		}
		return nil
	})
}
