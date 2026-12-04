package runner_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

var budgets = map[string]float64{"XS": 2, "S": 5, "M": 15, "L": 30}

func sized(t *testing.T, f *runFixture, ref, size string) {
	t.Helper()
	if _, err := f.tickets.SetSize(ctx, "system", ref, size); err != nil {
		t.Fatal(err)
	}
}

func TestARunIsCappedAtWhatIsLeftOfItsTicketsBudget(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, _ := f.readyTask(t, 1)
	sized(t, f, tk.Ref, "S")
	f.start(t)
	first := f.session(t)
	if first.spec.MaxBudgetUSD != 5 {
		t.Fatalf("the first run of an S ticket is capped at $%v, want $5", first.spec.MaxBudgetUSD)
	}
	first.finish <- harness.Result{ExitCode: 1} // spent $2, failed
	second := f.session(t)
	if second.spec.MaxBudgetUSD != 3 {
		t.Fatalf("after $2 spent the next run is capped at $%v, want $3", second.spec.MaxBudgetUSD)
	}
	second.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
}

func TestARunIsCappedAtTheSmallerOfItsOwnCostLimitAndItsTicketsBudgetLeft(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets, MaxRunCostUSD: 3}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2.5}})
	tk, _ := f.readyTask(t, 5)
	sized(t, f, tk.Ref, "S")
	f.start(t)
	first := f.session(t)
	if first.spec.MaxBudgetUSD != 3 {
		t.Fatalf("the first run of an S ticket ($5) is capped at $%v, want the run limit of $3", first.spec.MaxBudgetUSD)
	}
	first.finish <- harness.Result{ExitCode: 1} // spent $2.50, failed
	second := f.session(t)
	if second.spec.MaxBudgetUSD != 2.5 {
		t.Fatalf("after $2.50 spent the next run is capped at $%v, want the $2.50 left of the ticket's budget", second.spec.MaxBudgetUSD)
	}
	second.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
}

func TestNoRunStartsWhenTheTicketsBudgetIsSpent(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := f.readyTask(t, 2)
	sized(t, f, tk.Ref, "XS")
	f.start(t)
	f.session(t).finish <- harness.Result{ExitCode: 1} // spent all $2
	if blocked := f.waitTask(t, task.ID, core.TaskBlocked); blocked.BlockKind != "budget_exceeded" {
		t.Fatalf("block kind = %q, want budget_exceeded", blocked.BlockKind)
	}
	select {
	case s := <-f.h.started:
		t.Fatalf("a run started with the budget spent: %+v", s.spec.MaxBudgetUSD)
	default:
	}
}

