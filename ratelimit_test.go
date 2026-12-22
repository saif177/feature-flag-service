package flags

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestLimiter(rate float64, burst int) (*RateLimiter, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	return newRateLimiter(rate, burst, c.Now), c
}

func TestRateLimiterBurstThenRefill(t *testing.T) {
	l, clk := newTestLimiter(2, 3)
	for i := 0; i < 3; i++ {
		d := l.Allow("a")
		if !d.Allowed || d.Remaining != 2-i {
			t.Fatalf("req %d: %+v", i, d)
		}
	}
	d := l.Allow("a")
	if d.Allowed || d.RetryAfter != 500*time.Millisecond {
		t.Fatalf("expected denial with 500ms retry, got %+v", d)
	}
	clk.Advance(500 * time.Millisecond)
	if !l.Allow("a").Allowed {
		t.Fatal("token should have refilled")
	}
	if l.Allow("a").Allowed {
		t.Fatal("only one token should have refilled")
	}
	clk.Advance(time.Hour) // refill is capped at burst
	for i := 0; i < 3; i++ {
		if !l.Allow("a").Allowed {
			t.Fatalf("req %d after long idle denied", i)
		}
	}
	if l.Allow("a").Allowed {
		t.Fatal("burst cap exceeded")
	}
}

func TestRateLimiterKeysAreIndependent(t *testing.T) {
	l, _ := newTestLimiter(1, 1)
	if !l.Allow("a").Allowed || l.Allow("a").Allowed {
		t.Fatal("a should be limited after one request")
	}
	if !l.Allow("b").Allowed {
		t.Fatal("b must have its own bucket")
	}
}

func TestRateLimiterSweepsIdleBuckets(t *testing.T) {
	l, clk := newTestLimiter(1, 2)
	for _, k := range []string{"a", "b", "c"} {
		l.Allow(k)
	}
	if l.Len() != 3 {
		t.Fatalf("len = %d", l.Len())
	}
	clk.Advance(2 * time.Minute)
	l.Allow("d")
	if l.Len() != 1 {
		t.Fatalf("idle buckets not swept, len = %d", l.Len())
	}
}

func TestRateLimiterConcurrent(t *testing.T) {
	l, _ := newTestLimiter(1, 50) // clock frozen: exactly 50 allowed
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Allow("x").Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 50 {
		t.Fatalf("allowed = %d, want 50", allowed)
	}
}

func TestNewRateLimiterValidates(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for invalid config")
		}
	}()
	NewRateLimiter(0, 1)
}

func serve(h http.Handler, method, path, key, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = remote
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRateLimitMiddlewareByIP(t *testing.T) {
	l, clk := newTestLimiter(1, 2)
	h := l.Middleware(NewServer(NewEnvironments()))
	r1 := serve(h, "GET", "/v1/envs/dev/flags", "", "10.0.0.1:1111")
	if r1.Code != 200 || r1.Header().Get("X-RateLimit-Limit") != "2" || r1.Header().Get("X-RateLimit-Remaining") != "1" {
		t.Fatalf("first: %d %v", r1.Code, r1.Header())
	}
	serve(h, "GET", "/v1/envs/dev/flags", "", "10.0.0.1:2222") // same IP, new port
	r3 := serve(h, "GET", "/v1/envs/dev/flags", "", "10.0.0.1:3333")
	if r3.Code != http.StatusTooManyRequests || r3.Header().Get("Retry-After") != "1" {
		t.Fatalf("third: %d %v", r3.Code, r3.Header())
	}
	if r := serve(h, "GET", "/v1/envs/dev/flags", "", "10.0.0.2:1"); r.Code != 200 {
		t.Fatalf("other IP limited: %d", r.Code)
	}
	clk.Advance(time.Second)
	if r := serve(h, "GET", "/v1/envs/dev/flags", "", "10.0.0.1:4444"); r.Code != 200 {
		t.Fatalf("after refill: %d", r.Code)
	}
}

func TestRateLimitMiddlewarePerAPIKey(t *testing.T) {
	auth, err := NewAuthenticator(
		APIKey{Name: "ci", Key: "k1", Scope: ScopeRead},
		APIKey{Name: "ops", Key: "k2", Scope: ScopeWrite},
	)
	if err != nil {
		t.Fatal(err)
	}
	l, _ := newTestLimiter(1, 1)
	h := auth.Middleware(l.Middleware(NewServer(NewEnvironments())))
	// Same IP, different keys: separate budgets.
	if r := serve(h, "GET", "/v1/envs/dev/flags", "k1", "10.0.0.1:1"); r.Code != 200 {
		t.Fatalf("ci first: %d", r.Code)
	}
	if r := serve(h, "GET", "/v1/envs/dev/flags", "k1", "10.0.0.1:1"); r.Code != 429 {
		t.Fatalf("ci second: %d", r.Code)
	}
	if r := serve(h, "GET", "/v1/envs/dev/flags", "k2", "10.0.0.1:1"); r.Code != 200 {
		t.Fatalf("ops first: %d", r.Code)
	}
	// Auth failures never reach (or consume) the limiter.
	if r := serve(h, "GET", "/v1/envs/dev/flags", "bad", "10.0.0.1:1"); r.Code != 401 {
		t.Fatalf("bad key: %d", r.Code)
	}
}

func TestRateLimitMiddlewareExemptsAdminShell(t *testing.T) {
	l, _ := newTestLimiter(1, 1)
	h := l.Middleware(NewServer(NewEnvironments()))
	for i := 0; i < 5; i++ {
		if r := serve(h, "GET", "/admin", "", "10.0.0.1:1"); r.Code != 200 {
			t.Fatalf("admin request %d: %d", i, r.Code)
		}
	}
	if l.Len() != 0 {
		t.Fatal("admin shell should not consume budget")
	}
}
