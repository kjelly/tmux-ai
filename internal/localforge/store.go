// Package localforge owns a repository's private bare Git store and metadata.
package localforge

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// Append migrations in order. user_version counts committed migrations.
var migrations = []string{
	`CREATE TABLE repository (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    id TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))),
    base TEXT NOT NULL
 )`,
	recordsSchema,
	evidenceSchema,
	claimSchema,
}

func openDB(ctx context.Context, dir string, create bool) (*sql.DB, error) {
	mode := "rw"
	if create {
		mode = "rwc"
	}
	// Apply settings to every pooled connection, including replacements.
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(dir, "forge.db")),
		RawQuery: "mode=" + mode + "&_pragma=busy_timeout(3000)&_pragma=foreign_keys(1)&_txlock=immediate"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate forge database: %w", err)
	}
	return db, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > len(migrations) {
		return fmt.Errorf("unsupported forge schema version %d", version)
	}
	for i := version; i < len(migrations); i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