func TestATaskBlockedForBudgetLeavesItsTicketHeld(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := f.readyTask(t, 4)
	sized(t, f, tk.Ref, "XS")
	f.start(t)
	f.session(t).finish <- harness.Result{ExitCode: 1} // spent all $2
	f.waitTask(t, task.ID, core.TaskBlocked)
	// The hold follows the block; under parallel tests it can land later.
	f.waitEvent(t, core.EventTicketHoldSet)
	held, err := f.tickets.Get(ctx, tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if held.Hold != "budget_exceeded" {
		t.Fatalf("hold = %q, want budget_exceeded", held.Hold)
	}
}

func TestTicketsThatShareABudgetSpendItTogether(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 4}})
	parent, task := f.readyTask(t, 3)
	sized(t, f, parent.Ref, "M")
	f.start(t)
	s := f.session(t) // the parent's run spends $4 and is done
	if _, err := f.runner.Runs().Complete(ctx, s.spec.Env["ISTARI_RUN"], "done"); err != nil {
		t.Fatal(err)
	}
	s.finish <- harness.Result{ExitCode: 0}
	f.waitTask(t, task.ID, core.TaskCompleted)
	// The parent's implementer files a ticket (istari ticket create): not a
	// child of a split, so it shares the parent's budget.
	child, err := f.tickets.CreateWith(ctx, "agent:implementer-1", core.NewTicket{Ref: "gh:acme/web#30", Project: "web", Title: "Found", BudgetOf: parent.Ref})
	if err != nil {
		t.Fatal(err)
	}
	sized(t, f, child.Ref, "S")
	f.fire(t, child.Ref, "accept", "start")
	if _, err := f.tasks.Create(ctx, "system", core.NewTask{Ticket: child.Ref, Project: "web", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	c := f.session(t)
	defer c.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if c.spec.MaxBudgetUSD != 11 {
		t.Fatalf("the child's run is capped at $%v, want the parent's M budget of $15 less the $4 spent", c.spec.MaxBudgetUSD)
	}
}

func TestAGrandchildSharesTheBudgetOfTheFirstTicket(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 4}})
	first := f.ticket(t, 40, "First")
	sized(t, f, first.Ref, "L")
	var chain []string
	ref := first.Ref
	for n, size := range []string{"S", "XS"} { // a child, then its child
		tk, err := f.tickets.CreateWith(ctx, "agent:planner-1", core.NewTicket{Ref: fmt.Sprintf("gh:acme/web#%d", 41+n), Project: "web", BudgetOf: ref})
		if err != nil {
			t.Fatal(err)
		}
		sized(t, f, tk.Ref, size)
		f.fire(t, tk.Ref, "accept", "start")
		ref = tk.Ref
		chain = append(chain, ref)
	}
	f.start(t)
	// The child spends $4 and is done.
	task, err := f.tasks.Create(ctx, "system", core.NewTask{Ticket: chain[0], Project: "web", Role: "implementer"})
	if err != nil {
		t.Fatal(err)
	}
	s := f.session(t)
	if _, err := f.runner.Runs().Complete(ctx, s.spec.Env["ISTARI_RUN"], "done"); err != nil {
		t.Fatal(err)
	}
	s.finish <- harness.Result{ExitCode: 0}
	f.waitTask(t, task.ID, core.TaskCompleted)
	if _, err := f.tasks.Create(ctx, "system", core.NewTask{Ticket: chain[1], Project: "web", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	g := f.session(t)
	defer g.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if g.spec.MaxBudgetUSD != 26 {
		t.Fatalf("the grandchild's run is capped at $%v, want the first ticket's L budget of $30 less the child's $4", g.spec.MaxBudgetUSD)
	}
}

// spendAndFinish lets a ticket's task run once, spend what the harness
// reports and complete.
func spendAndFinish(t *testing.T, f *runFixture, taskID string) {
	t.Helper()
	s := f.session(t)
	if _, err := f.runner.Runs().Complete(ctx, s.spec.Env["ISTARI_RUN"], "done"); err != nil {
		t.Fatal(err)
	}
	s.finish <- harness.Result{ExitCode: 0}
	f.waitTask(t, taskID, core.TaskCompleted)
}

// split splits parent into a child with the given number and size, as the
// planner does (T5), and starts the child.
func split(t *testing.T, f *runFixture, parent string, n int, size string) core.Ticket {
	t.Helper()
	child, err := f.tickets.CreateWith(ctx, "agent:planner-1", core.NewTicket{Ref: fmt.Sprintf("gh:acme/web#%d", n), Project: "web", Title: "Child", BudgetOf: parent})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.SetChildren(ctx, "agent:planner-1", parent, []string{child.Ref}); err != nil {
		t.Fatal(err)
	}
	sized(t, f, child.Ref, size)
	f.fire(t, child.Ref, "accept", "start")
	return child
}

func implement(t *testing.T, f *runFixture, ref string) core.Task {
	t.Helper()
	task, err := f.tasks.Create(ctx, "system", core.NewTask{Ticket: ref, Project: "web", Role: "implementer"})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestAChildOfASplitHasABudgetOfItsOwnSize(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 4}})
	parent, task := f.readyTask(t, 50)
	sized(t, f, parent.Ref, "M")
	f.start(t)
	spendAndFinish(t, f, task.ID) // the planner spends $4 on the parent
	sized(t, f, parent.Ref, "XL") // too large: the planner splits it
	child := split(t, f, parent.Ref, 51, "S")
	implement(t, f, child.Ref)
	c := f.session(t)
	defer c.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if c.spec.MaxBudgetUSD != 5 {
		t.Fatalf("the split child's run is capped at $%v, want its own S budget of $5", c.spec.MaxBudgetUSD)
	}
}

