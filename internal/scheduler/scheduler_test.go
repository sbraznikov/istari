package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/scheduler"
	"github.com/sbraznikov/istari/internal/store"
)

var ctx = context.Background()

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// daemon is the scheduler wired the way the daemon wires it, on a database
// that survives "restarts" of the daemon within a test.
type daemon struct {
	store *store.SQLite
	srv   *api.Server
	sched *scheduler.Scheduler
}

func start(t *testing.T, path string, c *clock, exec func(scheduler.Exec) scheduler.Exec) *daemon {
	t.Helper()
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now})
	run := scheduler.Exec(srv.Do)
	if exec != nil {
		run = exec(run)
	}
	d := &daemon{store: s, srv: srv, sched: scheduler.New(srv.Store(), srv.Tasks(), run, scheduler.Options{Clock: c.Now, Prepare: srv.Prepare})}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func newClock() *clock { return &clock{now: time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)} }

func (d *daemon) count(t *testing.T, filter store.Filter) int {
	t.Helper()
	events, err := d.store.Read(ctx, "", filter, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

func TestALeaseThatIsNotRenewedExpiresWithinOneTickAfterItsDeadline(t *testing.T) {
	t.Parallel()
	c := newClock()
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, nil)
	if _, err := d.srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: "gh:acme/web#1", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.srv.Tasks().Claim(ctx, "agent:a", "t_1"); err != nil {
		t.Fatal(err)
	}
	c.Advance(core.DefaultLease - time.Second)
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if task, _ := d.srv.Tasks().Get(ctx, "t_1"); task.State != core.TaskClaimed {
		t.Fatalf("before the deadline t_1 is %s", task.State)
	}
	c.Advance(time.Second) // the deadline; the next tick expires it
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if task, _ := d.srv.Tasks().Get(ctx, "t_1"); task.State != core.TaskReady {
		t.Fatalf("one tick after the deadline t_1 is %s, want ready", task.State)
	}
}

func cancelRequest(ref string) json.RawMessage {
	return json.RawMessage(`{"actor":"human:alex","ref":"` + ref + `","trigger":"cancel"}`)
}

func TestAScheduledActionFiresOnceAtItsTimeAndSurvivesARestart(t *testing.T) {
	t.Parallel()
	c := newClock()
	path := filepath.Join(t.TempDir(), "istari.db")
	d := start(t, path, c, nil)
	ref := "gh:acme/web#1"
	if _, err := d.srv.Tickets().Create(ctx, "human:alex", ref, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.sched.Schedule(ctx, "human:alex", c.Now().Add(10*time.Minute), "ticket.fire", cancelRequest(ref)); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	c.Advance(5 * time.Minute)
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ := d.srv.Tickets().Get(ctx, ref); tk.State != core.TicketNew {
		t.Fatalf("the action fired early: %s", tk.State)
	}
	if err := d.store.Close(); err != nil {
		t.Fatal(err)
	}

	d = start(t, path, c, nil) // a restarted daemon
	c.Advance(5 * time.Minute)
	for range 3 {
		if err := d.sched.Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if tk, _ := d.srv.Tickets().Get(ctx, ref); tk.State != core.TicketCanceled {
		t.Fatalf("after its time the ticket is %s, want canceled", tk.State)
	}
	if n := d.count(t, store.Filter{TypePrefix: "timer.fired"}); n != 1 {
		t.Fatalf("timer.fired events = %d, want 1", n)
	}
}

func TestAnInterruptionBetweenTheActionAndItsRecordDoesNotRepeatTheAction(t *testing.T) {
	t.Parallel()
	c := newClock()
	calls := 0
	// The first run performs the action, then fails as if the daemon died
	// before recording that the timer fired.
	crashOnce := func(next scheduler.Exec) scheduler.Exec {
		return func(ctx context.Context, op, key string, req json.RawMessage) error {
			calls++
			err := next(ctx, op, key, req)
			if calls == 1 {
				return errors.New("daemon died")
			}
			return err
		}
	}
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, crashOnce)
	// Creating a task without an id is not refused when repeated: only the
	// idempotency key keeps a second run from creating a second task.
	create := json.RawMessage(`{"actor":"system","ticket":"gh:acme/web#1","role":"implementer"}`)
	if _, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "task.create", create); err != nil {
		t.Fatal(err)
	}
	d.sched.Step(ctx) //nolint:errcheck // runs the action, "dies": the interruption is the point
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("the action ran %d times, want a retry after the interruption", calls)
	}
	if tasks, _ := d.srv.Tasks().List(ctx); len(tasks) != 1 {
		t.Fatalf("%d tasks exist, want 1: the create happened once", len(tasks))
	}
}

func TestARefusedActionFiresOnceAndRecordsTheRefusal(t *testing.T) {
	t.Parallel()
	c := newClock()
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, nil)
	timer, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "ticket.fire", cancelRequest("gh:acme/web#404"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.sched.Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	timers, _ := d.sched.List(ctx)
	if len(timers) != 1 || timers[0].ID != timer.ID || timers[0].State != scheduler.TimerFired || timers[0].Result == "" {
		t.Fatalf("timers = %+v, want one fired timer with the refusal as its result", timers)
	}
	if n := d.count(t, store.Filter{TypePrefix: "timer.fired"}); n != 1 {
		t.Fatalf("timer.fired events = %d, want 1", n)
	}
}

