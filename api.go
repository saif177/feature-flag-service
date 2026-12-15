package flags

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Server is the HTTP API over a set of environments. Routes:
//
//	GET    /v1/envs/{env}/flags                    list flags
//	POST   /v1/envs/{env}/flags                    create a flag
//	GET    /v1/envs/{env}/flags/{key}              fetch a flag
//	PATCH  /v1/envs/{env}/flags/{key}              update enabled/rollout/rules
//	DELETE /v1/envs/{env}/flags/{key}              delete a flag
//	POST   /v1/envs/{env}/flags/{key}/evaluate     evaluate for a user context
//	GET    /v1/envs/{env}/export                   download flags (?format=json|yaml)
//	POST   /v1/envs/{env}/import                   bulk apply a document (?format=&mode=upsert|create_only&dry_run=)
//	GET    /v1/envs/{env}/audit                    change history (?key=&actor=&limit=)
//	GET    /v1/envs/{env}/schedules[?status=]      list scheduled flag changes
//	POST   /v1/envs/{env}/schedules                schedule {key, at, enabled?, rollout?}
//	GET    /v1/envs/{env}/schedules/{id}           get one scheduled change
//	DELETE /v1/envs/{env}/schedules/{id}           cancel a pending change
//	GET    /v1/envs/{env}/webhooks                 list webhooks for an env
//	POST   /v1/envs/{env}/webhooks                 register {url, events?, secret?, all_envs?}
//	DELETE /v1/envs/{env}/webhooks/{id}            remove a webhook
//
// Registered webhooks receive a signed POST for each audited change.
//
// Every successful create/update/delete is recorded in the server's AuditLog
// with the authenticated key name as the actor.
type Server struct {
	resolve func(env string) (FlagStore, error)
	mux     *http.ServeMux
	audit   *AuditLog
	hooks   *Webhooks
	sched   *Scheduler
	metrics *Metrics
}

// Scheduler returns the scheduled-change runner. Start it with
// Scheduler().Run(ctx, interval), or drive it manually with RunDue in tests.
func (s *Server) Scheduler() *Scheduler { return s.sched }

// Webhooks returns the webhook registry/dispatcher. Call Close on it when
// shutting down to flush pending deliveries.
func (s *Server) Webhooks() *Webhooks { return s.hooks }

// Audit returns the log of changes made through this server.
func (s *Server) Audit() *AuditLog { return s.audit }

// NewServer serves the in-memory stores held by envs.
func NewServer(envs *Environments) *Server {
	return NewServerFunc(func(name string) (FlagStore, error) {
		st, err := envs.Env(name)
		if err != nil {
			return nil, err
		}
		return st, nil
	})
}

