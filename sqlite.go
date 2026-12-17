package flags

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// ErrAlreadyExists is returned when creating a flag whose key is taken.
var ErrAlreadyExists = errors.New("flag already exists")

// FlagStore is the behaviour shared by the in-memory Store and SQLiteStore.
type FlagStore interface {
	Create(key string, enabled bool) error
	Get(key string) (Flag, error)
	Set(key string, enabled bool) error
	Delete(key string) error
	List() []Flag
	IsEnabled(key string) bool
	SetRollout(key string, percent int) error
	AddRule(key string, r Rule) error
	ClearRules(key string) error
	SetRequires(key string, requires []string) error
	Evaluate(key string, ctx Context) bool
	IsEnabledFor(key, userID string) bool
}

var (
	_ FlagStore = (*Store)(nil)
	_ FlagStore = (*SQLiteStore)(nil)
	_ FlagStore = (*PostgresStore)(nil)
)

const schema = `
CREATE TABLE IF NOT EXISTS flags (
	key     TEXT PRIMARY KEY,
	enabled INTEGER NOT NULL,
	rollout INTEGER NOT NULL DEFAULT 100,
	rules   TEXT NOT NULL DEFAULT '[]',
	requires TEXT NOT NULL DEFAULT '[]'
)`

// sqlStore holds the SQL logic shared by the SQLite and Postgres backends.
// The only dialect difference handled here is the placeholder style.
type sqlStore struct {
	db *sql.DB
	pg bool // use $1, $2 placeholders instead of ?
}

