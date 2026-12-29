package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
)

// pollingFixture uses the same ten-node groups as the core idle fixture.
// Numeric refs also permit ticket.journal requests through the real API.
func pollingFixture(tb testing.TB) (*api.Server, []string) {
	tb.Helper()
	s, err := store.Open(filepath.Join(tb.TempDir(), "poll.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := s.Close(); err != nil {
			tb.Error(err)
		}
	})
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	srv := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return now }})
	tb.Cleanup(srv.Close)
	ctx := context.Background()
	var refs []string
	for g := range 8 {
		for i, p := range []string{"P3", "P2", "", "P0", "P0", "P0", "P1", "P3", "P0", "P0"} {
			ref := fmt.Sprintf("gh:acme/web#%d", g*10+i+1)
			refs = append(refs, ref)
			project := "web"
			if i == 9 {
				project = "paused"
			}
			if _, err := srv.Tickets().Create(ctx, "human:alex", ref, project); err != nil {
				tb.Fatal(err)
			}
			if p != "" {
				if _, err := srv.Tickets().SetPriority(ctx, "human:alex", ref, p); err != nil {
					tb.Fatal(err)
				}
			}
			var needs []string
			for _, n := range map[int][]int{1: {0}, 2: {0}, 3: {1, 2}, 9: {3}}[i] {
				needs = append(needs, refs[g*10+n])
			}
			if i == 4 || i == 5 {
				needs = []string{fmt.Sprintf("gh:acme/web#%d", g*10+7)}
			}
			if len(needs) > 0 {
				if _, err := srv.Tickets().SetNeeds(ctx, "system", ref, needs, nil); err != nil {
					tb.Fatal(err)
				}
			}
			var taskNeeds []string
			if i == 8 {
				taskNeeds = []string{refs[g*10+7]}
			}
			if _, err := srv.Tasks().Create(ctx, "system", core.NewTask{ID: ref, Ticket: ref, Project: project, Role: "implementer", Needs: taskNeeds}); err != nil {
				tb.Fatal(err)
			}
			if i == 4 || i == 5 {
				trigger := "complete"
				if i == 5 {
					trigger = "cancel"
				}
				if _, err := srv.Tickets().Fire(ctx, "human:alex", ref, trigger); err != nil {
					tb.Fatal(err)
				}
			} else if project == "web" {
				if _, err := srv.Tickets().SetHold(ctx, "human:alex", ref, "paused"); err != nil {
					tb.Fatal(err)
				}
			}
		}
	}
	if err := srv.Tasks().Pause(ctx, "human:alex", "paused"); err != nil {
		tb.Fatal(err)
	}
	return srv, refs
}

func pollingRequest(srv *api.Server, op, body string) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/"+op, strings.NewReader(body)))
	if w.Code != http.StatusOK {
		return w, fmt.Errorf("%s: status %d: %s", op, w.Code, w.Body)
	}
	return w, nil
}

func pollIdle(srv *api.Server, refs []string) error {
	for _, op := range []string{"ticket.list", "run.list", "task.list"} {
		if _, err := pollingRequest(srv, op, `{}`); err != nil {
			return err
		}
	}
	// topRows.fill reads every ticket journal once during each refresh.
	for _, ref := range refs {
		if _, err := pollingRequest(srv, "ticket.journal", `{"ref":"`+ref+`"}`); err != nil {
			return err
		}
	}
	return nil
}

func TestIdlePollingReturnsInheritedPrioritiesAndUnavailableTasks(t *testing.T) {
	t.Parallel()
	srv, refs := pollingFixture(t)
	if err := pollIdle(srv, refs); err != nil {
		t.Fatal(err)
	}
	w, err := pollingRequest(srv, "ticket.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	var tickets []api.TicketView
	if err := json.Unmarshal(w.Body.Bytes(), &tickets); err != nil {
		t.Fatal(err)
	}
	if len(tickets) != 80 {
		t.Fatalf("tickets = %d, want 80", len(tickets))
	}
	for _, ticket := range tickets {
		if ticket.Ref == refs[0] && ticket.Priority != "P3" {
			t.Fatalf("stored priority = %s, want P3", ticket.Priority)
		}
	}
	priorities, err := srv.Tasks().TicketPriorities(context.Background())
	if err != nil || priorities[refs[0]] != "P0" {
		t.Fatalf("effective priority = %s, %v, want P0", priorities[refs[0]], err)
	}
	w, err = pollingRequest(srv, "task.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	var tasks []core.Task
	if err := json.Unmarshal(w.Body.Bytes(), &tasks); err != nil {
		t.Fatal(err)
	}
	states := map[core.TaskState]int{}
	for _, task := range tasks {
		states[task.State]++
	}
	if len(tasks) != 80 || states[core.TaskReady] != 56 || states[core.TaskWaiting] != 8 || states[core.TaskCanceled] != 16 {
		t.Fatalf("task states = %v, want 56 ready, 8 waiting, 16 canceled", states)
	}
}

func BenchmarkIdlePolling(b *testing.B) {
	srv, refs := pollingFixture(b)
	if err := pollIdle(srv, refs); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := pollIdle(srv, refs); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkIdlePollingRates keeps fixed counts and rates for each participant.
// The reported ns/op includes the idle intervals. It is not claim latency.
func BenchmarkIdlePollingRates(b *testing.B) {
	for _, clients := range []int{0, 2} {
		b.Run(fmt.Sprintf("clients=%d", clients), func(b *testing.B) {
			srv, refs := pollingFixture(b)
			b.ResetTimer()
			for range b.N {
				var wg sync.WaitGroup
				errs := make(chan error, clients+1)
				wg.Go(func() {
					ticker := time.NewTicker(10 * time.Millisecond)
					defer ticker.Stop()
					for range 100 {
						<-ticker.C
						_, err := srv.Tasks().ClaimReadyIn(context.Background(), "agent:worker", "implementer", nil)
						var e *core.Error
						if !errors.As(err, &e) || e.Code != core.CodePaused {
							errs <- fmt.Errorf("claim: %v", err)
							return
						}
					}
				})
				for range clients {
					wg.Go(func() {
						ticker := time.NewTicker(200 * time.Millisecond)
						defer ticker.Stop()
						for range 5 {
							<-ticker.C
							if err := pollIdle(srv, refs); err != nil {
								errs <- err
								return
							}
						}
					})
				}
				wg.Wait()
				close(errs)
				for err := range errs {
					b.Fatal(err)
				}
			}
			b.ReportMetric(100, "claims/op")
			b.ReportMetric(float64(clients*5), "polls/op")
		})
	}
}