func TestATicketFiledWhileWorkingOnASplitChildSharesTheChildsBudget(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 4}})
	parent, task := f.readyTask(t, 60)
	sized(t, f, parent.Ref, "M")
	f.start(t)
	spendAndFinish(t, f, task.ID) // the planner spends $4 on the parent
	sized(t, f, parent.Ref, "XL")
	child := split(t, f, parent.Ref, 61, "S")
	spendAndFinish(t, f, implement(t, f, child.Ref).ID) // the child spends $4 of its $5
	// The child's implementer files a ticket (istari ticket create).
	filed, err := f.tickets.CreateWith(ctx, "agent:implementer-1", core.NewTicket{Ref: "gh:acme/web#62", Project: "web", Title: "Found", BudgetOf: child.Ref})
	if err != nil {
		t.Fatal(err)
	}
	sized(t, f, filed.Ref, "L")
	f.fire(t, filed.Ref, "accept", "start")
	implement(t, f, filed.Ref)
	g := f.session(t)
	defer g.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if g.spec.MaxBudgetUSD != 1 {
		t.Fatalf("the filed ticket's run is capped at $%v, want the child's S budget of $5 less the child's $4", g.spec.MaxBudgetUSD)
	}
}

// spendTheBudget lets an XS ticket's only run spend all of its $2, so its
// task is blocked budget_exceeded and the ticket is held.
func spendTheBudget(t *testing.T, f *runFixture, n int) (core.Ticket, core.Task) {
	t.Helper()
	tk, task := f.readyTask(t, n)
	sized(t, f, tk.Ref, "XS")
	f.start(t)
	f.session(t).finish <- harness.Result{ExitCode: 1} // spent all $2
	f.waitTask(t, task.ID, core.TaskBlocked)
	f.waitEvent(t, core.EventTicketHoldSet)
	return tk, task
}

func TestLiftingABudgetHoldAfterRaisingTheSizeRunsTheTaskAgain(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, _ := spendTheBudget(t, f, 70)
	sized(t, f, tk.Ref, "S")
	lifted, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, false)
	if err != nil {
		t.Fatal(err)
	}
	if lifted.Hold != "" {
		t.Fatalf("hold = %q after lifting, want none", lifted.Hold)
	}
	s := f.session(t) // the task is ready again and handed out
	defer s.Stop(0)   //nolint:errcheck // the fake session's Stop always returns nil
	if s.spec.MaxBudgetUSD != 3 {
		t.Fatalf("the next run is capped at $%v, want the S budget of $5 less the $2 spent", s.spec.MaxBudgetUSD)
	}
}

func TestABudgetHoldIsNotLiftedWhileTheBudgetIsStillSpent(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := spendTheBudget(t, f, 71)
	_, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, false)
	var refused *core.Error
	if !errors.As(err, &refused) || refused.Code != core.CodeInvalidState {
		t.Fatalf("LiftBudgetHold with the size unchanged = %v, want invalid_state", err)
	}
	for _, want := range []string{"size label", "--anyway"} {
		if !strings.Contains(refused.Message, want) {
			t.Errorf("refusal %q does not name %q", refused.Message, want)
		}
	}
	if held, _ := f.tickets.Get(ctx, tk.Ref); held.Hold != "budget_exceeded" {
		t.Fatalf("hold = %q after the refusal, want budget_exceeded", held.Hold)
	}
	if got, _ := f.tasks.Get(ctx, task.ID); got.State != core.TaskBlocked {
		t.Fatalf("task is %s after the refusal, want blocked", got.State)
	}
}

