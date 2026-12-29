package core_test

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
)

type idleFixture struct {
	store   *store.SQLite
	tasks   *core.Tasks
	tickets *core.Tickets
	want    map[string]string
}

func idleRef(group int, node string) string {
	return fmt.Sprintf("gh:acme/web#%d%s", group, node)
}

func newIdleFixture(tb testing.TB, groups int, mode string) *idleFixture {
	tb.Helper()
	s, err := store.Open(filepath.Join(tb.TempDir(), "idle.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := s.Close(); err != nil {
			tb.Error(err)
		}
	})
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	f := &idleFixture{store: s, tasks: core.NewTasks(s, core.TaskOptions{Clock: func() time.Time { return now }}), tickets: core.NewTickets(s, core.TicketOptions{Clock: func() time.Time { return now }}), want: map[string]string{}}
	for g := range groups {
		// A shared diamond, a chain, finished sources, and separate task needs.
		for _, n := range []struct {
			id, priority, effective, project, finish string
			needs                                    []string
		}{
			{"a", "P3", "P0", "web", "", nil},
			{"b", "P2", "P0", "web", "", []string{"a"}},
			{"c", "", "P0", "web", "", []string{"a"}},
			{"d", "P0", "P0", "web", "", []string{"b", "c"}},
			{"e", "P0", "P0", "web", "complete", []string{"u"}},
			{"f", "P0", "P0", "web", "cancel", []string{"u"}},
			{"u", "P1", "P1", "web", "", nil},
			{"x", "P3", "P3", "web", "", nil},
			{"y", "P0", "P0", "web", "", nil},
			{"p", "P0", "P0", "paused", "", []string{"d"}},
		} {
			ref := idleRef(g, n.id)
			if _, err := f.tickets.Create(ctx, "human:alex", ref, n.project); err != nil {
				tb.Fatal(err)
			}
			if n.priority != "" {
				if _, err := f.tickets.SetPriority(ctx, "human:alex", ref, n.priority); err != nil {
					tb.Fatal(err)
				}
			}
			var needs []string
			for _, id := range n.needs {
				needs = append(needs, idleRef(g, id))
			}
			if len(needs) > 0 {
				if _, err := f.tickets.SetNeeds(ctx, "system", ref, needs, nil); err != nil {
					tb.Fatal(err)
				}
			}
			if mode != "no-ready" {
				var taskNeeds []string
				if n.id == "y" {
					taskNeeds = []string{idleRef(g, "x")}
				}
				if _, err := f.tasks.Create(ctx, "system", core.NewTask{ID: ref, Ticket: ref, Project: n.project, Role: "implementer", Needs: taskNeeds}); err != nil {
					tb.Fatal(err)
				}
			}
			if n.finish != "" {
				if _, err := f.tickets.Fire(ctx, "human:alex", ref, n.finish); err != nil {
					tb.Fatal(err)
				}
			} else if n.id == "d" || mode == "held" || (mode == "paused" && n.project != "paused") {
				if _, err := f.tickets.SetHold(ctx, "human:alex", ref, "paused"); err != nil {
					tb.Fatal(err)
				}
			}
			f.want[ref] = n.effective
		}
	}
	if err := f.tasks.Pause(ctx, "human:alex", "paused"); err != nil {
		tb.Fatal(err)
	}
	if mode == "global" {
		if err := f.tasks.Pause(ctx, "human:alex", ""); err != nil {
			tb.Fatal(err)
		}
	}
	return f
}

func TestSharedPrioritiesAndClaimOrder(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"mixed", "no-ready", "held", "paused", "global"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newIdleFixture(t, 1, mode)
			got, err := f.tasks.TicketPriorities(ctx)
			if err != nil || !maps.Equal(got, f.want) {
				t.Fatalf("priorities = %v, %v; want %v", got, err, f.want)
			}
			var order []string
			if mode == "mixed" {
				for range 5 {
					lease, err := f.tasks.ClaimReadyIn(ctx, "human:alex", "implementer", nil)
					if err != nil {
						t.Fatal(err)
					}
					order = append(order, lease.Task)
				}
				want := []string{idleRef(0, "a"), idleRef(0, "b"), idleRef(0, "c"), idleRef(0, "x"), idleRef(0, "u")}
				if !slices.Equal(order, want) {
					t.Fatalf("claim order = %v, want %v", order, want)
				}
			}
			_, err = f.tasks.ClaimReadyIn(ctx, "agent:worker", "implementer", nil)
			code := core.CodeNoReadyTask
			if mode == "mixed" || mode == "paused" || mode == "global" {
				code = core.CodePaused
			}
			assertCode(t, err, code)
		})
	}
}

func BenchmarkIdleGraph(b *testing.B) {
	b.Logf("toolchain: %s", runtime.Version())
	for _, groups := range []int{1, 8, 32} {
		for _, op := range []string{"priorities", "tickets", "tasks"} {
			b.Run(fmt.Sprintf("%s/%d", op, groups), func(b *testing.B) {
				f := newIdleFixture(b, groups, "mixed")
				if got, err := f.tasks.TicketPriorities(ctx); err != nil || !maps.Equal(got, f.want) {
					b.Fatalf("priorities = %v, %v; want %v", got, err, f.want)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					var err error
					switch op {
					case "priorities":
						_, err = f.tasks.TicketPriorities(ctx)
					case "tickets":
						_, err = f.tickets.List(ctx)
					case "tasks":
						_, err = f.tasks.List(ctx)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkIdleClaims(b *testing.B) {
	for _, mode := range []string{"no-ready", "held", "paused", "global", "mixed"} {
		b.Run(mode, func(b *testing.B) {
			f := newIdleFixture(b, 8, mode)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				// Bound event history in successful-claim samples. Rebuild and
				// release are outside timing; production history is unchanged.
				if mode == "mixed" && i > 0 && i%128 == 0 {
					b.StopTimer()
					f = newIdleFixture(b, 8, mode)
					b.StartTimer()
				}
				lease, err := f.tasks.ClaimReadyIn(ctx, "agent:worker", "implementer", nil)
				b.StopTimer()
				if mode == "mixed" {
					if err != nil || lease.Task != idleRef(0, "a") {
						b.Fatalf("claim = %v, %v; want 0a", lease, err)
					}
					if err := f.tasks.Release(ctx, lease); err != nil {
						b.Fatal(err)
					}
				} else {
					code := core.CodeNoReadyTask
					if mode == "paused" || mode == "global" {
						code = core.CodePaused
					}
					var e *core.Error
					if !errors.As(err, &e) || e.Code != code {
						b.Fatalf("claim error = %v, want %s", err, code)
					}
				}
				b.StartTimer()
			}
		})
	}
}
