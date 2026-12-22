// Command server runs the feature-flag HTTP API on -addr (default :8080).
//
// Authentication is enabled by setting FLAGS_API_KEYS to a comma-separated
// list of name:scope:key entries (scope is "read" or "write"), e.g.
//
//	FLAGS_API_KEYS="ci:read:abc123,admin:write:s3cret"
//
// Clients send the key as "Authorization: Bearer <key>" or "X-API-Key: <key>".
// Storage is in-memory by default; -store=postgres -postgres-dsn=... (or
// FLAGS_POSTGRES_DSN) persists each environment in its own Postgres schema.
//
// Rate limiting is off by default; -rate-limit=50 -rate-burst=100 allows each
// API key (or client IP, when auth is off) 50 req/s with bursts of 100, after
// which the API answers 429 with Retry-After.
//
// If unset, the API is open (suitable for local development only).
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	flags "github.com/saif177/feature-flag-service"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	cacheTTL := flag.Duration("cache-ttl", 30*time.Second, "TTL for the evaluation cache; 0 caches until a write invalidates, negative disables")
	schedTick := flag.Duration("schedule-tick", time.Second, "how often to check for due scheduled flag changes")
	pgStores := map[string]*flags.PostgresStore{}
	storage := flag.String("store", "memory", `storage backend: "memory" or "postgres"`)
	pgDSN := flag.String("postgres-dsn", os.Getenv("FLAGS_POSTGRES_DSN"), "Postgres connection string (or FLAGS_POSTGRES_DSN); each environment gets its own schema")
	rateLimit := flag.Float64("rate-limit", 0, "per-client sustained requests/second (per API key, or per IP when auth is off); 0 disables")
	rateBurst := flag.Int("rate-burst", 0, "per-client burst size (default: max(1, 2x -rate-limit))")
	flag.Parse()

	envs := flags.NewEnvironments()
	// open returns the (uncached) store for an environment.
	open := func(name string) (flags.FlagStore, error) { return envs.Env(name) }
	switch *storage {
	case "memory":
	case "postgres":
		if *pgDSN == "" {
			log.Fatal("-store=postgres requires -postgres-dsn or FLAGS_POSTGRES_DSN")
		}
		known := map[string]bool{}
		for _, n := range envs.Names() {
			st, err := flags.OpenPostgres(*pgDSN, n)
			if err != nil {
				log.Fatalf("postgres env %q: %v", n, err)
			}
			defer st.Close()
			pgStores[n] = st
			known[n] = true
		}
		open = func(name string) (flags.FlagStore, error) {
			if st, ok := pgStores[name]; ok {
				return st, nil
			}
			return nil, flags.ErrUnknownEnvironment
		}
		log.Printf("using Postgres storage (%d environments)", len(known))
	default:
		log.Fatalf("unknown -store %q (want memory or postgres)", *storage)
	}

	var mu sync.Mutex
	cached := map[string]flags.FlagStore{}
	srv := flags.NewServerFunc(func(name string) (flags.FlagStore, error) {
		mu.Lock()
		defer mu.Unlock()
		if c, ok := cached[name]; ok {
			return c, nil
		}
		st, err := open(name)
		if err != nil {
			return nil, err
		}
		if *cacheTTL >= 0 {
			st = flags.NewCachedStore(st, *cacheTTL)
		}
		cached[name] = st
		return st, nil
	})
	defer srv.Webhooks().Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go srv.Scheduler().Run(ctx, *schedTick)
	var handler http.Handler = srv
	if *rateLimit > 0 {
		burst := *rateBurst
		if burst <= 0 {
			burst = max(1, int(2**rateLimit))
		}
		handler = flags.NewRateLimiter(*rateLimit, burst).Middleware(handler)
		log.Printf("rate limiting enabled (%.4g req/s, burst %d per client)", *rateLimit, burst)
	}
	if spec := os.Getenv("FLAGS_API_KEYS"); spec != "" {
		keys, err := flags.ParseAPIKeys(spec)
		if err != nil {
			log.Fatal(err)
		}
		auth, err := flags.NewAuthenticator(keys...)
		if err != nil {
			log.Fatal(err)
		}
		handler = auth.Middleware(handler)
		log.Printf("API key auth enabled (%d keys)", len(keys))
	} else {
		log.Printf("WARNING: FLAGS_API_KEYS not set; API is unauthenticated")
	}
	log.Printf("feature-flag-service listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, handler))
}
