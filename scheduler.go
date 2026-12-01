package flags

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Statuses of a ScheduledChange.
const (
	SchedPending   = "pending"
	SchedApplied   = "applied"
	SchedFailed    = "failed"
	SchedCancelled = "cancelled"
)

// ErrInvalidSchedule is returned for schedules with no change, a bad rollout,
// or a time that is not in the future.
var ErrInvalidSchedule = errors.New("invalid schedule")

// ErrNotPending is returned when cancelling a change that already ran or was
// cancelled.
var ErrNotPending = errors.New("scheduled change is not pending")

// ScheduledChange is a flag update to apply at a future time. Enabled and/or
// Rollout are set; nil fields are left untouched when it runs.
type ScheduledChange struct {
	ID        string     `json:"id"`
	Env       string     `json:"env"`
	Key       string     `json:"key"`
	Enabled   *bool      `json:"enabled,omitempty"`
	Rollout   *int       `json:"rollout,omitempty"`
	At        time.Time  `json:"at"`
	CreatedBy string     `json:"created_by"`
	Status    string     `json:"status"`
	Error     string     `json:"error,omitempty"`
	AppliedAt *time.Time `json:"applied_at,omitempty"`
}

// Scheduler holds pending flag changes and applies them once due. It is
// storage-agnostic: apply performs the actual write (the Server wires it to
// the environment's store plus audit/webhooks).
type Scheduler struct {
	mu     sync.Mutex
	items  []*ScheduledChange
	nextID int
	now    func() time.Time
	apply  func(ScheduledChange) error
}

// NewScheduler returns a Scheduler that calls apply for each due change.
func NewScheduler(apply func(ScheduledChange) error) *Scheduler {
	return &Scheduler{now: time.Now, nextID: 1, apply: apply}
}

// Add validates and stores a pending change. At must be in the future.
func (s *Scheduler) Add(c ScheduledChange) (ScheduledChange, error) {
	if c.Key == "" || c.Env == "" || (c.Enabled == nil && c.Rollout == nil) {
		return ScheduledChange{}, ErrInvalidSchedule
	}
	if err := validateRollout(c.Rollout); err != nil {
		return ScheduledChange{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !c.At.After(s.now()) {
		return ScheduledChange{}, ErrInvalidSchedule
	}
	c.ID = "sch_" + strconv.Itoa(s.nextID)
	s.nextID++
	c.At = c.At.UTC()
	c.Status = SchedPending
	c.Error, c.AppliedAt = "", nil
	s.items = append(s.items, &c)
	return cloneChange(c), nil
}

// List returns changes for env (all envs if empty), optionally filtered by
// status (empty = all), ordered by scheduled time.
func (s *Scheduler) List(env, status string) []ScheduledChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ScheduledChange{}
	for _, c := range s.items {
		if (env == "" || c.Env == env) && (status == "" || c.Status == status) {
			out = append(out, cloneChange(*c))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// Get returns one change by ID within env.
func (s *Scheduler) Get(env, id string) (ScheduledChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.items {
		if c.ID == id && c.Env == env {
			return cloneChange(*c), nil
		}
	}
	return ScheduledChange{}, ErrNotFound
}

// Cancel marks a pending change cancelled.
func (s *Scheduler) Cancel(env, id string) (ScheduledChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.items {
		if c.ID == id && c.Env == env {
			if c.Status != SchedPending {
				return ScheduledChange{}, ErrNotPending
			}
			c.Status = SchedCancelled
			return cloneChange(*c), nil
		}
	}
	return ScheduledChange{}, ErrNotFound
}

// RunDue applies every pending change whose time is <= now, oldest first, and
// returns how many were attempted. A failing change is marked failed (it is
// not retried) and does not stop the others.
func (s *Scheduler) RunDue(now time.Time) int {
	s.mu.Lock()
	var due []*ScheduledChange
	for _, c := range s.items {
		if c.Status == SchedPending && !c.At.After(now) {
			// Claim it so a concurrent RunDue can't apply it twice.
			c.Status = "running"
			due = append(due, c)
		}
	}
	s.mu.Unlock()

	sort.SliceStable(due, func(i, j int) bool { return due[i].At.Before(due[j].At) })
	for _, c := range due {
		s.mu.Lock()
		snap := cloneChange(*c)
		s.mu.Unlock()
		err := s.apply(snap)

		s.mu.Lock()
		t := now.UTC()
		c.AppliedAt = &t
		if err != nil {
			c.Status, c.Error = SchedFailed, err.Error()
		} else {
			c.Status = SchedApplied
		}
		s.mu.Unlock()
	}
	return len(due)
}

// Run calls RunDue every interval until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RunDue(s.now())
		}
	}
}

func cloneChange(c ScheduledChange) ScheduledChange {
	if c.Enabled != nil {
		v := *c.Enabled
		c.Enabled = &v
	}
	if c.Rollout != nil {
		v := *c.Rollout
		c.Rollout = &v
	}
	if c.AppliedAt != nil {
		v := *c.AppliedAt
		c.AppliedAt = &v
	}
	return c
}