// NewServerFunc serves whatever store resolve returns for an environment name,
// allowing any FlagStore backend (e.g. SQLiteStore). resolve must return
// ErrUnknownEnvironment for names it doesn't know.
func NewServerFunc(resolve func(env string) (FlagStore, error)) *Server {
	s := &Server{resolve: resolve, mux: http.NewServeMux(), audit: NewAuditLog(0), hooks: NewWebhooks(WebhookOptions{}), metrics: NewMetrics()}
	s.sched = NewScheduler(s.applyScheduled)
	s.mux.HandleFunc("GET /v1/envs/{env}/flags", s.handle(s.list))
	s.mux.HandleFunc("POST /v1/envs/{env}/flags", s.handle(s.create))
	s.mux.HandleFunc("GET /v1/envs/{env}/flags/{key}", s.handle(s.get))
	s.mux.HandleFunc("PATCH /v1/envs/{env}/flags/{key}", s.handle(s.update))
	s.mux.HandleFunc("DELETE /v1/envs/{env}/flags/{key}", s.handle(s.remove))
	s.mux.HandleFunc("POST /v1/envs/{env}/flags/{key}/evaluate", s.handle(s.evaluate))
	s.mux.HandleFunc("GET /v1/envs/{env}/export", s.handle(s.export))
	s.mux.HandleFunc("POST /v1/envs/{env}/import", s.handle(s.importFlags))
	s.mux.HandleFunc("GET /v1/envs/{env}/audit", s.handle(s.auditList))
	s.mux.HandleFunc("GET /v1/envs/{env}/schedules", s.handle(s.scheduleList))
	s.mux.HandleFunc("POST /v1/envs/{env}/schedules", s.handle(s.scheduleCreate))
	s.mux.HandleFunc("GET /v1/envs/{env}/schedules/{id}", s.handle(s.scheduleGet))
	s.mux.HandleFunc("DELETE /v1/envs/{env}/schedules/{id}", s.handle(s.scheduleCancel))
	s.mux.HandleFunc("GET /v1/envs/{env}/webhooks", s.handle(s.webhookList))
	s.mux.HandleFunc("POST /v1/envs/{env}/webhooks", s.handle(s.webhookCreate))
	s.mux.HandleFunc("DELETE /v1/envs/{env}/webhooks/{id}", s.handle(s.webhookDelete))
	s.mux.HandleFunc("GET /v1/envs/{env}/metrics", s.handle(s.metricsList))
	s.mux.HandleFunc("DELETE /v1/envs/{env}/metrics", s.handle(s.metricsReset))
	s.mux.HandleFunc("GET /metrics", s.prometheus)
	s.mux.HandleFunc("GET "+adminPath, s.adminPage)
	s.mux.HandleFunc("GET "+adminPath+"/", s.adminPage)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// JSON wire types.
type ruleJSON struct {
	Attribute string   `json:"attribute"`
	Operator  Operator `json:"operator"`
	Values    []string `json:"values"`
}

func (r ruleJSON) rule() Rule {
	return Rule{Attribute: r.Attribute, Operator: r.Operator, Values: r.Values}
}

type flagJSON struct {
	Key      string     `json:"key"`
	Enabled  bool       `json:"enabled"`
	Rollout  int        `json:"rollout"`
	Rules    []ruleJSON `json:"rules"`
	Requires []string   `json:"requires"`
}

func toFlagJSON(f Flag) flagJSON {
	out := flagJSON{Key: f.Key, Enabled: f.Enabled, Rollout: f.Rollout, Rules: []ruleJSON{}, Requires: append([]string{}, f.Requires...)}
	for _, r := range f.Rules {
		out.Rules = append(out.Rules, ruleJSON{r.Attribute, r.Operator, r.Values})
	}
	return out
}

type createRequest struct {
	Key      string     `json:"key"`
	Enabled  bool       `json:"enabled"`
	Rollout  *int       `json:"rollout"`
	Rules    []ruleJSON `json:"rules"`
	Requires []string   `json:"requires"`
}

type updateRequest struct {
	Enabled  *bool       `json:"enabled"`
	Rollout  *int        `json:"rollout"`
	Rules    *[]ruleJSON `json:"rules"`    // when present, replaces all rules
	Requires *[]string   `json:"requires"` // when present, replaces all prerequisites
}

type evaluateRequest struct {
	UserID     string            `json:"user_id"`
	Attributes map[string]string `json:"attributes"`
}

type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

type handlerFunc func(w http.ResponseWriter, r *http.Request, st FlagStore) error

// handle resolves the environment, runs h, and maps errors to JSON responses.
func (s *Server) handle(h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st, err := s.resolve(r.PathValue("env"))
		if err == nil {
			err = h(w, r, st)
		}
		if err != nil {
			writeError(w, err)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		status = ae.status
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrUnknownEnvironment):
		status = http.StatusNotFound
	case errors.Is(err, ErrAlreadyExists), errors.Is(err, ErrNotPending):
		status = http.StatusConflict
	case errors.Is(err, ErrInvalidPercentage), errors.Is(err, ErrInvalidRule), errors.Is(err, ErrInvalidDependency), errors.Is(err, ErrDependencyCycle), errors.Is(err, ErrInvalidWebhook), errors.Is(err, ErrInvalidSchedule), errors.Is(err, ErrInvalidConfig):
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &apiError{http.StatusBadRequest, "invalid JSON body: " + err.Error()}
	}
	return nil
}

func validateRollout(p *int) error {
	if p != nil && (*p < 0 || *p > 100) {
		return ErrInvalidPercentage
	}
	return nil
}

