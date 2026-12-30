package core_test

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
)

func TestSharedTicketPrioritiesStayFreshAcrossMutations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*core.Tickets) error
		want   map[string]string
		claim  string
	}{
		{"priority", func(k *core.Tickets) error {
			_, err := k.SetPriority(ctx, "human:alex", "gh:acme/web#4", "P2")
			return err
		}, map[string]string{"1": "P2", "2": "P2", "3": "P2", "4": "P2", "5": "P1"}, "z"},
		{"complete source", func(k *core.Tickets) error {
			_, err := k.Fire(ctx, "human:alex", "gh:acme/web#4", "complete")
			return err
		}, map[string]string{"1": "P2", "2": "P2", "3": "P2", "4": "P0", "5": "P1"}, "z"},
		{"cancel source", func(k *core.Tickets) error {
			_, err := k.Fire(ctx, "human:alex", "gh:acme/web#4", "cancel")
			return err
		}, map[string]string{"1": "P2", "2": "P2", "3": "P2", "4": "P0", "5": "P1"}, "z"},
		{"hold source", func(k *core.Tickets) error {
			_, err := k.SetHold(ctx, "human:alex", "gh:acme/web#4", "paused")
			return err
		}, map[string]string{"1": "P0", "2": "P0", "3": "P0", "4": "P0", "5": "P1"}, "a"},
		{"completed intermediary", func(k *core.Tickets) error {
			if _, err := k.SetNeeds(ctx, "system", "gh:acme/web#4", []string{"gh:acme/web#2"}, nil); err != nil {
				return err
			}
			_, err := k.Fire(ctx, "human:alex", "gh:acme/web#2", "complete")
			return err
		}, map[string]string{"1": "P2", "2": "P0", "3": "P2", "4": "P0", "5": "P1"}, "z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			k := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
			refs := []string{"gh:acme/web#1", "gh:acme/web#2", "gh:acme/web#3", "gh:acme/web#4", "gh:acme/web#5"}
			for i, ref := range refs {
				if _, err := k.Create(ctx, "human:alex", ref, "web"); err != nil {
					t.Fatal(err)
				}
				if _, err := k.SetPriority(ctx, "human:alex", ref, []string{"P3", "P2", "P2", "P0", "P1"}[i]); err != nil {
					t.Fatal(err)
				}
			}
			for _, edge := range []struct {
				ref   string
				needs []string
			}{{refs[1], []string{refs[0]}}, {refs[2], []string{refs[0]}}, {refs[3], []string{refs[1], refs[2]}}} {
				if _, err := k.SetNeeds(ctx, "system", edge.ref, edge.needs, nil); err != nil {
					t.Fatal(err)
				}
			}
			for _, task := range []core.NewTask{{ID: "z", Ticket: refs[4], Project: "web", Role: "implementer"}, {ID: "a", Ticket: refs[0], Project: "web", Role: "implementer"}} {
				if _, err := f.tasks.Create(ctx, "system", task); err != nil {
					t.Fatal(err)
				}
			}
			check := func(want map[string]string, claim string) {
				t.Helper()
				expected := map[string]string{}
				for n, p := range want {
					expected["gh:acme/web#"+n] = p
				}
				got, err := f.tasks.TicketPriorities(ctx)
				if err != nil || !maps.Equal(got, expected) {
					t.Fatalf("priorities = %v, %v, want %v", got, err, expected)
				}
				lease, err := f.tasks.ClaimReady(ctx, "agent:a", "implementer")
				if err != nil || lease.Task != claim {
					t.Fatalf("claim = %v, %v, want %s", lease, err, claim)
				}
				if err := f.tasks.Release(ctx, lease); err != nil {
					t.Fatal(err)
				}
			}
			check(map[string]string{"1": "P0", "2": "P0", "3": "P0", "4": "P0", "5": "P1"}, "a")
			if err := tc.mutate(k); err != nil {
				t.Fatal(err)
			}
			check(tc.want, tc.claim)
			if tc.name == "hold source" {
				if _, err := k.ClearHold(ctx, "human:alex", refs[3], ""); err != nil {
					t.Fatal(err)
				}
				check(tc.want, "a")
			}
		})
	}
}

