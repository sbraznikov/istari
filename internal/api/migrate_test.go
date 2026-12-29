package api_test

import (
	"testing"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/vcs"
)

func TestMigrationPreservesTheHoldAndRequiresANewCandidate(t *testing.T) {
	t.Parallel()
	f := newTargetReviewFixture(t, "main", true, "pull_request")
	f.gh.SetPermission("alex", "write")
	ctx := t.Context()
	if _, err := f.srv.Tickets().SetHold(ctx, "human:alex", ticketRef, "paused"); err != nil {
		t.Fatal(err)
	}
	head := f.git(t, f.dir, "rev-parse", "HEAD")
	for range 2 {
		code, body := f.call(t, "ticket.migrate", "", map[string]string{"actor": "human:alex", "ref": ticketRef, "delivery": "direct"})
		if code != 200 {
			t.Fatalf("migration = %d %s, want 200", code, body)
		}
	}
	tk, err := f.srv.Tickets().Get(ctx, ticketRef)
	if err != nil || tk.Hold != "paused" || tk.Delivery.Mode != "direct" || tk.Delivery.TargetBranch != "main" || tk.State != core.TicketInProgress || head != f.git(t, f.dir, "rev-parse", "HEAD") {
		t.Fatalf("after migration = %+v %v, want paused direct and unchanged head", tk, err)
	}
	events, err := f.store.Read(ctx, "", store.Filter{Ticket: ticketRef}, 0)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := core.ReplayTicket(events)
	if err != nil || recovered.Delivery != tk.Delivery {
		t.Fatalf("replayed delivery = %+v %v, want %+v", recovered.Delivery, err, tk.Delivery)
	}
	if _, err := f.srv.Tickets().ClearHold(ctx, "human:alex", ticketRef, "paused"); err != nil {
		t.Fatal(err)
	}
	f.submitImplementation(t)
}

func TestMigrationRejectsUnsafeRequests(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"untrusted", "running", "missing-target", "completed", "no-hold"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			target := "main"
			if reason == "missing-target" {
				target = "missing"
			}
			f := newTargetReviewFixture(t, target, true, "pull_request")
			ctx := t.Context()
			f.gh.SetPermission("alex", "read")
			if reason != "untrusted" {
				f.gh.SetPermission("alex", "write")
			}
			if reason == "running" {
				f.addRun(t, "implement-run", directTask("implement"), "implementer", "implementer-1", "impl-token", nil, nil)
			}
			if reason == "completed" {
				if _, err := f.srv.Tickets().Fire(ctx, "human:alex", ticketRef, "complete"); err != nil {
					t.Fatal(err)
				}
			} else if reason != "no-hold" {
				if _, err := f.srv.Tickets().SetHold(ctx, "human:alex", ticketRef, "paused"); err != nil {
					t.Fatal(err)
				}
			}
			code, body := f.call(t, "ticket.migrate", "", map[string]string{"actor": "human:alex", "ref": ticketRef, "delivery": "direct"})
			if code == 200 {
				t.Fatalf("migration = %d %s, want refusal", code, body)
			}
			tk, err := f.srv.Tickets().Get(ctx, ticketRef)
			if err != nil || tk.Delivery.Mode != "pull_request" {
				t.Fatalf("delivery = %+v %v, want pull_request", tk.Delivery, err)
			}
		})
	}
}

func TestMigrationWaitsForClosureOfTheTrackedPullRequest(t *testing.T) {
	t.Parallel()
	f := newTargetReviewFixture(t, "main", true, "pull_request")
	f.gh.SetPermission("alex", "write")
	ctx := t.Context()
	if _, err := f.srv.Tickets().SetHold(ctx, "human:alex", ticketRef, "needs_input"); err != nil {
		t.Fatal(err)
	}
	n := f.gh.Seed("Existing PR", "body", "alex")
	f.gh.MarkPullRequest(n)
	f.gh.SetHeadSHA(n, "abc123")
	watch := vcs.NewWatcher(vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), f.store, vcs.WatcherOptions{})
	if err := watch.Track(ctx, ticketRef, "acme/web", vcs.Opened{Number: n}); err != nil {
		t.Fatal(err)
	}
	migrate := func() (int, string) {
		return f.call(t, "ticket.migrate", "", map[string]string{"actor": "human:alex", "ref": ticketRef, "delivery": "direct"})
	}
	if code, body := migrate(); code == 200 {
		t.Fatalf("open PR = %d %s, want refusal", code, body)
	}
	f.gh.HumanClose(n, "alex", "not_planned")
	if code, body := migrate(); code != 200 {
		t.Fatalf("closed PR = %d %s, want 200", code, body)
	}
	tk, err := f.srv.Tickets().Get(ctx, ticketRef)
	if err != nil || tk.Hold != "needs_input" {
		t.Fatalf("hold = %q %v, want needs_input", tk.Hold, err)
	}
}
