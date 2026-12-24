# feature-flag-service

A backend feature-flag / remote-config service, built incrementally as a daily practice project. Starts as a simple in-memory CRUD store and grows feature by feature — see [ROADMAP.md](ROADMAP.md) for what's done and what's next.

## Current features

- In-memory flag store: `Create`, `Get`, `Set`, `Delete`, `List`, `IsEnabled`
- Percentage-based rollouts: `SetRollout` + `IsEnabledFor(key, userID)` gives consistent per-user results
- Targeting rules: `AddRule` with `equals`/`ends_with`/`starts_with`/`contains` on user ID or arbitrary attributes (e.g. email domain), evaluated via `Evaluate(key, Context{...})`
- Multi-environment: `NewEnvironments()` gives independent dev/staging/prod stores; `Promote` copies a flag between them
- SQLite persistence: `OpenSQLite("flags.db")` returns a `SQLiteStore` with the same API as `Store`; both satisfy `FlagStore`
- HTTP API: `NewServer(envs)` exposes flag CRUD and an evaluate endpoint per environment (`go run ./cmd/server`)
- API key auth: scoped `read`/`write` keys via `Authenticator.Middleware` (Bearer or `X-API-Key`), enabled in the server with `FLAGS_API_KEYS`
- Audit log: every API change is recorded (actor, time, old/new state), queryable at `GET /v1/envs/{env}/audit`
- Webhooks: register URLs at `/v1/envs/{env}/webhooks` to get signed (HMAC-SHA256) `flag.changed` POSTs on every change, with async delivery and retries
- Caching: `NewCachedStore(store, ttl)` wraps any `FlagStore` with a read-through cache, invalidated on writes; the server enables it via `-cache-ttl`
- Client SDK: `client.New(...)` + `Enabled(ctx, key, EvalContext{...}, default)` evaluates over HTTP with a local TTL cache and stale-on-error fallback
- Scheduled changes: `POST /v1/envs/{env}/schedules {key, at, enabled?, rollout?}` flips a flag at a future time; list/get/cancel while pending, audited as `scheduler:<creator>`
- Flag dependencies: `SetRequires(key, []string{"other"})` (or `requires` in the API) makes a flag evaluate on only when its prerequisite flags are on for the same user; cycles and unknown prerequisites are rejected
- Bulk import/export: `GET /v1/envs/{env}/export?format=yaml` downloads an environment's flags; `POST .../import?mode=upsert|create_only&dry_run=true` applies a JSON/YAML document atomically (validated up front, dependencies in any order)
- Postgres backend: `OpenPostgres(dsn, schema)` returns a `PostgresStore` (same `FlagStore` API); run the server with `-store postgres -postgres-dsn ...` and each environment gets its own schema. Tests: set `FLAGS_TEST_POSTGRES_DSN` to run the Postgres integration tests
- Admin dashboard: open `/admin` in a browser to list, create, toggle, set rollout on and delete flags per environment (enter your API key if auth is enabled)
- Metrics: per-flag evaluation counts (enabled/disabled) at `GET /v1/envs/{env}/metrics` (JSON, `DELETE` to reset) and Prometheus-format `GET /metrics`
- Rate limiting: per-client token bucket (`NewRateLimiter(rate, burst).Middleware`), keyed by API key name (or client IP when auth is off); over-budget requests get `429` + `Retry-After`, and every response carries `X-RateLimit-Limit`/`-Remaining`. Enable with `-rate-limit` / `-rate-burst`
- Load testing: `go run ./cmd/loadtest` drives the evaluate endpoint (in-process server by default, or `-url` for a deployment) and reports throughput and p50/p90/p99 latency; Go benchmarks cover the evaluation hot paths (see [Benchmarks](#benchmarks))

## Usage

```go
store := flags.NewStore()
store.Create("new-checkout", false)
store.IsEnabled("new-checkout") // false

store.Set("new-checkout", true)
store.IsEnabled("new-checkout") // true

// Roll out to 25% of users, consistently per user ID
store.SetRollout("new-checkout", 25)
store.IsEnabledFor("new-checkout", "user-42")

// Always enable for a company email domain
store.AddRule("new-checkout", flags.Rule{Attribute: "email", Operator: flags.OpEndsWith, Values: []string{"@acme.com"}})
store.Evaluate("new-checkout", flags.Context{UserID: "u1", Attributes: map[string]string{"email": "a@acme.com"}}) // true

// Independent environments
envs := flags.NewEnvironments()
dev, _ := envs.Env(flags.EnvDev)
dev.Create("new-checkout", true)
envs.Promote("new-checkout", flags.EnvDev, flags.EnvProd)
```

## HTTP API

```
go run ./cmd/server -addr :8080
curl -X POST localhost:8080/v1/envs/dev/flags -d '{"key":"new-checkout","enabled":true,"rollout":25}'
curl -X POST localhost:8080/v1/envs/dev/flags/new-checkout/evaluate -d '{"user_id":"u1"}'
```

Routes: `GET/POST /v1/envs/{env}/flags`, `GET/PATCH/DELETE /v1/envs/{env}/flags/{key}`, `POST /v1/envs/{env}/flags/{key}/evaluate`, `GET/POST /v1/envs/{env}/schedules`, `GET/DELETE /v1/envs/{env}/schedules/{id}`, `GET /v1/envs/{env}/audit` (optional `key`, `actor`, `limit` filters; newest first).

### Auth

```
FLAGS_API_KEYS="ci:read:abc123,admin:write:s3cret" go run ./cmd/server
curl -H "Authorization: Bearer s3cret" localhost:8080/v1/envs/dev/flags
```

`read` keys can list/get/evaluate; `write` keys can also create/update/delete. Missing or invalid keys get 401, insufficient scope 403.

## Benchmarks

Numbers below are from a 4-vCPU Intel Xeon @ 2.3 GHz cloud VM (Go 1.27, linux/amd64) and are indicative only — rerun on your own hardware.

### Evaluation hot paths

```
go test -run '^$' -bench . -benchmem
```

| Benchmark | ns/op | allocs/op | Notes |
|---|---:|---:|---|
| `EvaluateMemory` | 158 | 1 | single goroutine, 100 flags, 50% rollout, 1/3 with a rule |
| `EvaluateMemoryParallel` | 123 | 1 | 4 goroutines (RWMutex read path) |
| `EvaluateCachedParallel` | 363 | 1 | `CachedStore` over memory, 4 goroutines |
| `EvaluateSQLite` | 20,479 | 38 | uncached SQLite read per evaluation |
| `EvaluateSQLiteCached` | 283 | 1 | `CachedStore` over SQLite — ~72x faster |
| `EvaluateEndpoint` | 6,242 | 44 | full HTTP handler (routing, JSON, metrics), no network, 4 goroutines |

Takeaways: the cache is what makes a database backend viable for reads (20 µs → 0.3 µs). In front of the in-memory store it adds overhead (its lock and key copy cost more than a map read), so it only pays off for SQLite/Postgres.

### End-to-end load test

```
go run ./cmd/loadtest -d 10s -c 32                 # in-process server, cache on
go run ./cmd/loadtest -d 10s -c 32 -cache-ttl -1s  # cache disabled
go run ./cmd/loadtest -url http://host:8080 -env dev -api-key KEY -seed -c 64 -d 30s
```

The load generator and server share the same 4 vCPUs over loopback, so absolute throughput is conservative; a 5 s run with 32 workers, 20 flags and 1,000 users (mix of plain, 50% rollout and rule-targeted flags) gave:

| Config | Throughput | p50 | p90 | p99 | Errors |
|---|---:|---:|---:|---:|---:|
| cache on | ~62,000 req/s | 361 µs | 1.02 ms | 2.43 ms | 0 |
| cache off (memory store) | ~63,700 req/s | 357 µs | 0.99 ms | 2.31 ms | 0 |

With the in-memory store the two are indistinguishable — HTTP and JSON handling dominate (~6 µs per request vs. ~0.15 µs per evaluation). `loadtest` exits non-zero if any request fails.

## Run the demo

```
go run ./cmd/demo
```

## Test

```
go test ./...
```
