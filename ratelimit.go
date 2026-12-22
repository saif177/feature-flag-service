package flags

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// RateLimiter is a per-client token-bucket limiter. Each client gets Burst
// tokens up front, refilled continuously at Rate tokens per second; every
// request spends one. It is safe for concurrent use.
type RateLimiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	sweepAt time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewRateLimiter allows a sustained rate requests per second per client with
// bursts of up to burst requests. Both must be positive.
func NewRateLimiter(rate float64, burst int) *RateLimiter {
	return newRateLimiter(rate, burst, time.Now)
}

func newRateLimiter(rate float64, burst int, now func() time.Time) *RateLimiter {
	if rate <= 0 || burst < 1 {
		panic("ratelimit: rate must be > 0 and burst >= 1")
	}
	return &RateLimiter{rate: rate, burst: float64(burst), now: now, buckets: map[string]*bucket{}}
}

// Decision is the outcome of Allow.
type Decision struct {
	Allowed    bool
	Remaining  int           // whole tokens left after this request
	RetryAfter time.Duration // when denied: time until a token is available
}

// Allow spends one token for key, if available.
func (l *RateLimiter) Allow(key string) Decision {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(l.burst, b.tokens+el*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return Decision{Allowed: true, Remaining: int(b.tokens)}
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	return Decision{RetryAfter: wait}
}

// sweep drops buckets that have been idle long enough to be full again (they
// are indistinguishable from a fresh bucket), bounding memory. Caller holds mu.
func (l *RateLimiter) sweep(now time.Time) {
	if now.Before(l.sweepAt) {
		return
	}
	refill := time.Duration(l.burst / l.rate * float64(time.Second))
	l.sweepAt = now.Add(max(refill, time.Minute))
	for k, b := range l.buckets {
		if now.Sub(b.last) >= refill {
			delete(l.buckets, k)
		}
	}
}

// Len reports the number of tracked clients (for tests and diagnostics).
func (l *RateLimiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// clientKey identifies the caller: the authenticated API key name when the
// auth middleware ran, otherwise the remote IP. X-Forwarded-For is never
// trusted since any client could spoof it.
func clientKey(r *http.Request) string {
	if a := ActorFrom(r.Context()); a != "" && a != "anonymous" {
		return "key:" + a
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return "ip:" + host
}

// Middleware answers 429 with Retry-After once a client exceeds its budget and
// sets X-RateLimit-Limit/Remaining on every response. Wrap it inside the auth
// middleware to limit per API key; outside (or with auth off) it limits per IP.
// The static admin shell is not limited.
func (l *RateLimiter) Middleware(next http.Handler) http.Handler {
	limit := strconv.Itoa(int(l.burst))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAdminPage(r) {
			next.ServeHTTP(w, r)
			return
		}
		d := l.Allow(clientKey(r))
		w.Header().Set("X-RateLimit-Limit", limit)
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(d.Remaining))
		if !d.Allowed {
			secs := int(math.Ceil(d.RetryAfter.Seconds()))
			w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
