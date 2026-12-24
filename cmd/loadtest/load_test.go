package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	flags "github.com/saif177/feature-flag-service"
)

func TestPercentile(t *testing.T) {
	var s []time.Duration
	for i := 1; i <= 100; i++ {
		s = append(s, time.Duration(i)*time.Millisecond)
	}
	for p, want := range map[float64]time.Duration{50: 50 * time.Millisecond, 90: 90 * time.Millisecond, 99: 99 * time.Millisecond, 100: 100 * time.Millisecond} {
		if got := percentile(s, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if percentile(nil, 50) != 0 {
		t.Error("empty percentile should be 0")
	}
}

func TestRunAgainstRealServer(t *testing.T) {
	ts := httptest.NewServer(flags.NewServer(flags.NewEnvironments()))
	defer ts.Close()

	names := FlagNames(6)
	if err := Seed(ts.URL, "dev", "", names); err != nil {
		t.Fatal(err)
	}
	if err := Seed(ts.URL, "dev", "", names); err != nil { // idempotent (409 tolerated)
		t.Fatalf("re-seed: %v", err)
	}

	res, err := Run(context.Background(), Config{BaseURL: ts.URL, Env: "dev", Flags: names, Users: 50, Concurrency: 4, Requests: 200})
	if err != nil {
		t.Fatal(err)
	}
	if res.Requests != 200 || res.Errors != 0 {
		t.Fatalf("got %d requests, %d errors; want 200, 0", res.Requests, res.Errors)
	}
	if res.Throughput <= 0 || res.P50 <= 0 || res.P99 < res.P50 || res.Max < res.P99 {
		t.Fatalf("implausible result: %+v", res)
	}
}

func TestRunCountsErrorsAndHonoursDuration(t *testing.T) {
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer ts.Close()

	res, err := Run(context.Background(), Config{BaseURL: ts.URL, Env: "dev", Flags: []string{"a"}, Concurrency: 2, Duration: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if res.Errors == 0 || res.Errors != res.Requests || int64(res.Requests) > hits.Load() {
		t.Fatalf("errors=%d requests=%d hits=%d", res.Errors, res.Requests, hits.Load())
	}
	if res.Elapsed < 90*time.Millisecond || res.Elapsed > 2*time.Second {
		t.Fatalf("elapsed %v not near 100ms", res.Elapsed)
	}
}

func TestRunValidatesConfig(t *testing.T) {
	if _, err := Run(context.Background(), Config{Requests: 1}); err == nil {
		t.Error("expected error without flags")
	}
	if _, err := Run(context.Background(), Config{Flags: []string{"a"}}); err == nil {
		t.Error("expected error without Requests or Duration")
	}
}
