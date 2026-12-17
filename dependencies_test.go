package flags

import (
	"errors"
	"path/filepath"
	"testing"
)

func backends(t *testing.T) map[string]FlagStore {
	t.Helper()
	sq, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sq.Close() })
	m := map[string]FlagStore{
		"memory": NewStore(),
		"sqlite": sq,
		"cached": NewCachedStore(NewStore(), 0),
	}
	if pg := newPostgres(t); pg != nil { // only when FLAGS_TEST_POSTGRES_DSN is set
		m["postgres"] = pg
	}
	return m
}

func TestDependencyEvaluation(t *testing.T) {
	for name, st := range backends(t) {
		t.Run(name, func(t *testing.T) {
			st.Create("base", true)
			st.Create("child", true)
			if err := st.SetRequires("child", []string{"base"}); err != nil {
				t.Fatal(err)
			}
			ctx := Context{UserID: "u1"}
			if !st.Evaluate("child", ctx) || !st.IsEnabled("child") {
				t.Fatal("child should be on while base is on")
			}
			st.Set("base", false)
			if st.Evaluate("child", ctx) || st.IsEnabled("child") {
				t.Fatal("child should be off when base is off")
			}
			// Prerequisite rollout is evaluated for the same user.
			st.Set("base", true)
			st.SetRollout("base", 0)
			if st.Evaluate("child", ctx) {
				t.Fatal("child should be off when user is outside base rollout")
			}
			if st.IsEnabled("child") {
				t.Fatal("IsEnabled should need prerequisites fully on")
			}
			st.SetRollout("base", 100)
			if !st.Evaluate("child", ctx) {
				t.Fatal("child should be on again")
			}
			// Deleted prerequisite fails closed.
			st.Delete("base")
			if st.Evaluate("child", ctx) {
				t.Fatal("child should be off when prerequisite is gone")
			}
			// Clearing dependencies restores independence.
			if err := st.SetRequires("child", nil); err != nil {
				t.Fatal(err)
			}
			if !st.Evaluate("child", ctx) {
				t.Fatal("child should be on with no prerequisites")
			}
		})
	}
}

func TestDependencyDisabledChildStaysOff(t *testing.T) {
	st := NewStore()
	st.Create("a", true)
	st.Create("b", false)
	st.SetRequires("b", []string{"a"})
	if st.Evaluate("b", Context{UserID: "x"}) {
		t.Fatal("disabled flag must stay off")
	}
}

func TestDependencyValidation(t *testing.T) {
	for name, st := range backends(t) {
		t.Run(name, func(t *testing.T) {
			for _, k := range []string{"a", "b", "c"} {
				st.Create(k, true)
			}
			if err := st.SetRequires("nope", []string{"a"}); !errors.Is(err, ErrNotFound) {
				t.Errorf("unknown flag: %v", err)
			}
			for _, bad := range [][]string{{"a"}, {"zzz"}, {""}, {"b", "b"}} {
				key := "a"
				if len(bad) == 1 && bad[0] == "a" {
					// self reference
				} else {
					key = "c"
				}
				if err := st.SetRequires(key, bad); !errors.Is(err, ErrInvalidDependency) {
					t.Errorf("SetRequires(%s,%v) = %v, want ErrInvalidDependency", key, bad, err)
				}
			}
			// a -> b -> c, then c -> a is a cycle.
			if err := st.SetRequires("a", []string{"b"}); err != nil {
				t.Fatal(err)
			}
			if err := st.SetRequires("b", []string{"c"}); err != nil {
				t.Fatal(err)
			}
			if err := st.SetRequires("c", []string{"a"}); !errors.Is(err, ErrDependencyCycle) {
				t.Errorf("cycle = %v, want ErrDependencyCycle", err)
			}
			// Transitive chain evaluates.
			if !st.Evaluate("a", Context{UserID: "u"}) {
				t.Error("chain should be on")
			}
			st.Set("c", false)
			if st.Evaluate("a", Context{UserID: "u"}) {
				t.Error("a should be off when transitive prerequisite is off")
			}
		})
	}
}