func TestLiftingABudgetHoldRefusesAnotherHoldAndNamesItsCommand(t *testing.T) {
	t.Parallel()
	for n, c := range []struct{ hold, command string }{
		{"paused", "istari ticket resume"},
		{"attempts_exhausted", "istari ticket retry"},
	} {
		t.Run(c.hold, func(t *testing.T) {
			t.Parallel()
			f := newRunner(t, runner.RunnerOptions{Budgets: budgets})
			tk, _ := f.readyTask(t, 80+n)
			if _, err := f.tickets.SetHold(ctx, "system", tk.Ref, c.hold); err != nil {
				t.Fatal(err)
			}
			_, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, true)
			var refused *core.Error
			if !errors.As(err, &refused) || refused.Code != core.CodeInvalidState || !strings.Contains(refused.Message, c.command) {
				t.Fatalf("LiftBudgetHold on a %s hold = %v, want invalid_state naming %s", c.hold, err, c.command)
			}
			if held, _ := f.tickets.Get(ctx, tk.Ref); held.Hold != c.hold {
				t.Fatalf("hold = %q after the refusal, want %s", held.Hold, c.hold)
			}
		})
	}
}

func TestABudgetHoldIsLiftedAnywayWithoutRaisingTheSize(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := spendTheBudget(t, f, 72)
	lifted, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, true)
	if err != nil {
		t.Fatal(err)
	}
	if lifted.Hold != "" {
		t.Fatalf("hold = %q after lifting anyway, want none", lifted.Hold)
	}
	unblocked := f.waitEvent(t, "task.unblocked")
	if !strings.Contains(string(unblocked.Payload), "budget_exceeded") {
		t.Fatalf("task.unblocked = %s, want the budget_exceeded block of %s lifted", unblocked.Payload, task.ID)
	}
}

func TestLiftingABudgetHoldAnywayLetsTheNextRunStart(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, _ := spendTheBudget(t, f, 73)
	if _, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, true); err != nil {
		t.Fatal(err)
	}
	s := f.session(t)
	defer s.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if s.spec.MaxBudgetUSD != 2 {
		t.Fatalf("the run let start anyway is capped at $%v, want the XS budget of $2", s.spec.MaxBudgetUSD)
	}
	if held, _ := f.tickets.Get(ctx, tk.Ref); held.Hold != "" {
		t.Fatalf("hold = %q while the run let start anyway runs, want none", held.Hold)
	}
}

func TestARunLetStartAnywayStartsAfterADaemonRestart(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := f.readyTask(t, 75)
	sized(t, f, tk.Ref, "XS")
	stop := f.start(t)
	f.session(t).finish <- harness.Result{ExitCode: 1} // spent all $2
	f.waitTask(t, task.ID, core.TaskBlocked)
	f.waitEvent(t, core.EventTicketHoldSet)
	stop()
	if _, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, true); err != nil {
		t.Fatal(err)
	}
	// The daemon restarts: a new runner over the same store.
	f.runner = runner.New(f.store, f.tasks, f.tickets, runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + f.root + "/remotes"}), runner.RunnerOptions{
		Budgets: budgets, DataDir: f.data, Projects: []string{"web"}, Lease: time.Minute,
		Slots: []runner.Slot{{Profile: "implementer-1", Role: "implementer", Harness: harness.Profile{Harness: f.h.name}}},
	})
	f.start(t)
	s := f.session(t)
	defer s.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if s.spec.MaxBudgetUSD != 2 {
		t.Fatalf("the run let start anyway is capped at $%v after a restart, want the XS budget of $2", s.spec.MaxBudgetUSD)
	}
}

func TestAnUnholdAnywayIsUsedUpByTheNextRunEvenWithBudgetLeft(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := f.readyTask(t, 76)
	sized(t, f, tk.Ref, "XS")
	stop := f.start(t)
	f.session(t).finish <- harness.Result{ExitCode: 1} // spent all $2
	f.waitTask(t, task.ID, core.TaskBlocked)
	f.waitEvent(t, core.EventTicketHoldSet)
	stop()
	if _, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, true); err != nil {
		t.Fatal(err)
	}
	sized(t, f, tk.Ref, "S") // before the next claim: $3 left
	f.start(t)
	spendAndFinish(t, f, task.ID) // a run with budget left, $4 spent in all
	sized(t, f, tk.Ref, "XS")     // spent again
	next := implement(t, f, tk.Ref)
	if blocked := f.waitTask(t, next.ID, core.TaskBlocked); blocked.BlockKind != "budget_exceeded" {
		t.Fatalf("block kind = %q, want budget_exceeded", blocked.BlockKind)
	}
	select {
	case s := <-f.h.started:
		t.Fatalf("an unhold --anyway that no run needed let a later run start: capped at $%v", s.spec.MaxBudgetUSD)
	case <-time.After(time.Second):
	}
}

