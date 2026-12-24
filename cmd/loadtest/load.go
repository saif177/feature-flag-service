package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

// Config describes one load run against the evaluate endpoint.
type Config struct {
	BaseURL     string        // e.g. http://localhost:8080
	Env         string        // environment name
	APIKey      string        // optional
	Flags       []string      // flag keys to evaluate (round-robin)
	Users       int           // distinct user IDs to cycle through
	Concurrency int           // parallel workers
	Duration    time.Duration // run length (ignored if Requests > 0)
	Requests    int           // total requests (0 = run for Duration)
	Client      *http.Client  // optional; defaults to a pooled client
}

// Result summarizes a run.
type Result struct {
	Requests   int
	Errors     int // transport errors and non-2xx responses
	Elapsed    time.Duration
	Throughput float64 // successful requests per second
	Min, Mean  time.Duration
	P50, P90   time.Duration
	P99, Max   time.Duration
}

// Run drives cfg and returns aggregate latency/throughput figures.
func Run(ctx context.Context, cfg Config) (Result, error) {
	if len(cfg.Flags) == 0 {
		return Result{}, fmt.Errorf("at least one flag is required")
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.Users < 1 {
		cfg.Users = 1
	}
	if cfg.Requests <= 0 && cfg.Duration <= 0 {
		return Result{}, fmt.Errorf("set Requests or Duration")
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Transport: &http.Transport{
			MaxIdleConns:        cfg.Concurrency * 2,
			MaxIdleConnsPerHost: cfg.Concurrency * 2,
		}}
	}
	if cfg.Requests <= 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Duration)
		defer cancel()
	}

	var (
		mu      sync.Mutex
		next    int // request counter, guarded by mu
		samples = make([]time.Duration, 0, 1024)
		errs    int
		wg      sync.WaitGroup
	)
	claim := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if cfg.Requests > 0 && next >= cfg.Requests {
			return 0, false
		}
		n := next
		next++
		return n, true
	}

	start := time.Now()
	for w := 0; w < cfg.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local []time.Duration
			localErrs := 0
			for ctx.Err() == nil {
				n, ok := claim()
				if !ok {
					break
				}
				key := cfg.Flags[n%len(cfg.Flags)]
				body := fmt.Appendf(nil, `{"user_id":"user-%d"}`, n%cfg.Users)
				url := fmt.Sprintf("%s/v1/envs/%s/flags/%s/evaluate", cfg.BaseURL, cfg.Env, key)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
				if err != nil {
					localErrs++
					continue
				}
				if cfg.APIKey != "" {
					req.Header.Set("X-API-Key", cfg.APIKey)
				}
				t0 := time.Now()
				resp, err := client.Do(req)
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				d := time.Since(t0)
				if ctx.Err() != nil && err != nil {
					break // run ended mid-flight; don't count the aborted request
				}
				if err != nil || resp.StatusCode/100 != 2 {
					localErrs++
					continue
				}
				local = append(local, d)
			}
			mu.Lock()
			samples = append(samples, local...)
			errs += localErrs
			mu.Unlock()
		}()
	}
	wg.Wait()
	return summarize(samples, errs, time.Since(start)), nil
}

func summarize(samples []time.Duration, errs int, elapsed time.Duration) Result {
	r := Result{Requests: len(samples) + errs, Errors: errs, Elapsed: elapsed}
	if len(samples) == 0 {
		return r
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	var sum time.Duration
	for _, s := range samples {
		sum += s
	}
	r.Min, r.Max = samples[0], samples[len(samples)-1]
	r.Mean = sum / time.Duration(len(samples))
	r.P50, r.P90, r.P99 = percentile(samples, 50), percentile(samples, 90), percentile(samples, 99)
	if elapsed > 0 {
		r.Throughput = float64(len(samples)) / elapsed.Seconds()
	}
	return r
}

// percentile returns the nearest-rank p-th percentile of sorted samples.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(p/100*float64(len(sorted)) + 0.999999)
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// String renders the result as a small report.
func (r Result) String() string {
	return fmt.Sprintf("requests:   %d (%d errors)\nelapsed:    %s\nthroughput: %.0f req/s\nlatency:    min %s  mean %s  p50 %s  p90 %s  p99 %s  max %s",
		r.Requests, r.Errors, r.Elapsed.Round(time.Millisecond), r.Throughput,
		r.Min, r.Mean, r.P50, r.P90, r.P99, r.Max)
}
