package flags

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricsRecordAndSnapshot(t *testing.T) {
	m := NewMetrics()
	fixed := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return fixed }
	m.RecordEvaluation("dev", "b", true)
	m.RecordEvaluation("dev", "a", false)
	m.RecordEvaluation("dev", "a", true)
	m.RecordEvaluation("dev", "a", true)
	m.RecordEvaluation("prod", "a", true)

	got := m.Snapshot("dev")
	if len(got) != 2 || got[0].Key != "a" || got[1].Key != "b" {
		t.Fatalf("snapshot = %+v", got)
	}
	if a := got[0]; a.Total != 3 || a.Enabled != 2 || a.Disabled != 1 || !a.Last.Equal(fixed) {
		t.Errorf("a = %+v", a)
	}
	if p := m.Snapshot("prod"); len(p) != 1 || p[0].Total != 1 {
		t.Errorf("prod = %+v", p)
	}
	if s := m.Snapshot("staging"); s == nil || len(s) != 0 {
		t.Errorf("staging = %#v, want empty non-nil", s)
	}
	m.Reset("dev")
	if len(m.Snapshot("dev")) != 0 || len(m.Snapshot("prod")) != 1 {
		t.Error("reset should clear only dev")
	}
}

func TestMetricsConcurrent(t *testing.T) {
	m := NewMetrics()
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			for j := 0; j < 500; j++ {
				m.RecordEvaluation("dev", "f", j%2 == 0)
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if c := m.Snapshot("dev")[0]; c.Total != 4000 || c.Enabled != 2000 {
		t.Errorf("counts = %+v", c)
	}
}

func TestAPIMetrics(t *testing.T) {
	h := NewServer(NewEnvironments())
	do(t, h, "POST", "/v1/envs/dev/flags", `{"key":"checkout","enabled":true}`)
	do(t, h, "POST", "/v1/envs/dev/flags", `{"key":"off","enabled":false}`)
	for i := 0; i < 3; i++ {
		do(t, h, "POST", "/v1/envs/dev/flags/checkout/evaluate", `{"user_id":"u"}`)
	}
	do(t, h, "POST", "/v1/envs/dev/flags/off/evaluate", `{"user_id":"u"}`)
	// Unknown flags 404 and must not create a series.
	if code, _ := do(t, h, "POST", "/v1/envs/dev/flags/ghost/evaluate", `{}`); code != 404 {
		t.Fatalf("ghost evaluate = %d", code)
	}

	code, out := do(t, h, "GET", "/v1/envs/dev/metrics", "")
	if code != 200 || out["total"] != float64(4) {
		t.Fatalf("metrics = %d %v", code, out)
	}
	fl := out["flags"].([]any)
	if len(fl) != 2 {
		t.Fatalf("flags = %v", fl)
	}
	c0 := fl[0].(map[string]any)
	if c0["key"] != "checkout" || c0["enabled"] != float64(3) || c0["disabled"] != float64(0) {
		t.Errorf("checkout = %v", c0)
	}

	if code, out := do(t, h, "GET", "/v1/envs/prod/metrics", ""); code != 200 || out["total"] != float64(0) {
		t.Errorf("prod metrics = %d %v", code, out)
	}
	if code, _ := do(t, h, "GET", "/v1/envs/nope/metrics", ""); code != 404 {
		t.Errorf("unknown env = %d", code)
	}

	if code, _ := do(t, h, "DELETE", "/v1/envs/dev/metrics", ""); code != 204 {
		t.Errorf("reset = %d", code)
	}
	if _, out := do(t, h, "GET", "/v1/envs/dev/metrics", ""); out["total"] != float64(0) {
		t.Errorf("after reset = %v", out)
	}
}

func TestPrometheusEndpoint(t *testing.T) {
	srv := NewServer(NewEnvironments())
	do(t, srv, "POST", "/v1/envs/dev/flags", `{"key":"checkout","enabled":true}`)
	do(t, srv, "POST", "/v1/envs/dev/flags/checkout/evaluate", `{}`)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("status/type = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, want := range []string{
		"# TYPE flag_evaluations_total counter",
		`flag_evaluations_total{env="dev",flag="checkout",result="enabled"} 1`,
		`flag_evaluations_total{env="dev",flag="checkout",result="disabled"} 0`,
		"flag_service_uptime_seconds ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestMetricsAuthScopes(t *testing.T) {
	auth, err := NewAuthenticator(
		APIKey{Name: "r", Scope: ScopeRead, Key: "rk"},
		APIKey{Name: "w", Scope: ScopeWrite, Key: "wk"},
	)
	if err != nil {
		t.Fatal(err)
	}
	h := auth.Middleware(NewServer(NewEnvironments()))
	req := func(method, path, key string) int {
		r := httptest.NewRequest(method, path, nil)
		if key != "" {
			r.Header.Set("X-API-Key", key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if c := req("GET", "/metrics", ""); c != 401 {
		t.Errorf("anon /metrics = %d", c)
	}
	if c := req("GET", "/metrics", "rk"); c != 200 {
		t.Errorf("read /metrics = %d", c)
	}
	if c := req("GET", "/v1/envs/dev/metrics", "rk"); c != 200 {
		t.Errorf("read json = %d", c)
	}
	if c := req("DELETE", "/v1/envs/dev/metrics", "rk"); c != 403 {
		t.Errorf("read reset = %d", c)
	}
	if c := req("DELETE", "/v1/envs/dev/metrics", "wk"); c != 204 {
		t.Errorf("write reset = %d", c)
	}
}