func TestLiftingABudgetHoldAnywayLetsOnlyOneRunStart(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: budgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
	tk, task := spendTheBudget(t, f, 74)
	if _, err := f.runner.LiftBudgetHold(ctx, "human:alex", tk.Ref, true); err != nil {
		t.Fatal(err)
	}
	f.session(t).finish <- harness.Result{ExitCode: 1} // spent another $2, failed
	if blocked := f.waitTask(t, task.ID, core.TaskBlocked); blocked.BlockKind != "budget_exceeded" {
		t.Fatalf("block kind = %q after the run let start anyway, want budget_exceeded", blocked.BlockKind)
	}
	f.waitHold(t, tk.Ref, "budget_exceeded") // the hold follows the block
	select {
	case s := <-f.h.started:
		t.Fatalf("a second run started after one unhold --anyway: capped at $%v", s.spec.MaxBudgetUSD)
	default:
	}
}

// filedBudgets are budgets in which every $4 run fits its cap: a run that
// spends more than its cap is stopped for budget, so B's first run must not
// outspend what A left.
var filedBudgets = map[string]float64{"S": 8, "M": 12}

// fileAndSpend lets ticket A (S, $8) spend $4, then files ticket B from it, as
// an implementer does, with size M, and lets B spend $4: the shared $8 is
// spent.
func fileAndSpend(t *testing.T, f *runFixture, n int) (a, b core.Ticket) {
	t.Helper()
	a, task := f.readyTask(t, n)
	sized(t, f, a.Ref, "S")
	f.start(t)
	spendAndFinish(t, f, task.ID)
	b, err := f.tickets.CreateWith(ctx, "agent:implementer-1", core.NewTicket{Ref: fmt.Sprintf("gh:acme/web#%d", n+1), Project: "web", Title: "Found", BudgetOf: a.Ref})
	if err != nil {
		t.Fatal(err)
	}
	sized(t, f, b.Ref, "M")
	f.fire(t, b.Ref, "accept", "start")
	spendAndFinish(t, f, implement(t, f, b.Ref).ID)
	return a, b
}

func TestAnAdmittedFiledTicketCountsAgainstABudgetOfItsOwnSize(t *testing.T) {
	t.Parallel()
	// The runner's and the admission's clock, in Unix nanoseconds. It starts
	// two hours back, so that an hour on it stays behind the task leases,
	// which run on the wall clock.
	var now atomic.Int64
	now.Store(time.Now().Add(-2 * time.Hour).UnixNano())
	clock := func() time.Time { return time.Unix(0, now.Load()).UTC() }
	f := newRunner(t, runner.RunnerOptions{Budgets: filedBudgets, Clock: clock}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 4}})
	a, b := fileAndSpend(t, f, 80)
	// A human admits B an hour after B's first run started.
	now.Add(int64(time.Hour))
	admit := core.NewTickets(f.store, core.TicketOptions{Clock: clock})
	if _, err := admit.OwnBudget(ctx, "human:alex", b.Ref); err != nil {
		t.Fatal(err)
	}
	next := implement(t, f, b.Ref)
	s := f.session(t)
	if s.spec.MaxBudgetUSD != 12 {
		t.Fatalf("B's run after the admission is capped at $%v, want its own M budget of $12", s.spec.MaxBudgetUSD)
	}
	if _, err := f.runner.Runs().Complete(ctx, s.spec.Env["ISTARI_RUN"], "done"); err != nil {
		t.Fatal(err)
	}
	s.finish <- harness.Result{ExitCode: 0}
	f.waitTask(t, next.ID, core.TaskCompleted)
	// B's earlier $4 stays on A's budget: A's $8 is still spent.
	if blocked := f.waitTask(t, implement(t, f, a.Ref).ID, core.TaskBlocked); blocked.BlockKind != "budget_exceeded" {
		t.Fatalf("A's task block kind = %q, want budget_exceeded", blocked.BlockKind)
	}
}