func TestDependencyCycleGuardAtEval(t *testing.T) {
	// Force a cycle past validation; evaluation must terminate and fail closed.
	st := NewStore()
	st.put(Flag{Key: "x", Enabled: true, Rollout: 100, Requires: []string{"y"}})
	st.put(Flag{Key: "y", Enabled: true, Rollout: 100, Requires: []string{"x"}})
	if st.Evaluate("x", Context{UserID: "u"}) || st.IsEnabled("x") {
		t.Fatal("cyclic flags must evaluate off")
	}
}

func TestDependencyCacheInvalidation(t *testing.T) {
	c := NewCachedStore(NewStore(), 0)
	c.Create("base", true)
	c.Create("child", true)
	c.SetRequires("child", []string{"base"})
	if !c.Evaluate("child", Context{UserID: "u"}) {
		t.Fatal("expected on")
	}
	c.Set("base", false) // invalidates base; child's cached entry holds only keys
	if c.Evaluate("child", Context{UserID: "u"}) {
		t.Fatal("expected off after prerequisite change")
	}
}

func TestDependencyPromoteCopies(t *testing.T) {
	envs := NewEnvironments()
	dev, _ := envs.Env("dev")
	dev.Create("base", true)
	dev.Create("child", true)
	dev.SetRequires("child", []string{"base"})
	if err := envs.Promote("child", "dev", "prod"); err != nil {
		t.Fatal(err)
	}
	prod, _ := envs.Env("prod")
	f, _ := prod.Get("child")
	if len(f.Requires) != 1 || f.Requires[0] != "base" {
		t.Fatalf("promoted requires = %v", f.Requires)
	}
	f.Requires[0] = "mutated"
	g, _ := dev.Get("child")
	if g.Requires[0] != "base" {
		t.Fatal("promote shared the slice")
	}
}

func TestDependencySQLitePersistsAndMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Create("a", true)
	s.Create("b", true)
	s.SetRequires("b", []string{"a"})
	s.Close()
	s, _ = OpenSQLite(path)
	f, _ := s.Get("b")
	if len(f.Requires) != 1 || f.Requires[0] != "a" {
		t.Fatalf("not persisted: %v", f.Requires)
	}
	// Simulate a pre-dependency database.
	s.db.Exec(`ALTER TABLE flags DROP COLUMN requires`)
	s.Close()
	s, err = OpenSQLite(path)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer s.Close()
	if f, err := s.Get("b"); err != nil || f.Requires != nil {
		t.Fatalf("after migrate: %v %v", f, err)
	}
}

func TestAPIDependencies(t *testing.T) {
	h := NewServer(NewEnvironments())
	base := "/v1/envs/dev/flags"
	do(t, h, "POST", base, `{"key":"base","enabled":true}`)
	code, out := do(t, h, "POST", base, `{"key":"child","enabled":true,"requires":["base"]}`)
	if code != 201 || len(out["requires"].([]any)) != 1 {
		t.Fatalf("create: %d %v", code, out)
	}
	if code, _ = do(t, h, "POST", base, `{"key":"bad","requires":["ghost"]}`); code != 400 {
		t.Fatalf("missing prereq = %d", code)
	}
	if code, _ = do(t, h, "GET", base+"/bad", ""); code != 404 {
		t.Fatalf("failed create left flag behind: %d", code)
	}
	if code, out = do(t, h, "PATCH", base+"/base", `{"requires":["child"]}`); code != 400 {
		t.Fatalf("cycle = %d %v", code, out)
	}
	_, out = do(t, h, "POST", base+"/child/evaluate", `{"user_id":"u"}`)
	if out["enabled"] != true {
		t.Fatalf("eval: %v", out)
	}
	do(t, h, "PATCH", base+"/base", `{"enabled":false}`)
	_, out = do(t, h, "POST", base+"/child/evaluate", `{"user_id":"u"}`)
	if out["enabled"] != false {
		t.Fatalf("eval after base off: %v", out)
	}
	code, out = do(t, h, "PATCH", base+"/child", `{"requires":[]}`)
	if code != 200 || len(out["requires"].([]any)) != 0 {
		t.Fatalf("clear: %d %v", code, out)
	}
	_, out = do(t, h, "POST", base+"/child/evaluate", `{"user_id":"u"}`)
	if out["enabled"] != true {
		t.Fatalf("eval after clear: %v", out)
	}
}
