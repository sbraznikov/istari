package scheduler_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
)

// retentionDaemon is a stepped daemon whose [retention] events table is
// events, with two tickets and one task seeded at the start of its clock.
// seeded holds the five seeded events in log order:
//
//	0 ticket.transitioned gh:acme/web#1 (create)
//	1 ticket.transitioned gh:acme/web#1 (priority)
//	2 task.created        gh:acme/web#1 t_1
//	3 ticket.transitioned gh:acme/web#2 (create): the last of #2
//	4 task.canceled       gh:acme/web#1 t_1: the last of #1 and of t_1
type retentionDaemon struct {
	clock  *clock
	store  *store.SQLite
	srv    *api.Server
	seeded []store.Event
}

func startRetention(t *testing.T, events config.RetentionRule) retentionDaemon {
	t.Helper()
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
	retention.Events = events
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now, Stepped: true, Retention: &retention})
	first, second := "gh:acme/web#1", "gh:acme/web#2"
	if _, err := srv.Tickets().Create(ctx, "human:alex", first, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tickets().SetPriority(ctx, "human:alex", first, "P1"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: first, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tickets().Create(ctx, "human:alex", second, "web"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Tasks().Cancel(ctx, "human:alex", "t_1"); err != nil {
		t.Fatal(err)
	}
	seeded, err := s.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(seeded) != 5 {
		t.Fatalf("seeded %d events, want 5: %+v", len(seeded), seeded)
	}
	return retentionDaemon{clock: c, store: s, srv: srv, seeded: seeded}
}

// pass advances the clock by after and steps the scheduler loop once; the
// retention pass runs at the first step.
func (d retentionDaemon) pass(t *testing.T, after time.Duration) {
	t.Helper()
	d.clock.Advance(after)
	if err := d.srv.Step(ctx, api.LoopScheduler); err != nil {
		t.Fatal(err)
	}
}

// eventsRemoved returns the removed count of the events table in the
// retention.passed event.
func eventsRemoved(t *testing.T, passed store.Event) int {
	t.Helper()
	if passed.Type != api.EventRetentionPassed {
		t.Fatalf("event %s, want %s", passed.Type, api.EventRetentionPassed)
	}
	var payload struct {
		Tables []retentionTable `json:"tables"`
	}
	if err := json.Unmarshal(passed.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for _, table := range payload.Tables {
		if table.Table == "events" {
			return table.Removed
		}
	}
	t.Fatalf("retention.passed has no events table: %s", passed.Payload)
	return 0
}

func cursors(events []store.Event) []store.Cursor {
	out := make([]store.Cursor, len(events))
	for i, e := range events {
		out[i] = e.Cursor
	}
	return out
}

func TestTheRetentionPassDeletesOldEventsButKeepsTheLastOfEachTicketAndTask(t *testing.T) {
	t.Parallel()
	d := startRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})

	d.pass(t, 2*time.Hour) // the seeded events are two hours old: older than after

	all, err := d.store.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("log after the pass = %+v, want the last of #2, the last of #1 and t_1, and retention.passed", all)
	}
	if want := []store.Cursor{d.seeded[3].Cursor, d.seeded[4].Cursor}; !slices.Equal(cursors(all[:2]), want) {
		t.Errorf("kept events = %v, want %v", cursors(all[:2]), want)
	}
	if got := eventsRemoved(t, all[2]); got != 3 {
		t.Errorf("retention.passed events removed = %d, want 3", got)
	}
	for _, ref := range []string{"gh:acme/web#1", "gh:acme/web#2"} {
		if _, err := d.srv.Tickets().Get(ctx, ref); err != nil {
			t.Errorf("ticket %s after the pass: %v", ref, err)
		}
	}
	if _, err := d.srv.Tasks().Get(ctx, "t_1"); err != nil {
		t.Errorf("task t_1 after the pass: %v", err)
	}
}

func TestASubscriberContinuesFromItsStoredCursorAfterTheRetentionPass(t *testing.T) {
	t.Parallel()
	d := startRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})
	stored := d.seeded[1].Cursor // the subscriber has read up to the priority event

	d.pass(t, 2*time.Hour) // the pass removes the stored cursor's event

	got, err := d.store.Read(ctx, stored, store.Filter{}, 0)
	if err != nil {
		t.Fatalf("Read after the stored cursor %s: %v", stored, err)
	}
	if len(got) != 3 || got[0].Cursor != d.seeded[3].Cursor || got[1].Cursor != d.seeded[4].Cursor ||
		got[2].Type != api.EventRetentionPassed {
		t.Errorf("events after the stored cursor = %+v, want the last of #2, the last of #1 and t_1, then retention.passed", got)
	}
}