func TestAFiledTicketNoHumanAdmittedIsBlockedByTheSharedBudget(t *testing.T) {
	t.Parallel()
	f := newRunner(t, runner.RunnerOptions{Budgets: filedBudgets}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 4}})
	_, b := fileAndSpend(t, f, 90)
	if blocked := f.waitTask(t, implement(t, f, b.Ref).ID, core.TaskBlocked); blocked.BlockKind != "budget_exceeded" {
		t.Fatalf("B's task block kind = %q, want budget_exceeded", blocked.BlockKind)
	}
}

// budgetedImplementer starts the run of an XS ticket ($2) #n with stop
// checkpoints and a live session, and writes a file in its worktree, as an
// agent at work does.
// maxRunTokens is the token limit of a run ([defaults] max_run_tokens); 0:
// none.
func budgetedImplementer(t *testing.T, n int, maxRunTokens int) (*runFixture, core.Ticket, core.Task, fakeSession) {
	t.Helper()
	f := newRunner(t, runner.RunnerOptions{})
	f.h.live = true
	ws := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	f.runner = runner.New(f.store, f.tasks, f.tickets, ws, runner.RunnerOptions{
		Budgets: budgets, MaxRunTokens: maxRunTokens, DataDir: f.data, Projects: []string{"web"}, Lease: time.Minute,
		Slots:       []runner.Slot{{Profile: "implementer-1", Role: "implementer", Harness: harness.Profile{Harness: f.h.name}}},
		Checkpoints: runner.NewCheckpoints(ws, journal.New(nil, f.store, nil), nil, "serialize"),
	})
	tk, task := f.readyTask(t, n)
	sized(t, f, tk.Ref, "XS")
	f.start(t)
	s := f.session(t)
	if err := os.WriteFile(filepath.Join(s.spec.Workdir, "spent-work.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f, tk, task, s
}

// stoppedForBudget checks the end of a run that spent its budget: one stop
// checkpoint, the task blocked budget_exceeded with no attempt spent, and
// the ticket held budget_exceeded.
func stoppedForBudget(t *testing.T, f *runFixture, tk core.Ticket, task core.Task) {
	t.Helper()
	blocked := f.waitTask(t, task.ID, core.TaskBlocked)
	if blocked.BlockKind != "budget_exceeded" || blocked.Attempts != 0 {
		t.Fatalf("the task is blocked %q with %d attempts, want budget_exceeded with none spent", blocked.BlockKind, blocked.Attempts)
	}
	if events := f.events(t, "journal.checkpoint"); len(events) != 1 || events[0].Ticket != tk.Ref {
		t.Fatalf("checkpoints = %d, want one for the stopped run", len(events))
	}
	f.waitHold(t, tk.Ref, "budget_exceeded")
}

func TestARunWhoseUsagePassesItsBudgetIsStoppedWithACheckpoint(t *testing.T) {
	t.Parallel()
	// $3 reported while the run goes on, past the XS budget of $2.
	f, tk, task, s := budgetedImplementer(t, 100, 0)
	s.out <- harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 3}}
	stoppedForBudget(t, f, tk, task)
}

// The estimate of a running run does not count against a budget (spec
// section 7.5): Usage stays empty until the run ends.
func TestTheRunRecordHoldsTheEstimateButNoUsageWhileTheRunGoesOn(t *testing.T) {
	t.Parallel()
	f, _, _, s := budgetedImplementer(t, 104, 0)
	defer s.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	s.out <- harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{InputTokens: 100, CostUSD: 0.5}}
	s.out <- harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{OutputTokens: 50, CostUSD: 0.25}}
	want := harness.Usage{InputTokens: 100, OutputTokens: 50, CostUSD: 0.75}
	id := s.spec.Env["ISTARI_RUN"]
	for deadline := time.Now().Add(waitFor); ; time.Sleep(20 * time.Millisecond) {
		run, err := f.runner.Runs().Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if run.Usage != (harness.Usage{}) {
			t.Fatalf("the running run %s has usage %+v, want none until it ends", id, run.Usage)
		}
		if run.Estimate == want && run.State == runner.RunRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the running run %s has estimate %+v, want the total of its usage events %+v", id, run.Estimate, want)
		}
	}
}