func validateRules(rs []ruleJSON) error {
	for _, rj := range rs {
		if err := rj.rule().validate(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) list(w http.ResponseWriter, _ *http.Request, st FlagStore) error {
	fl := st.List()
	sort.Slice(fl, func(i, j int) bool { return fl[i].Key < fl[j].Key })
	out := make([]flagJSON, 0, len(fl))
	for _, f := range fl {
		out = append(out, toFlagJSON(f))
	}
	writeJSON(w, http.StatusOK, map[string]any{"flags": out})
	return nil
}

func (s *Server) create(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	var req createRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if req.Key == "" {
		return &apiError{http.StatusBadRequest, "key is required"}
	}
	if err := validateRollout(req.Rollout); err != nil {
		return err
	}
	if err := validateRules(req.Rules); err != nil {
		return err
	}
	if err := st.Create(req.Key, req.Enabled); err != nil {
		return err
	}
	if req.Rollout != nil {
		if err := st.SetRollout(req.Key, *req.Rollout); err != nil {
			return err
		}
	}
	for _, rj := range req.Rules {
		if err := st.AddRule(req.Key, rj.rule()); err != nil {
			return err
		}
	}
	if len(req.Requires) > 0 {
		if err := st.SetRequires(req.Key, req.Requires); err != nil {
			// Don't leave a half-configured flag behind.
			_ = st.Delete(req.Key)
			return err
		}
	}
	s.recordChange(r, ActionCreate, req.Key, nil, st)
	return s.respondFlag(w, st, req.Key, http.StatusCreated)
}

func (s *Server) respondFlag(w http.ResponseWriter, st FlagStore, key string, status int) error {
	f, err := st.Get(key)
	if err != nil {
		return err
	}
	writeJSON(w, status, toFlagJSON(f))
	return nil
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	return s.respondFlag(w, st, r.PathValue("key"), http.StatusOK)
}

func (s *Server) update(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	key := r.PathValue("key")
	var req updateRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	before, err := st.Get(key)
	if err != nil {
		return err
	}
	// Validate everything up front so a bad request changes nothing.
	if err := validateRollout(req.Rollout); err != nil {
		return err
	}
	if req.Rules != nil {
		if err := validateRules(*req.Rules); err != nil {
			return err
		}
	}
	if req.Requires != nil {
		if err := validateRequires(st.Get, key, *req.Requires); err != nil {
			return err
		}
	}
	if req.Enabled != nil {
		if err := st.Set(key, *req.Enabled); err != nil {
			return err
		}
	}
	if req.Rollout != nil {
		if err := st.SetRollout(key, *req.Rollout); err != nil {
			return err
		}
	}
	if req.Rules != nil {
		if err := st.ClearRules(key); err != nil {
			return err
		}
		for _, rj := range *req.Rules {
			if err := st.AddRule(key, rj.rule()); err != nil {
				return err
			}
		}
	}
	if req.Requires != nil {
		if err := st.SetRequires(key, *req.Requires); err != nil {
			return err
		}
	}
	s.recordChange(r, ActionUpdate, key, &before, st)
	return s.respondFlag(w, st, key, http.StatusOK)
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	key := r.PathValue("key")
	before, err := st.Get(key)
	if err != nil {
		return err
	}
	if err := st.Delete(key); err != nil {
		return err
	}
	s.recordChange(r, ActionDelete, key, &before, st)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) evaluate(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	key := r.PathValue("key")
	var req evaluateRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if _, err := st.Get(key); err != nil {
		return err
	}
	on := st.Evaluate(key, Context{UserID: req.UserID, Attributes: req.Attributes})
	s.metrics.RecordEvaluation(r.PathValue("env"), key, on)
	writeJSON(w, http.StatusOK, map[string]any{"key": key, "enabled": on})
	return nil
}

// recordChange logs a change to key. old is the state before (nil for
// creates); the after state is read back from st (nil if the flag is gone).
func (s *Server) recordChange(r *http.Request, action, key string, old *Flag, st FlagStore) {
	var after *Flag
	if f, err := st.Get(key); err == nil {
		after = &f
	}
	e := s.audit.Record(ActorFrom(r.Context()), r.PathValue("env"), key, action, old, after)
	s.hooks.Dispatch(e)
}

type webhookRequest struct {
	URL     string   `json:"url"`
	Events  []string `json:"events"`
	Secret  string   `json:"secret"`
	AllEnvs bool     `json:"all_envs"` // deliver changes from every environment
}

func (s *Server) webhookList(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": s.hooks.List(r.PathValue("env"))})
	return nil
}

func (s *Server) webhookCreate(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	var req webhookRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	h := Webhook{URL: req.URL, Events: req.Events, Secret: req.Secret}
	if !req.AllEnvs {
		h.Env = r.PathValue("env")
	}
	h, err := s.hooks.Register(h)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, h)
	return nil
}

func (s *Server) webhookDelete(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	if !s.hooks.Delete(r.PathValue("id")) {
		return ErrNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) auditList(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	q := AuditQuery{
		Env:   r.PathValue("env"),
		Key:   r.URL.Query().Get("key"),
		Actor: r.URL.Query().Get("actor"),
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return &apiError{http.StatusBadRequest, "limit must be a positive integer"}
		}
		q.Limit = n
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": s.audit.Query(q)})
	return nil
}

type scheduleRequest struct {
	Key     string `json:"key"`
	At      string `json:"at"` // RFC 3339
	Enabled *bool  `json:"enabled"`
	Rollout *int   `json:"rollout"`
}

func (s *Server) scheduleCreate(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	var req scheduleRequest
	if err := decode(w, r, &req); err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339, req.At)
	if err != nil {
		return &apiError{http.StatusBadRequest, "at must be an RFC 3339 timestamp"}
	}
	if _, err := st.Get(req.Key); err != nil {
		return err
	}
	c, err := s.sched.Add(ScheduledChange{
		Env: r.PathValue("env"), Key: req.Key, At: at,
		Enabled: req.Enabled, Rollout: req.Rollout, CreatedBy: ActorFrom(r.Context()),
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, c)
	return nil
}

func (s *Server) scheduleList(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	writeJSON(w, http.StatusOK, map[string]any{"schedules": s.sched.List(r.PathValue("env"), r.URL.Query().Get("status"))})
	return nil
}

func (s *Server) scheduleGet(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	c, err := s.sched.Get(r.PathValue("env"), r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, c)
	return nil
}

func (s *Server) scheduleCancel(w http.ResponseWriter, r *http.Request, _ FlagStore) error {
	c, err := s.sched.Cancel(r.PathValue("env"), r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, c)
	return nil
}

// applyScheduled performs a due scheduled change against its environment's
// store, recording it in the audit log (actor "scheduler:<creator>") and
// dispatching webhooks like any API-made change.
func (s *Server) applyScheduled(c ScheduledChange) error {
	st, err := s.resolve(c.Env)
	if err != nil {
		return err
	}
	before, err := st.Get(c.Key)
	if err != nil {
		return err
	}
	if c.Enabled != nil {
		if err := st.Set(c.Key, *c.Enabled); err != nil {
			return err
		}
	}
	if c.Rollout != nil {
		if err := st.SetRollout(c.Key, *c.Rollout); err != nil {
			return err
		}
	}
	var after *Flag
	if f, err := st.Get(c.Key); err == nil {
		after = &f
	}
	e := s.audit.Record("scheduler:"+c.CreatedBy, c.Env, c.Key, ActionUpdate, &before, after)
	s.hooks.Dispatch(e)
	return nil
}

// export serves the environment's flags as a JSON (default) or YAML document.
func (s *Server) export(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	format, err := ParseFormat(r.URL.Query().Get("format"))
	if err != nil {
		return &apiError{http.StatusBadRequest, err.Error()}
	}
	var buf bytes.Buffer
	if err := Export(st).Encode(&buf, format); err != nil {
		return err
	}
	if format == FormatYAML {
		w.Header().Set("Content-Type", "application/yaml")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-flags.%s"`, r.PathValue("env"), format))
	_, err = w.Write(buf.Bytes())
	return err
}

// importFlags applies an uploaded configuration document. Query parameters:
// format=json|yaml (default: from Content-Type, else json),
// mode=upsert|create_only, dry_run=true.
func (s *Server) importFlags(w http.ResponseWriter, r *http.Request, st FlagStore) error {
	q := r.URL.Query()
	fs := q.Get("format")
	if fs == "" && (strings.Contains(r.Header.Get("Content-Type"), "yaml")) {
		fs = "yaml"
	}
	format, err := ParseFormat(fs)
	if err != nil {
		return &apiError{http.StatusBadRequest, err.Error()}
	}
	dry, err := strconv.ParseBool(cmpOr(q.Get("dry_run"), "false"))
	if err != nil {
		return &apiError{http.StatusBadRequest, "dry_run must be true or false"}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	cfg, err := DecodeConfig(r.Body, format)
	if err != nil {
		return err
	}
	before := map[string]Flag{}
	for _, f := range st.List() {
		before[f.Key] = f
	}
	res, err := Import(st, cfg, ImportOptions{Mode: ImportMode(q.Get("mode")), DryRun: dry})
	if err != nil {
		return err
	}
	if !dry {
		for _, k := range res.Created {
			s.recordChange(r, ActionCreate, k, nil, st)
		}
		for _, k := range res.Updated {
			b := before[k]
			s.recordChange(r, ActionUpdate, k, &b, st)
		}
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

func cmpOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
