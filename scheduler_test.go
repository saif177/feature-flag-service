package flags

import (
	"errors"
	"testing"
	"time"
)

func boolp(b bool) *bool { return &b }
func intp(i int) *int    { return &i }

func TestSchedulerRunDueAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var applied []string
	sc := NewScheduler(func(c ScheduledChange) error {
		if c.Key == "bad" {
			return ErrNotFound
		}
		applied = append(applied, c.ID)
		return nil
	})
	sc.now = func() time.Time { return now }

	for _, c := range []ScheduledChange{
		{Env: "dev", Key: "a", At: now.Add(time.Hour)},                        // no change
		{Env: "dev", Key: "a", At: now.Add(-time.Hour), Enabled: boolp(true)}, // past
		{Env: "dev", Key: "a", At: now.Add(time.Hour), Rollout: intp(101)},    // bad rollout
	} {
		if _, err := sc.Add(c); err == nil {
			t.Fatalf("Add(%+v) succeeded, want error", c)
		}
	}

	late, _ := sc.Add(ScheduledChange{Env: "dev", Key: "a", At: now.Add(2 * time.Hour), Enabled: boolp(true)})
	early, _ := sc.Add(ScheduledChange{Env: "dev", Key: "a", At: now.Add(time.Hour), Rollout: intp(10)})
	bad, _ := sc.Add(ScheduledChange{Env: "dev", Key: "bad", At: now.Add(time.Hour), Enabled: boolp(false)})
	cancelled, _ := sc.Add(ScheduledChange{Env: "dev", Key: "a", At: now.Add(time.Hour), Enabled: boolp(false)})
	if _, err := sc.Cancel("dev", cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Cancel("dev", cancelled.ID); !errors.Is(err, ErrNotPending) {
		t.Fatalf("double cancel = %v", err)
	}

	if n := sc.RunDue(now); n != 0 {
		t.Fatalf("nothing due yet, ran %d", n)
	}
	if n := sc.RunDue(now.Add(90 * time.Minute)); n != 2 {
		t.Fatalf("ran %d, want 2", n)
	}
	if len(applied) != 1 || applied[0] != early.ID {
		t.Fatalf("applied = %v", applied)
	}
	if c, _ := sc.Get("dev", bad.ID); c.Status != SchedFailed || c.Error == "" {
		t.Fatalf("bad = %+v", c)
	}
	// Already-run changes are not run twice.
	if n := sc.RunDue(now.Add(90 * time.Minute)); n != 0 {
		t.Fatalf("reran %d", n)
	}
	if n := sc.RunDue(now.Add(3 * time.Hour)); n != 1 {
		t.Fatalf("late: ran %d", n)
	}
	if c, _ := sc.Get("dev", late.ID); c.Status != SchedApplied || c.AppliedAt == nil {
		t.Fatalf("late = %+v", c)
	}
	if _, err := sc.Get("prod", late.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env get = %v", err)
	}
	if got := sc.List("dev", SchedApplied); len(got) != 2 {
		t.Fatalf("applied list = %d", len(got))
	}
}

func TestAPISchedules(t *testing.T) {
	srv := NewServer(NewEnvironments())
	base := "/v1/envs/dev"
	do(t, srv, "POST", base+"/flags", `{"key":"promo","enabled":false}`)

	at := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for body, want := range map[string]int{
		`{"key":"promo","at":"nope","enabled":true}`:                 400,
		`{"key":"promo","at":"` + at + `"}`:                          400,
		`{"key":"promo","at":"2001-01-01T00:00:00Z","enabled":true}`: 400,
		`{"key":"ghost","at":"` + at + `","enabled":true}`:           404,
		`{"key":"promo","at":"` + at + `","rollout":150}`:            400,
	} {
		if code, out := do(t, srv, "POST", base+"/schedules", body); code != want {
			t.Fatalf("POST %s = %d %v, want %d", body, code, out, want)
		}
	}

	code, out := do(t, srv, "POST", base+"/schedules", `{"key":"promo","at":"`+at+`","enabled":true,"rollout":50}`)
	if code != 201 || out["status"] != "pending" {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["id"].(string)
	if code, out = do(t, srv, "GET", base+"/schedules?status=pending", ""); code != 200 || len(out["schedules"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, out)
	}
	if _, out = do(t, srv, "GET", base+"/flags/promo", ""); out["enabled"] != false {
		t.Fatal("flag changed before its time")
	}

	// Run it as if the time had come.
	if n := srv.Scheduler().RunDue(time.Now().Add(2 * time.Hour)); n != 1 {
		t.Fatalf("ran %d", n)
	}
	_, out = do(t, srv, "GET", base+"/flags/promo", "")
	if out["enabled"] != true || out["rollout"] != float64(50) {
		t.Fatalf("flag after schedule: %v", out)
	}
	if _, out = do(t, srv, "GET", base+"/schedules/"+id, ""); out["status"] != "applied" {
		t.Fatalf("schedule: %v", out)
	}
	if code, _ = do(t, srv, "DELETE", base+"/schedules/"+id, ""); code != 409 {
		t.Fatalf("cancel applied = %d, want 409", code)
	}
	if code, _ = do(t, srv, "GET", "/v1/envs/prod/schedules/"+id, ""); code != 404 {
		t.Fatalf("cross-env = %d, want 404", code)
	}

	// Audit entry attributed to the scheduler.
	entries := srv.Audit().Query(AuditQuery{Env: "dev", Key: "promo", Actor: "scheduler:anonymous"})
	if len(entries) != 1 || entries[0].Old.Enabled || !entries[0].New.Enabled {
		t.Fatalf("audit = %+v", entries)
	}

	// Cancelling a pending one prevents it from running.
	_, out = do(t, srv, "POST", base+"/schedules", `{"key":"promo","at":"`+at+`","enabled":false}`)
	if code, out = do(t, srv, "DELETE", base+"/schedules/"+out["id"].(string), ""); code != 200 || out["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", code, out)
	}
	srv.Scheduler().RunDue(time.Now().Add(2 * time.Hour))
	if _, out = do(t, srv, "GET", base+"/flags/promo", ""); out["enabled"] != true {
		t.Fatal("cancelled change ran")
	}
}