func TestScheduleRejectsAnUnknownOperationOrAReadOperation(t *testing.T) {
	t.Parallel()
	c := newClock()
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, nil)
	for _, op := range []string{"task.explode", "task.list"} {
		if _, err := d.sched.Schedule(ctx, "human:alex", c.Now(), op, json.RawMessage(`{}`)); err == nil {
			t.Errorf("Schedule(%s) succeeded", op)
		}
	}
}

func TestAnActionRefusedForNowIsTriedAgainOnTheNextTick(t *testing.T) {
	t.Parallel()
	c := newClock()
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, nil)
	if _, err := d.srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: "gh:acme/web#1", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if err := d.srv.Tasks().Pause(ctx, "human:alex", ""); err != nil {
		t.Fatal(err)
	}
	claim := json.RawMessage(`{"actor":"agent:a","id":"t_1"}`)
	if _, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "task.claim", claim); err != nil {
		t.Fatal(err)
	}
	if err := d.sched.Step(ctx); err != nil { // paused: not yet
		t.Fatal(err)
	}
	if timers, _ := d.sched.List(ctx); timers[0].State != scheduler.TimerPending {
		t.Fatalf("a paused claim marked the timer %s", timers[0].State)
	}
	if err := d.srv.Tasks().Resume(ctx, "human:alex", ""); err != nil {
		t.Fatal(err)
	}
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if task, _ := d.srv.Tasks().Get(ctx, "t_1"); task.State != core.TaskClaimed {
		t.Fatalf("after resume the scheduled claim left t_1 %s", task.State)
	}
}

func TestAClaimOfATicketWithARunIsTriedAgainAfterTheRunEnds(t *testing.T) {
	t.Parallel()
	c := newClock()
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, nil)
	tasks := d.srv.Tasks()
	for _, id := range []string{"t_1", "t_2"} {
		if _, err := tasks.Create(ctx, "system", core.NewTask{ID: id, Ticket: "gh:acme/web#1", Role: "implementer"}); err != nil {
			t.Fatal(err)
		}
	}
	running, err := tasks.Claim(ctx, "agent:a", "t_1")
	if err != nil {
		t.Fatal(err)
	}
	claim := json.RawMessage(`{"actor":"agent:b","id":"t_2"}`)
	if _, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "task.claim", claim); err != nil {
		t.Fatal(err)
	}
	if err := d.sched.Step(ctx); err != nil { // the ticket has a run: not yet
		t.Fatal(err)
	}
	timers, err := d.sched.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(timers) != 1 || timers[0].State != scheduler.TimerPending {
		t.Fatalf("a claim refused with ticket_busy left the timers %+v", timers)
	}
	if err := tasks.Complete(ctx, running); err != nil {
		t.Fatal(err)
	}
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Get(ctx, "t_2")
	if err != nil {
		t.Fatal(err)
	}
	if task.State != core.TaskClaimed {
		t.Fatalf("after the run ended the scheduled claim left t_2 %s", task.State)
	}
}

// retentionTable is one table of a retention.passed payload.
type retentionTable struct {
	Table   string `json:"table"`
	Mode    string `json:"mode"`
	Removed int    `json:"removed"`
}