// ticketAt creates a ticket of the given priority and one implementer task
// for it; each call is a second later than the previous one.
func (f *fixture) ticketAt(t *testing.T, tickets *core.Tickets, n int, priority string, needs ...string) string {
	t.Helper()
	ref := "gh:acme/web#" + string(rune('0'+n))
	if _, err := tickets.Create(ctx, "human:alex", ref, "web"); err != nil {
		t.Fatal(err)
	}
	if priority != "" {
		if _, err := tickets.SetPriority(ctx, "human:alex", ref, priority); err != nil {
			t.Fatalf("SetPriority %s %s: %v", ref, priority, err)
		}
	}
	id := "t_" + string(rune('0'+n))
	if _, err := f.tasks.Create(ctx, "system", core.NewTask{ID: id, Ticket: ref, Project: "web", Role: "implementer", Needs: needs}); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Second)
	return id
}

func (f *fixture) claimOrder(t *testing.T, n int) []string {
	t.Helper()
	var order []string
	for range n {
		lease, err := f.tasks.ClaimReady(ctx, "agent:a", "implementer")
		if err != nil {
			t.Fatalf("ClaimReady after %v: %v", order, err)
		}
		order = append(order, lease.Task)
	}
	return order
}

func TestClaimReadyTakesTheHighestPriorityAndTheOldestOnATie(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	f.ticketAt(t, tickets, 1, "P2")
	f.ticketAt(t, tickets, 2, "P0")
	f.ticketAt(t, tickets, 3, "P3")
	f.ticketAt(t, tickets, 4, "P0")
	if got, want := f.claimOrder(t, 4), []string{"t_2", "t_4", "t_1", "t_3"}; !slices.Equal(got, want) {
		t.Fatalf("claim order = %v, want %v", got, want)
	}
}

func TestATaskNeededByAHigherPriorityTicketRunsAtThatPriority(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	f.ticketAt(t, tickets, 1, "P1")
	low := f.ticketAt(t, tickets, 2, "P3")
	f.ticketAt(t, tickets, 3, "P0", low)
	if got, want := f.claimOrder(t, 2), []string{"t_2", "t_1"}; !slices.Equal(got, want) {
		t.Fatalf("claim order = %v, want %v: the P3 task a P0 ticket waits for goes first", got, want)
	}
}

func TestOnlyAHumanChangesAPriority(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	ref := "gh:acme/web#1"
	if _, err := tickets.Create(ctx, "human:alex", ref, "web"); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{"agent:implementer-1", "system"} {
		_, err := tickets.SetPriority(ctx, actor, ref, "P0")
		assertCode(t, err, core.CodeHumanOnly)
	}
	tk, err := tickets.SetPriority(ctx, "human:alex", ref, "P0")
	if err != nil || tk.Priority != "P0" {
		t.Fatalf("SetPriority by a human = %+v, %v", tk, err)
	}
	if got, _ := tickets.Get(ctx, ref); got.Priority != "P0" {
		t.Fatalf("stored priority = %q, want P0", got.Priority)
	}
	if n := len(f.events(t, store.Filter{TypePrefix: "ticket.prioritized"})); n != 1 {
		t.Fatalf("ticket.prioritized events = %d, want 1", n)
	}
}

func TestAHigherPriorityDoesNotPreemptAClaimedTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	low := f.ticketAt(t, tickets, 1, "P3")
	lease := f.claim(t, low)
	f.ticketAt(t, tickets, 2, "P0")
	if got := f.state(t, low); got != core.TaskClaimed {
		t.Fatalf("the running P3 task is %s, want claimed", got)
	}
	if _, err := f.tasks.Renew(ctx, lease); err != nil {
		t.Fatalf("the running P3 task lost its lease: %v", err)
	}
	if got := f.claimOrder(t, 1); got[0] != "t_2" {
		t.Fatalf("next claim = %v, want the P0 task", got)
	}
}

func TestATicketWithoutAPriorityIsHandedOutAtTheConfiguredDefault(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.tasks = core.NewTasks(f.store, core.TaskOptions{Clock: f.clock.Now, DefaultPriority: "P1"})
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	f.ticketAt(t, tickets, 1, "P2")
	f.ticketAt(t, tickets, 2, "")
	if got, want := f.claimOrder(t, 2), []string{"t_2", "t_1"}; !slices.Equal(got, want) {
		t.Fatalf("claim order = %v, want %v: no priority means the default P1", got, want)
	}
}

func TestSettingTheSamePriorityAgainChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	f.ticketAt(t, tickets, 1, "P1")
	if _, err := tickets.SetPriority(ctx, "human:alex", "gh:acme/web#1", "P1"); err != nil {
		t.Fatal(err)
	}
	if n := len(f.events(t, store.Filter{TypePrefix: "ticket.prioritized"})); n != 1 {
		t.Fatalf("ticket.prioritized events = %d, want 1", n)
	}
}

func TestClaimReadyInTakesOnlyTasksOfTheNamedProjects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, err := f.tasks.Create(ctx, "system", core.NewTask{ID: "t_api", Ticket: "gh:acme/api#1", Project: "api", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tasks.ClaimReadyIn(ctx, "agent:a", "implementer", []string{"web"}); err == nil {
		t.Fatal("a task of another project was claimed")
	}
	if lease, err := f.tasks.ClaimReadyIn(ctx, "agent:a", "implementer", []string{"web", "api"}); err != nil || lease.Task != "t_api" {
		t.Fatalf("ClaimReadyIn = %+v, %v; want t_api", lease, err)
	}
}

func TestATaskOfAHeldTicketIsNotHandedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	f.ticketAt(t, tickets, 1, "P0")
	f.ticketAt(t, tickets, 2, "P3")
	if _, err := tickets.SetHold(ctx, "human:alex", "gh:acme/web#1", "paused"); err != nil {
		t.Fatal(err)
	}
	if got := f.claimOrder(t, 1); got[0] != "t_2" {
		t.Fatalf("claimed %v, want t_2: the P0 ticket is paused", got)
	}
	if _, err := f.tasks.ClaimReady(ctx, "agent:a", "implementer"); err == nil {
		t.Fatal("a task of the paused ticket was handed out")
	}
}

func TestATicketNeededByAMoreUrgentTicketRunsAtItsPriority(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
	f.ticketAt(t, tickets, 1, "P1")
	f.ticketAt(t, tickets, 2, "P3")
	// Ticket 3 (P0, no task yet) waits for ticket 2: spec 4.9.
	if _, err := tickets.Create(ctx, "human:alex", "gh:acme/web#3", "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := tickets.SetPriority(ctx, "human:alex", "gh:acme/web#3", "P0"); err != nil {
		t.Fatal(err)
	}
	if _, err := tickets.SetNeeds(ctx, "system", "gh:acme/web#3", []string{"gh:acme/web#2"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.claimOrder(t, 2); got[0] != "t_2" {
		t.Fatalf("claim order = %v, want the P3 ticket a P0 ticket needs first", got)
	}
	if tk, _ := tickets.Get(ctx, "gh:acme/web#3"); len(tk.Needs) != 1 || tk.Needs[0] != "gh:acme/web#2" {
		t.Fatalf("needs = %v", tk.Needs)
	}
}

func TestPriorityInheritanceThroughACycleDoesNotDependOnOrder(t *testing.T) {
	t.Parallel()
	for range 20 { // map order varies between runs
		f := newFixture(t)
		tickets := core.NewTickets(f.store, core.TicketOptions{Clock: f.clock.Now})
		a := f.ticketAt(t, tickets, 1, "P3")
		f.ticketAt(t, tickets, 2, "P3")
		f.ticketAt(t, tickets, 3, "P0")
		for _, n := range [][2]string{{"1", "2"}, {"2", "3"}, {"3", "1"}} { // 1 needs 2 needs 3 needs 1
			if _, err := tickets.SetNeeds(ctx, "system", "gh:acme/web#"+n[0], []string{"gh:acme/web#" + n[1]}, nil); err != nil {
				t.Fatal(err)
			}
		}
		// Every ticket of the cycle is needed, through it, by the P0 ticket.
		if _, err := tickets.SetPriority(ctx, "human:alex", "gh:acme/web#3", "P0"); err != nil {
			t.Fatal(err)
		}
		f.ticketAt(t, tickets, 4, "P1")
		if got := f.claimOrder(t, 1); got[0] == "t_4" {
			t.Fatalf("the P1 ticket went before the cycle a P0 ticket is in (%s)", a)
		}
	}
}
