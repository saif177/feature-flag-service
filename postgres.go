package flags

import (
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const pgSchema = `
CREATE TABLE IF NOT EXISTS flags (
	key      TEXT PRIMARY KEY,
	enabled  BOOLEAN NOT NULL,
	rollout  INTEGER NOT NULL DEFAULT 100,
	rules    TEXT NOT NULL DEFAULT '[]',
	requires TEXT NOT NULL DEFAULT '[]'
)`

// PostgresStore is a flag store persisted in PostgreSQL. It shares its SQL
// implementation with SQLiteStore and satisfies FlagStore.
//
// Each environment needs its own table namespace: pass a distinct schema
// (e.g. "prod") to OpenPostgres, or use a separate database.
type PostgresStore struct {
	sqlStore
}

// OpenPostgres connects to the database at dsn (a URL such as
// "postgres://user:pass@host/db" or a key=value string), creating the flags
// table if needed. If schema is non-empty the table lives in that Postgres
// schema (created on demand), which lets several environments share one
// database.
func OpenPostgres(dsn, schema string) (*PostgresStore, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	if schema != "" {
		if !validIdent(schema) {
			return nil, fmt.Errorf("invalid schema name %q", schema)
		}
		admin := stdlib.OpenDB(*cfg)
		_, err := admin.Exec(`CREATE SCHEMA IF NOT EXISTS ` + schema)
		admin.Close()
		if err != nil {
			return nil, fmt.Errorf("create schema: %w", err)
		}
		// Every pooled connection resolves "flags" inside the schema.
		cfg.RuntimeParams["search_path"] = schema
	}
	db := stdlib.OpenDB(*cfg)
	fail := func(err error) (*PostgresStore, error) {
		db.Close()
		return nil, err
	}
	if err := db.Ping(); err != nil {
		return fail(fmt.Errorf("ping: %w", err))
	}
	if _, err := db.Exec(pgSchema); err != nil {
		return fail(fmt.Errorf("init schema: %w", err))
	}
	if _, err := db.Exec(`ALTER TABLE flags ADD COLUMN IF NOT EXISTS requires TEXT NOT NULL DEFAULT '[]'`); err != nil {
		return fail(fmt.Errorf("migrate schema: %w", err))
	}
	return &PostgresStore{sqlStore{db: db, pg: true}}, nil
}

func validIdent(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i, c := range s {
		switch {
		case c == '_', c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}