func TestTheRetentionPassRunsHourlyAndWithTheDefaultsRemovesNothing(t *testing.T) {
	t.Parallel()
	c := newClock()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	retention := config.DefaultRetention()
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now, Stepped: true, Retention: &retention})
	ref := "gh:acme/web#1"
	if _, err := srv.Tickets().Create(ctx, "human:alex", ref, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: ref, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	all, err := s.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	seeded := len(all)
	c.Advance(time.Hour) // the seeded data is an hour old at t0

	step := func(after time.Duration) {
		t.Helper()
		c.Advance(after)
		if err := srv.Step(ctx, api.LoopScheduler); err != nil {
			t.Fatal(err)
		}
	}
	passes := func() []store.Event {
		t.Helper()
		events, err := s.Read(ctx, "", store.Filter{TypePrefix: "retention.passed"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	step(0) // t0
	if got := len(passes()); got != 1 {
		t.Fatalf("after the step at t0: %d retention.passed events, want 1", got)
	}
	step(59 * time.Minute) // t0+59m
	if got := len(passes()); got != 1 {
		t.Fatalf("after the step at t0+59m: %d retention.passed events, want still 1", got)
	}
	step(2 * time.Minute) // t0+61m
	got := passes()
	if len(got) != 2 {
		t.Fatalf("after the step at t0+61m: %d retention.passed events, want 2", len(got))
	}

	all, err = s.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != seeded+2 {
		t.Errorf("events = %d, want the %d seeded plus 2 retention.passed", len(all), seeded)
	}
	if _, err := srv.Tickets().Get(ctx, ref); err != nil {
		t.Errorf("ticket %s after the passes: %v", ref, err)
	}
	if _, err := srv.Tasks().Get(ctx, "t_1"); err != nil {
		t.Errorf("task t_1 after the passes: %v", err)
	}
	var payload struct {
		Tables []retentionTable `json:"tables"`
	}
	if err := json.Unmarshal(got[1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	want := []retentionTable{
		{"events", "keep", 0},
		{"transcripts", "keep", 0},
		{"daemon_log", "keep", 0},
		{"workspaces", "delete", 0},
		{"repos", "keep", 0},
		{"branches", "keep", 0},
	}
	if !slices.Equal(payload.Tables, want) {
		t.Errorf("retention.passed tables = %+v, want %+v", payload.Tables, want)
	}
}

// daemonLogRetention starts a stepped server with daemonLog as its
// [retention] daemon_log and a daemon log of 64 bytes in a temp dir. It
// rotates the log at t0 and at t0+2h, then steps the scheduler at t0+4h. It
// returns the files of the dir and the daemon_log table of the last
// retention.passed event.
func daemonLogRetention(t *testing.T, daemonLog config.RetentionRule) (files []string, table retentionTable) {
	t.Helper()
	c := newClock()
	t0 := c.Now()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	log, err := api.OpenDaemonLog(dir, api.DaemonLogOptions{MaxSize: 64, Clock: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := log.Close(); err != nil {
			t.Error(err)
		}
	})
	retention := config.DefaultRetention()
	retention.DaemonLog = daemonLog
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now, Stepped: true, Retention: &retention, DaemonLog: log})
	rotate := func() {
		t.Helper()
		for range 2 { // each line is 40 bytes: the second write rotates the log
			if _, err := log.Write([]byte("a line of forty bytes in the daemon log\n")); err != nil {
				t.Fatal(err)
			}
		}
	}
	rotate() // daemon.log.20261124T090000Z at t0
	c.Advance(2 * time.Hour)
	rotate() // daemon.log.20261124T110000Z at t0+2h
	c.Advance(2 * time.Hour)
	if err := srv.Step(ctx, api.LoopScheduler); err != nil {
		t.Fatal(err)
	}
	if got := c.Now().Sub(t0); got != 4*time.Hour {
		t.Fatalf("the step is at t0+%v, want t0+4h", got)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		files = append(files, e.Name())
	}
	passes, err := s.Read(ctx, "", store.Filter{TypePrefix: "retention.passed"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(passes) != 1 {
		t.Fatalf("%d retention.passed events, want 1", len(passes))
	}
	var payload struct {
		Tables []retentionTable `json:"tables"`
	}
	if err := json.Unmarshal(passes[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for _, tb := range payload.Tables {
		if tb.Table == "daemon_log" {
			return files, tb
		}
	}
	t.Fatalf("retention.passed has no daemon_log table: %+v", payload.Tables)
	return nil, retentionTable{}
}

func TestTheRetentionPassWithModeDeleteRemovesOnlyTheRotatedDaemonLogsOlderThanAfter(t *testing.T) {
	t.Parallel()
	files, table := daemonLogRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "3h"})
	// The log rotated at t0 is 4h old and goes; the one of t0+2h is 2h old.
	if want := []string{"daemon.log", "daemon.log.20261124T110000Z"}; !slices.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	if want := (retentionTable{"daemon_log", "delete", 1}); table != want {
		t.Errorf("daemon_log table = %+v, want %+v", table, want)
	}
}

func TestTheRetentionPassWithModeKeepRemovesNoRotatedDaemonLog(t *testing.T) {
	t.Parallel()
	files, table := daemonLogRetention(t, config.RetentionRule{Mode: config.RetentionKeep})
	if want := []string{"daemon.log", "daemon.log.20261124T090000Z", "daemon.log.20261124T110000Z"}; !slices.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	if want := (retentionTable{"daemon_log", "keep", 0}); table != want {
		t.Errorf("daemon_log table = %+v, want %+v", table, want)
	}
}

func TestScheduleChecksTheRequestAndFillsTheActor(t *testing.T) {
	t.Parallel()
	c := newClock()
	d := start(t, filepath.Join(t.TempDir(), "istari.db"), c, nil)
	if _, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "ticket.fire", json.RawMessage(`{"ref":"x","colour":"red"}`)); err == nil {
		t.Error("Schedule accepted a request with an unknown field")
	}
	// No actor in the request: the one who schedules acts.
	timer, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "ticket.create", json.RawMessage(`{"ref":"gh:acme/web#1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.sched.Step(ctx); err != nil {
		t.Fatal(err)
	}
	events, _ := d.store.Read(ctx, "", store.Filter{Ticket: "gh:acme/web#1"}, 0)
	if len(events) != 1 || events[0].Actor != "human:alex" {
		t.Fatalf("timer %s created %v, want one event by human:alex", timer.ID, events)
	}
	// An operation whose request has no actor field gets none added.
	if _, err := d.sched.Schedule(ctx, "human:alex", c.Now(), "task.release", json.RawMessage(`{"lease":{"task":"t","owner":"agent:a","token":"x"}}`)); err != nil {
		t.Fatalf("Schedule task.release: %v", err)
	}
}
