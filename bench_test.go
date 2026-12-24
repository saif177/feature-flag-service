package flags

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Benchmarks for the hot paths: flag evaluation across backends and the HTTP
// evaluate endpoint. Run with: go test -run '^$' -bench . -benchmem

func seedBenchStore(b *testing.B, s FlagStore, n int) {
	b.Helper()
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("flag-%d", i)
		if err := s.Create(key, true); err != nil {
			b.Fatal(err)
		}
		if err := s.SetRollout(key, 50); err != nil {
			b.Fatal(err)
		}
		if i%3 == 0 {
			if err := s.AddRule(key, Rule{Attribute: "email", Operator: OpEndsWith, Values: []string{"@acme.com"}}); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func benchEvaluate(b *testing.B, s FlagStore, parallel bool) {
	seedBenchStore(b, s, 100)
	ctx := Context{UserID: "user-42", Attributes: map[string]string{"email": "a@example.com"}}
	if parallel {
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				_ = s.Evaluate(fmt.Sprintf("flag-%d", i%100), ctx)
				i++
			}
		})
		return
	}
	for i := 0; i < b.N; i++ {
		_ = s.Evaluate(fmt.Sprintf("flag-%d", i%100), ctx)
	}
}

func BenchmarkEvaluateMemory(b *testing.B)         { benchEvaluate(b, NewStore(), false) }
func BenchmarkEvaluateMemoryParallel(b *testing.B) { benchEvaluate(b, NewStore(), true) }

func BenchmarkEvaluateCachedParallel(b *testing.B) {
	benchEvaluate(b, NewCachedStore(NewStore(), time.Minute), true)
}

func BenchmarkEvaluateSQLite(b *testing.B) {
	s, err := OpenSQLite(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	benchEvaluate(b, s, false)
}

func BenchmarkEvaluateSQLiteCached(b *testing.B) {
	s, err := OpenSQLite(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	benchEvaluate(b, NewCachedStore(s, time.Minute), false)
}

// BenchmarkEvaluateEndpoint measures the full handler (routing, JSON decode,
// evaluation, metrics, JSON encode) without network overhead.
func BenchmarkEvaluateEndpoint(b *testing.B) {
	envs := NewEnvironments()
	st, _ := envs.Env(EnvDev)
	seedBenchStore(b, st, 100)
	srv := NewServer(envs)
	body := `{"user_id":"user-42","attributes":{"email":"a@example.com"}}`
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/envs/dev/flags/flag-%d/evaluate", i%100), strings.NewReader(body))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Errorf("status %d: %s", rec.Code, rec.Body)
				return
			}
			i++
		}
	})
}

// TestEvaluateBenchmarkSetup keeps the benchmark seed data honest so the
// numbers published in the README stay meaningful.
func TestEvaluateBenchmarkSetup(t *testing.T) {
	s := NewStore()
	_ = s.Create("f", true)
	_ = s.SetRollout("f", 0)
	_ = s.AddRule("f", Rule{Attribute: "email", Operator: OpEndsWith, Values: []string{"@acme.com"}})
	on := s.Evaluate("f", Context{UserID: "u", Attributes: map[string]string{"email": "a@acme.com"}})
	off := s.Evaluate("f", Context{UserID: "u", Attributes: map[string]string{"email": "a@example.com"}})
	if !on || off {
		t.Fatalf("rule/rollout semantics changed: on=%v off=%v", on, off)
	}
}
