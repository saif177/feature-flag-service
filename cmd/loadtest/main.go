// Command loadtest drives the evaluate endpoint and reports throughput and
// latency percentiles.
//
// By default it starts an in-process server on a loopback port, seeds it with
// -flags flags (a mix of plain, percentage-rollout and rule-targeted), and
// load-tests it, so `go run ./cmd/loadtest` works with no setup. To test a
// running deployment instead, pass -url (and -api-key / -env); the target must
// already contain flags named flag-0 ... flag-(N-1), or use -seed to create them.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	flags "github.com/saif177/feature-flag-service"
)

func main() {
	url := flag.String("url", "", "base URL of a running server (default: start one in-process)")
	env := flag.String("env", "dev", "environment to evaluate in")
	apiKey := flag.String("api-key", os.Getenv("FLAGS_LOAD_API_KEY"), "API key (write scope needed for -seed)")
	nFlags := flag.Int("flags", 20, "number of flags to evaluate")
	users := flag.Int("users", 1000, "distinct user IDs")
	conc := flag.Int("c", 32, "concurrent workers")
	dur := flag.Duration("d", 10*time.Second, "test duration")
	reqs := flag.Int("n", 0, "total requests (overrides -d when > 0)")
	seed := flag.Bool("seed", false, "create flags on the target first (implied for the in-process server)")
	cacheTTL := flag.Duration("cache-ttl", 30*time.Second, "in-process server: evaluation cache TTL (negative disables)")
	flag.Parse()

	base := *url
	if base == "" {
		envs := flags.NewEnvironments()
		srv := flags.NewServerFunc(func(name string) (flags.FlagStore, error) {
			st, err := envs.Env(name)
			if err != nil {
				return nil, err
			}
			if *cacheTTL < 0 {
				return st, nil
			}
			return flags.NewCachedStore(st, *cacheTTL), nil
		})
		ts := httptest.NewServer(srv)
		defer ts.Close()
		base = ts.URL
		*seed = true
		fmt.Printf("in-process server at %s (cache-ttl %s)\n", base, *cacheTTL)
	}

	names := FlagNames(*nFlags)
	if *seed {
		if err := Seed(base, *env, *apiKey, names); err != nil {
			log.Fatalf("seed: %v", err)
		}
	}

	res, err := Run(context.Background(), Config{
		BaseURL: base, Env: *env, APIKey: *apiKey, Flags: names,
		Users: *users, Concurrency: *conc, Duration: *dur, Requests: *reqs,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("concurrency %d, %d flags, %d users\n%s\n", *conc, *nFlags, *users, res)
	if res.Errors > 0 {
		os.Exit(1)
	}
}

// FlagNames returns the flag keys the load test uses.
func FlagNames(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("flag-%d", i)
	}
	return out
}

// Seed creates the named flags: every third flag is fully on, every third a
// 50% rollout, and the rest a 100% flag with an email-domain targeting rule.
func Seed(base, env, apiKey string, names []string) error {
	for i, name := range names {
		var body string
		switch i % 3 {
		case 0:
			body = fmt.Sprintf(`{"key":%q,"enabled":true}`, name)
		case 1:
			body = fmt.Sprintf(`{"key":%q,"enabled":true,"rollout":50}`, name)
		default:
			body = fmt.Sprintf(`{"key":%q,"enabled":true,"rollout":10,"rules":[{"attribute":"email","operator":"ends_with","values":["@acme.com"]}]}`, name)
		}
		req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/v1/envs/%s/flags", base, env), bytes.NewBufferString(body))
		if err != nil {
			return err
		}
		if apiKey != "" {
			req.Header.Set("X-API-Key", apiKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
			return fmt.Errorf("creating %s: HTTP %d", name, resp.StatusCode)
		}
	}
	return nil
}
