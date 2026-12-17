package flags

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
)

// Integration tests run against a real Postgres when FLAGS_TEST_POSTGRES_DSN
// is set, e.g. postgres://postgres@localhost:5432/postgres?sslmode=disable.
const pgDSNEnv = "FLAGS_TEST_POSTGRES_DSN"

var pgSeq atomic.Int64

// newPostgres opens a PostgresStore in a fresh schema dropped at test end, or
// returns nil when no test database is configured.
func newPostgres(t *testing.T) *PostgresStore {
	t.Helper()
	dsn := os.Getenv(pgDSNEnv)
	if dsn == "" {
		return nil
	}
	schema := fmt.Sprintf("t_%d_%d", os.Getpid(), pgSeq.Add(1))
	s, err := OpenPostgres(dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		s.Close()
	})
	return s
}

func TestPlaceholderRebind(t *testing.T) {
	q := `UPDATE flags SET a = ?, b = ? WHERE key = ?`
	if got := (&sqlStore{}).q(q); got != q {
		t.Fatalf("sqlite query changed: %s", got)
	}
	want := `UPDATE flags SET a = $1, b = $2 WHERE key = $3`
	if got := (&sqlStore{pg: true}).q(q); got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

func TestValidIdent(t *testing.T) {
	for s, ok := range map[string]bool{"prod": true, "env_2": true, "": false, "2x": false, "a-b": false, "x; DROP": false, "Prod": false} {
		if validIdent(s) != ok {
			t.Errorf("validIdent(%q) = %v", s, !ok)
		}
	}
	if _, err := OpenPostgres("postgres://localhost/x", "bad name"); err == nil {
		t.Fatal("expected invalid schema error")
	}
	if _, err := OpenPostgres("://nonsense", ""); err == nil {
		t.Fatal("expected dsn parse error")
	}
}

func TestPostgresCRUDAndPersistence(t *testing.T) {
	s := newPostgres(t)
	if s == nil {
		t.Skipf("%s not set", pgDSNEnv)
	}
	if err := s.Create("a", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Create("a", false); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("want ErrAlreadyExists, got %v", err)
	}
	_ = s.Create("b", false)
	if got := s.List(); len(got) != 2 || got[0].Key != "a" || got[1].Key != "b" {
		t.Fatalf("List = %+v", got)
	}
	rule := Rule{Attribute: AttrUserID, Operator: OpEquals, Values: []string{"u1"}}
	if err := s.SetRollout("a", 40); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRule("a", rule); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRequires("a", []string{"b"}); err != nil {
		t.Fatal(err)
	}
	f, err := s.Get("a")
	want := Flag{Key: "a", Enabled: true, Rollout: 40, Rules: []Rule{rule}, Requires: []string{"b"}}
	if err != nil || !reflect.DeepEqual(f, want) {
		t.Fatalf("got %+v, %v want %+v", f, err, want)
	}
	if err := s.Set("zzz", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Set missing: %v", err)
	}
	if err := s.AddRule("zzz", rule); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AddRule missing: %v", err)
	}
	if err := s.Delete("b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestPostgresSchemasAreIsolated(t *testing.T) {
	dsn := os.Getenv(pgDSNEnv)
	if dsn == "" {
		t.Skipf("%s not set", pgDSNEnv)
	}
	a, b := newPostgres(t), newPostgres(t)
	_ = a.Create("only-a", true)
	if _, err := b.Get("only-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("schemas leaked: %v", err)
	}
}

func TestPostgresConcurrentAddRule(t *testing.T) {
	s := newPostgres(t)
	if s == nil {
		t.Skipf("%s not set", pgDSNEnv)
	}
	_ = s.Create("f", true)
	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := s.AddRule("f", Rule{Attribute: AttrUserID, Operator: OpEquals, Values: []string{fmt.Sprint(i)}}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if f, _ := s.Get("f"); len(f.Rules) != n {
		t.Fatalf("lost updates: %d rules, want %d", len(f.Rules), n)
	}
}