func TestARunWhoseTokensPassItsTokenLimitEndsAsABudgetStop(t *testing.T) {
	t.Parallel()
	// 600 + 500 input and output tokens pass the limit of 1000; the $0.20
	// they cost leave the XS budget of $2.
	f, tk, task, s := budgetedImplementer(t, 103, 1000)
	s.out <- harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{InputTokens: 600, CostUSD: 0.1}}
	s.out <- harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{OutputTokens: 500, CostUSD: 0.1}}
	stoppedForBudget(t, f, tk, task)
}

func TestTheHarnesssFinalCostCountsAgainstTheBudgetEvenBelowTheEstimate(t *testing.T) {
	t.Parallel()
	f, tk, task, s := budgetedImplementer(t, 101, 0)
	s.out <- harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 1.5}} // the estimate
	if _, err := f.runner.Runs().Complete(ctx, s.spec.Env["ISTARI_RUN"], "done"); err != nil {
		t.Fatal(err)
	}
	s.finish <- harness.Result{ExitCode: 0, Usage: harness.Usage{CostUSD: 0.5}} // the harness's own figure
	f.waitTask(t, task.ID, core.TaskCompleted)
	implement(t, f, tk.Ref)
	next := f.session(t)
	defer next.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if next.spec.MaxBudgetUSD != 1.5 {
		t.Fatalf("the next run is capped at $%v, want the XS budget of $2 less the harness's $0.50", next.spec.MaxBudgetUSD)
	}
}

func TestARunTheHarnessEndsAtItsOwnBudgetCapEndsAsABudgetStop(t *testing.T) {
	t.Parallel()
	f, tk, task, s := budgetedImplementer(t, 102, 0)
	// Claude Code ends the run at --max-budget-usd; istari stopped nothing.
	s.finish <- harness.Result{ExitCode: 1, Failed: true, Reason: "error_max_budget_usd", BudgetSpent: true, Usage: harness.Usage{CostUSD: 2.01}}
	stoppedForBudget(t, f, tk, task)
}

// waitHold waits until the ticket's hold is want. It reads the hold rather
// than waiting on a ticket.hold_set event, since a ticket held a second time
// already has the first.
func (f *runFixture) waitHold(t *testing.T, ref, want string) {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for {
		tk, err := f.tickets.Get(ctx, ref)
		if err == nil && tk.Hold == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hold of %s = %q, want %q", ref, tk.Hold, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// dayClock is a clock a test moves by hand, from noon on 1 December 2026 in
// the daemon's local time.
type dayClock struct{ now atomic.Int64 }

func newDayClock() *dayClock {
	c := &dayClock{}
	c.now.Store(time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local).UnixNano())
	return c
}

func (c *dayClock) Now() time.Time      { return time.Unix(0, c.now.Load()) }
func (c *dayClock) add(d time.Duration) { c.now.Add(int64(d)) }

// spendTheDay runs ticket #n to completion at a cost of $2, the whole daily
// budget of the fixture.
func spendTheDay(t *testing.T, f *runFixture, n int) {
	t.Helper()
	_, task := f.readyTask(t, n)
	f.start(t)
	s := f.session(t)
	if _, err := f.runner.Runs().Complete(ctx, s.spec.Env["ISTARI_RUN"], "done"); err != nil {
		t.Fatal(err)
	}
	s.finish <- harness.Result{ExitCode: 0}
	f.waitTask(t, task.ID, core.TaskCompleted)
}

// dailyCapped is a runner with a daily budget of $2 whose every run costs $2.
func dailyCapped(t *testing.T, clock *dayClock) *runFixture {
	t.Helper()
	return newRunner(t, runner.RunnerOptions{DailyBudgetUSD: 2, Clock: clock.Now, Poll: 20 * time.Millisecond}, harness.Event{Kind: harness.EventUsage, Usage: harness.Usage{CostUSD: 2}})
}

func TestDailySpendSumsTheCostOfTheRunsThatStartedOnTheLocalDay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	runs := []runner.Run{
		{ID: "early", Started: time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local), Usage: harness.Usage{CostUSD: 1.25}},
		{ID: "late", Started: time.Date(2026, 12, 1, 23, 59, 0, 0, time.Local), Usage: harness.Usage{CostUSD: 3.5}},
		{ID: "yesterday", Started: time.Date(2026, 11, 30, 23, 59, 59, 0, time.Local), Usage: harness.Usage{CostUSD: 7}},
		{ID: "tomorrow", Started: time.Date(2026, 12, 2, 0, 0, 0, 0, time.Local), Usage: harness.Usage{CostUSD: 11}},
	}
	if got := runner.DailySpend(runs, now); got != 4.75 {
		t.Fatalf("DailySpend = %v, want 4.75: the two runs of 1 December", got)
	}
	if got := runner.DailySpend(nil, now); got != 0 {
		t.Fatalf("DailySpend of no runs = %v, want 0", got)
	}
}

