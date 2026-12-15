package flags

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

// EvalCount is the number of evaluations of one flag, split by result.
type EvalCount struct {
	Key      string    `json:"key"`
	Total    uint64    `json:"total"`
	Enabled  uint64    `json:"enabled"`
	Disabled uint64    `json:"disabled"`
	Last     time.Time `json:"last_evaluated_at"`
}

// Metrics counts flag evaluations per environment and flag. It is safe for
// concurrent use. Only evaluations of flags that exist are recorded, so the
// number of series is bounded by the number of real flags.
type Metrics struct {
	mu    sync.Mutex
	now   func() time.Time
	start time.Time
	envs  map[string]map[string]*EvalCount
}

// NewMetrics returns an empty counter set.
func NewMetrics() *Metrics {
	return &Metrics{now: time.Now, start: time.Now(), envs: map[string]map[string]*EvalCount{}}
}

// RecordEvaluation counts one evaluation of key in env with the given result.
func (m *Metrics) RecordEvaluation(env, key string, enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	flagsByKey := m.envs[env]
	if flagsByKey == nil {
		flagsByKey = map[string]*EvalCount{}
		m.envs[env] = flagsByKey
	}
	c := flagsByKey[key]
	if c == nil {
		c = &EvalCount{Key: key}
		flagsByKey[key] = c
	}
	c.Total++
	if enabled {
		c.Enabled++
	} else {
		c.Disabled++
	}
	c.Last = m.now().UTC()
}

// Snapshot returns the counts for env sorted by key (empty, non-nil if none).
func (m *Metrics) Snapshot(env string) []EvalCount {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]EvalCount, 0, len(m.envs[env]))
	for _, c := range m.envs[env] {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Reset clears the counts for env.
func (m *Metrics) Reset(env string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.envs, env)
}

// WritePrometheus writes all counters in the Prometheus text exposition format.
func (m *Metrics) WritePrometheus(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	envNames := make([]string, 0, len(m.envs))
	for e := range m.envs {
		envNames = append(envNames, e)
	}
	sort.Strings(envNames)
	fmt.Fprintln(w, "# HELP flag_evaluations_total Flag evaluations by environment, flag and result.")
	fmt.Fprintln(w, "# TYPE flag_evaluations_total counter")
	for _, e := range envNames {
		keys := make([]string, 0, len(m.envs[e]))
		for k := range m.envs[e] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			c := m.envs[e][k]
			fmt.Fprintf(w, "flag_evaluations_total{env=%q,flag=%q,result=\"enabled\"} %d\n", e, k, c.Enabled)
			fmt.Fprintf(w, "flag_evaluations_total{env=%q,flag=%q,result=\"disabled\"} %d\n", e, k, c.Disabled)
		}
	}
	fmt.Fprintln(w, "# HELP flag_service_uptime_seconds Seconds since the metrics collector started.")
	fmt.Fprintln(w, "# TYPE flag_service_uptime_seconds gauge")
	fmt.Fprintf(w, "flag_service_uptime_seconds %.0f\n", m.now().Sub(m.start).Seconds())
}

// Metrics returns the evaluation counters for this server.
func (s *Server) Metrics() *Metrics { return s.metrics }

// metricsList serves GET /v1/envs/{env}/metrics.
func (s *Server) metricsList(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	env := r.PathValue("env")
	counts := s.metrics.Snapshot(env)
	var total uint64
	for _, c := range counts {
		total += c.Total
	}
	writeJSON(w, http.StatusOK, map[string]any{"env": env, "total": total, "flags": counts})
	return nil
}

// metricsReset serves DELETE /v1/envs/{env}/metrics.
func (s *Server) metricsReset(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	s.metrics.Reset(r.PathValue("env"))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// prometheus serves GET /metrics in the Prometheus text format.
func (s *Server) prometheus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.WritePrometheus(w)
}