// q rewrites ? placeholders to $n for Postgres.
func (s *sqlStore) q(query string) string {
	if !s.pg {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// SQLiteStore is a flag store persisted in a SQLite database.
type SQLiteStore struct {
	sqlStore
}

// OpenSQLite opens (creating if needed) the SQLite database at path and
// ensures the schema exists. Use ":memory:" for a throwaway database.
func OpenSQLite(path string) (*SQLiteStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// SQLite allows a single writer; one connection also keeps ":memory:"
	// databases coherent and serialises read-modify-write updates.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := migrateRequires(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return &SQLiteStore{sqlStore{db: db}}, nil
}

// migrateRequires adds the requires column to databases created before flag
// dependencies existed.
func migrateRequires(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(flags)`)
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "requires" {
			has = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if has {
		return nil
	}
	_, err = db.Exec(`ALTER TABLE flags ADD COLUMN requires TEXT NOT NULL DEFAULT '[]'`)
	return err
}

// Close releases the underlying database.
func (s *sqlStore) Close() error { return s.db.Close() }

// Create adds a new flag with a 100% rollout.
func (s *sqlStore) Create(key string, enabled bool) error {
	res, err := s.db.Exec(s.q(`INSERT INTO flags (key, enabled, rollout, rules) VALUES (?, ?, 100, '[]')
		ON CONFLICT(key) DO NOTHING`), key, enabled)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAlreadyExists
	}
	return nil
}

func scanFlag(sc interface{ Scan(...any) error }) (Flag, error) {
	var (
		f     Flag
		rules string
		reqs  string
	)
	if err := sc.Scan(&f.Key, &f.Enabled, &f.Rollout, &rules, &reqs); err != nil {
		return Flag{}, err
	}
	if err := json.Unmarshal([]byte(rules), &f.Rules); err != nil {
		return Flag{}, fmt.Errorf("decode rules for %q: %w", f.Key, err)
	}
	if len(f.Rules) == 0 {
		f.Rules = nil
	}
	if err := json.Unmarshal([]byte(reqs), &f.Requires); err != nil {
		return Flag{}, fmt.Errorf("decode requires for %q: %w", f.Key, err)
	}
	if len(f.Requires) == 0 {
		f.Requires = nil
	}
	return f, nil
}

// Get returns the flag for key, or ErrNotFound.
func (s *sqlStore) Get(key string) (Flag, error) {
	f, err := scanFlag(s.db.QueryRow(s.q(`SELECT key, enabled, rollout, rules, requires FROM flags WHERE key = ?`), key))
	if errors.Is(err, sql.ErrNoRows) {
		return Flag{}, ErrNotFound
	}
	return f, err
}

func (s *sqlStore) exec(query string, args ...any) error {
	res, err := s.db.Exec(s.q(query), args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Set updates whether a flag is enabled.
func (s *sqlStore) Set(key string, enabled bool) error {
	return s.exec(`UPDATE flags SET enabled = ? WHERE key = ?`, enabled, key)
}

// Delete removes a flag.
func (s *sqlStore) Delete(key string) error {
	return s.exec(`DELETE FROM flags WHERE key = ?`, key)
}

// List returns all flags ordered by key. On a database error it returns nil.
func (s *sqlStore) List() []Flag {
	rows, err := s.db.Query(s.q(`SELECT key, enabled, rollout, rules, requires FROM flags ORDER BY key`))
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []Flag{}
	for rows.Next() {
		f, err := scanFlag(rows)
		if err != nil {
			return nil
		}
		out = append(out, f)
	}
	return out
}

// IsEnabled reports whether a flag is fully on for everyone.
func (s *sqlStore) IsEnabled(key string) bool {
	f, err := s.Get(key)
	return err == nil && fullyOn(s.Get, f, 0)
}

// SetRollout sets the rollout percentage (0-100).
func (s *sqlStore) SetRollout(key string, percent int) error {
	if percent < 0 || percent > 100 {
		return ErrInvalidPercentage
	}
	return s.exec(`UPDATE flags SET rollout = ? WHERE key = ?`, percent, key)
}

// AddRule appends a targeting rule to a flag. The read-modify-write runs in a
// transaction (with a row lock on Postgres) so concurrent adds aren't lost.
func (s *sqlStore) AddRule(key string, r Rule) error {
	if err := r.validate(); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	query := `SELECT rules FROM flags WHERE key = ?`
	if s.pg {
		query += ` FOR UPDATE`
	}
	var raw string
	if err := tx.QueryRow(s.q(query), key).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	var rules []Rule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return fmt.Errorf("decode rules for %q: %w", key, err)
	}
	rules = append(rules, Rule{Attribute: r.Attribute, Operator: r.Operator, Values: append([]string(nil), r.Values...)})
	b, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(s.q(`UPDATE flags SET rules = ? WHERE key = ?`), string(b), key); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearRules removes all targeting rules from a flag.
func (s *sqlStore) ClearRules(key string) error {
	return s.saveRules(key, nil)
}

func (s *sqlStore) saveRules(key string, rules []Rule) error {
	if rules == nil {
		rules = []Rule{}
	}
	b, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	return s.exec(`UPDATE flags SET rules = ? WHERE key = ?`, string(b), key)
}

// Evaluate decides whether a flag is on for ctx; see Store.Evaluate.
func (s *sqlStore) Evaluate(key string, ctx Context) bool {
	f, err := s.Get(key)
	if err != nil {
		return false
	}
	return evaluateWithDeps(s.Get, f, ctx)
}

// IsEnabledFor evaluates a flag for a specific user ID.
func (s *sqlStore) IsEnabledFor(key, userID string) bool {
	return s.Evaluate(key, Context{UserID: userID})
}

// SetRequires replaces the flag's prerequisites; see Store.SetRequires.
func (s *sqlStore) SetRequires(key string, requires []string) error {
	if _, err := s.Get(key); err != nil {
		return err
	}
	if err := validateRequires(s.Get, key, requires); err != nil {
		return err
	}
	if requires == nil {
		requires = []string{}
	}
	b, err := json.Marshal(requires)
	if err != nil {
		return err
	}
	return s.exec(`UPDATE flags SET requires = ? WHERE key = ?`, string(b), key)
}