func TestNoRunStartsWhenTheDaysSpendReachesTheDailyBudget(t *testing.T) {
	t.Parallel()
	f := dailyCapped(t, newDayClock())
	spendTheDay(t, f, 1)
	tk, task := f.readyTask(t, 2)
	released := f.waitEvent(t, "task.released")
	if released.Task != task.ID {
		t.Fatalf("task.released is of %q, want %q", released.Task, task.ID)
	}
	select {
	case s := <-f.h.started:
		t.Fatalf("a run of %s started with the day's budget spent", s.spec.Env["ISTARI_TASK"])
	default:
	}
	if got, _ := f.tasks.Get(ctx, task.ID); got.Attempts != 0 {
		t.Fatalf("attempts = %d after a start refused by the daily budget, want 0", got.Attempts)
	}
	if held, _ := f.tickets.Get(ctx, tk.Ref); held.Hold != "" {
		t.Fatalf("hold = %q, want none: the daily budget holds no ticket", held.Hold)
	}
}

func TestRunsStartAgainOnTheNextDayWithoutAHuman(t *testing.T) {
	t.Parallel()
	clock := newDayClock()
	f := dailyCapped(t, clock)
	spendTheDay(t, f, 1)
	_, task := f.readyTask(t, 2)
	f.waitEvent(t, "task.released")
	clock.add(12 * time.Hour) // midnight: the next day
	s := f.session(t)
	defer s.Stop(0) //nolint:errcheck // the fake session's Stop always returns nil
	if s.spec.Env["ISTARI_TASK"] != task.ID {
		t.Fatalf("the run on the next day is of task %q, want %q", s.spec.Env["ISTARI_TASK"], task.ID)
	}
}

func TestTheFirstStartRefusedOnADayRecordsTheDailyBudgetExhaustedOnce(t *testing.T) {
	t.Parallel()
	f := dailyCapped(t, newDayClock())
	spendTheDay(t, f, 1)
	f.readyTask(t, 2)
	// The slot claims again after each poll; wait for three refusals.
	for deadline := time.Now().Add(waitFor); len(f.events(t, "task.released")) < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d task.released events, want 3 refused starts", len(f.events(t, "task.released")))
		}
	}
	exhausted := f.events(t, runner.EventBudgetDailyExhausted)
	if len(exhausted) != 1 {
		t.Fatalf("%d %s events after three refused starts, want 1", len(exhausted), runner.EventBudgetDailyExhausted)
	}
	var payload struct {
		Day      string  `json:"day"`
		SpentUSD float64 `json:"spent_usd"`
		CapUSD   float64 `json:"cap_usd"`
	}
	if err := json.Unmarshal(exhausted[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Day != "2026-12-01" || payload.SpentUSD != 2 || payload.CapUSD != 2 {
		t.Fatalf("%s = %s, want day 2026-12-01, spent $2 and cap $2", runner.EventBudgetDailyExhausted, exhausted[0].Payload)
	}
}
