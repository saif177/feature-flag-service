package flags

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func seed(t *testing.T) *Store {
	t.Helper()
	st := NewStore()
	st.Create("base", true)
	st.Create("child", true)
	st.SetRollout("child", 40)
	st.AddRule("child", Rule{Attribute: "email", Operator: OpEndsWith, Values: []string{"@acme.com"}})
	if err := st.SetRequires("child", []string{"base"}); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestExportImportRoundTrip(t *testing.T) {
	for _, format := range []Format{FormatJSON, FormatYAML} {
		t.Run(string(format), func(t *testing.T) {
			var buf bytes.Buffer
			if err := Export(seed(t)).Encode(&buf, format); err != nil {
				t.Fatal(err)
			}
			cfg, err := DecodeConfig(&buf, format)
			if err != nil {
				t.Fatal(err)
			}
			dst := NewStore()
			res, err := Import(dst, cfg, ImportOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(res.Created, ",") != "base,child" {
				t.Fatalf("created = %v", res.Created)
			}
			child, _ := dst.Get("child")
			if child.Rollout != 40 || len(child.Rules) != 1 || len(child.Requires) != 1 || child.Requires[0] != "base" {
				t.Fatalf("child = %+v", child)
			}
		})
	}
}

func TestImportUpsertOverwrites(t *testing.T) {
	st := seed(t)
	cfg := Config{Version: 1, Flags: []FlagConfig{{Key: "child", Enabled: false}, {Key: "new", Enabled: true, Requires: []string{"child"}}}}
	res, err := Import(st, cfg, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 1 || len(res.Created) != 1 {
		t.Fatalf("res = %+v", res)
	}
	child, _ := st.Get("child")
	if child.Enabled || child.Rollout != 100 || len(child.Rules) != 0 || len(child.Requires) != 0 {
		t.Fatalf("child not overwritten: %+v", child)
	}
	if _, err := st.Get("base"); err != nil {
		t.Fatal("unmentioned flag should be kept")
	}
}

func TestImportCreateOnlyAndDryRun(t *testing.T) {
	st := seed(t)
	cfg := Config{Version: 1, Flags: []FlagConfig{{Key: "child", Enabled: false}, {Key: "x", Enabled: true}}}
	res, err := Import(st, cfg, ImportOptions{Mode: ModeCreateOnly, DryRun: true})
	if err != nil || len(res.Skipped) != 1 || len(res.Created) != 1 || !res.DryRun {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, err := st.Get("x"); !errors.Is(err, ErrNotFound) {
		t.Fatal("dry run must not create")
	}
	if _, err := Import(st, cfg, ImportOptions{Mode: ModeCreateOnly}); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.Get("child"); !c.Enabled {
		t.Fatal("create_only must not modify existing flags")
	}
	if _, err := st.Get("x"); err != nil {
		t.Fatal("x should exist")
	}
}

func TestImportIsAtomicOnInvalid(t *testing.T) {
	bad := []Config{
		{Version: 2},
		{Version: 1, Flags: []FlagConfig{{Key: "ok"}, {Key: ""}}},
		{Version: 1, Flags: []FlagConfig{{Key: "ok"}, {Key: "ok"}}},
		{Version: 1, Flags: []FlagConfig{{Key: "ok"}, {Key: "r", Rollout: ptr(101)}}},
		{Version: 1, Flags: []FlagConfig{{Key: "ok"}, {Key: "r", Rules: []RuleConfig{{Attribute: "a", Operator: "bogus", Values: []string{"x"}}}}}},
		{Version: 1, Flags: []FlagConfig{{Key: "ok"}, {Key: "r", Requires: []string{"missing"}}}},
		{Version: 1, Flags: []FlagConfig{{Key: "ok"}, {Key: "a", Requires: []string{"b"}}, {Key: "b", Requires: []string{"a"}}}},
	}
	for i, cfg := range bad {
		st := NewStore()
		if _, err := Import(st, cfg, ImportOptions{}); err == nil {
			t.Fatalf("case %d: expected error", i)
		}
		if len(st.List()) != 0 {
			t.Fatalf("case %d: partial import applied", i)
		}
	}
	if _, err := Import(NewStore(), Config{Version: 1}, ImportOptions{Mode: "wipe"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad mode err = %v", err)
	}
}

func ptr(i int) *int { return &i }

func TestImportReordersDependencies(t *testing.T) {
	// Dependents listed before their prerequisites, and an existing edge that
	// would form a cycle with the new one if not cleared first.
	st := NewStore()
	st.Create("a", true)
	st.Create("b", true)
	st.SetRequires("a", []string{"b"})
	cfg := Config{Version: 1, Flags: []FlagConfig{{Key: "b", Enabled: true, Requires: []string{"a"}}, {Key: "a", Enabled: true}}}
	if _, err := Import(st, cfg, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := st.Get("b"); len(b.Requires) != 1 {
		t.Fatalf("b = %+v", b)
	}
}

func TestDecodeRejectsUnknownFieldsAndGarbage(t *testing.T) {
	if _, err := DecodeConfig(strings.NewReader(`{"version":1,"flags":[{"key":"a","enabeld":true}]}`), FormatJSON); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("json typo err = %v", err)
	}
	if _, err := DecodeConfig(strings.NewReader("version: 1\nflags:\n  - key: a\n    enabeld: true\n"), FormatYAML); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("yaml typo err = %v", err)
	}
	if _, err := DecodeConfig(strings.NewReader(""), FormatYAML); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("empty err = %v", err)
	}
	if _, err := DecodeConfig(strings.NewReader(`{"version":1} {}`), FormatJSON); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("trailing err = %v", err)
	}
	if _, err := ParseFormat("xml"); err == nil {
		t.Fatal("xml should be rejected")
	}
}

func TestImportWorksOnSQLite(t *testing.T) {
	db, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := Export(seed(t))
	if _, err := Import(db, cfg, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := Export(db); len(got.Flags) != 2 || got.Flags[0].Key != "base" {
		t.Fatalf("got %+v", got)
	}
}

func rawDo(h http.Handler, method, path, ctype, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAPIExportImport(t *testing.T) {
	h := NewServer(NewEnvironments())
	do(t, h, "POST", "/v1/envs/dev/flags", `{"key":"base","enabled":true}`)
	do(t, h, "POST", "/v1/envs/dev/flags", `{"key":"child","enabled":true,"rollout":30,"requires":["base"]}`)

	rec := rawDo(h, "GET", "/v1/envs/dev/export?format=yaml", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "key: child") || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/yaml") {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	yamlDoc := rec.Body.String()

	// dry run changes nothing
	rec = rawDo(h, "POST", "/v1/envs/prod/import?dry_run=true", "application/yaml", yamlDoc)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"dry_run": true`) && !strings.Contains(rec.Body.String(), `"dry_run":true`) {
		t.Fatalf("dry run: %d %s", rec.Code, rec.Body.String())
	}
	if _, out := do(t, h, "GET", "/v1/envs/prod/flags", ""); len(out["flags"].([]any)) != 0 {
		t.Fatal("dry run applied changes")
	}

	// real import (format inferred from Content-Type) + audit entries
	rec = rawDo(h, "POST", "/v1/envs/prod/import", "application/yaml", yamlDoc)
	if rec.Code != 200 {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	code, out := do(t, h, "GET", "/v1/envs/prod/flags/child", "")
	if code != 200 || out["rollout"] != float64(30) {
		t.Fatalf("child: %d %v", code, out)
	}
	if _, out = do(t, h, "GET", "/v1/envs/prod/audit", ""); len(out["entries"].([]any)) != 2 {
		t.Fatalf("audit: %v", out)
	}

	// invalid documents → 400
	for _, tc := range []struct{ path, body string }{
		{"/v1/envs/prod/import", `{"version":9,"flags":[]}`},
		{"/v1/envs/prod/import", `not json`},
		{"/v1/envs/prod/import?mode=wipe", `{"version":1,"flags":[]}`},
		{"/v1/envs/prod/import?format=xml", `{}`},
		{"/v1/envs/prod/import?dry_run=maybe", `{}`},
		{"/v1/envs/prod/export?format=xml", ``},
	} {
		method := "POST"
		if strings.Contains(tc.path, "export") {
			method = "GET"
		}
		if rec := rawDo(h, method, tc.path, "", tc.body); rec.Code != 400 {
			t.Fatalf("%s: code %d, want 400", tc.path, rec.Code)
		}
	}
}
