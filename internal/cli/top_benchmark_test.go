package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tui"
)

// idleTraffic measures real HTTP responses and all projection list reads,
// including the task read in ticket.list and the run read in budget.daily.
type idleTraffic struct {
	store.Store
	mu           sync.Mutex // serializes measurements from independent HTTP clients
	requests     map[string]int
	lists        map[string]int
	bytes        int
	requestBytes int64
}

func (s *idleTraffic) List(ctx context.Context, kind string) ([]store.Record, error) {
	s.mu.Lock()
	s.lists[kind]++
	s.mu.Unlock()
	return s.Store.List(ctx, kind)
}

func (s *idleTraffic) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = map[string]int{}
	s.lists = map[string]int{}
	s.bytes = 0
	s.requestBytes = 0
}

type idleResponse struct {
	http.ResponseWriter
	bytes int
}

func (w *idleResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

// idleFixture uses seed 508: 263 tickets in two projects, 2600 completed
// tasks, 1200 completed runs and four ready tasks. No runner is started.
func idleFixture(tb testing.TB, scale int) (*cli.Options, *idleTraffic) {
	tb.Helper()
	dir, err := os.MkdirTemp("", "top508")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	db, err := store.Open(filepath.Join(dir, "history.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	refs := make([]string, 263)
	projects := make([]string, 263)
	write := func(kind, id, ticket string, value any) {
		tb.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := db.Append(ctx, store.Event{Type: kind + ".seeded", At: at, Ticket: ticket}, store.Change{Kind: kind, ID: id, Data: data}); err != nil {
			tb.Fatal(err)
		}
	}
	for i := range refs {
		project, repo := "billing", "service"
		if i%2 == 1 {
			project, repo = "search", "search"
		}
		refs[i], projects[i] = fmt.Sprintf("gh:acme/%s#%d", repo, i+1), project
		state := core.TicketDone
		if i < 4 {
			state = core.TicketInProgress
		}
		write("ticket", refs[i], refs[i], core.Ticket{Ref: refs[i], Project: project, Title: fmt.Sprintf("History ticket %d", i+1), State: state, Size: "M", Priority: "P2", Updated: at})
	}
	for i := range 2600*scale + 4 {
		id := fmt.Sprintf("s_history_%06d", i)
		state := core.TaskCompleted
		if i < 4 {
			state = core.TaskReady
		}
		write("task", id, refs[i%263], core.Task{ID: id, Ticket: refs[i%263], Project: projects[i%263], Role: "implementer", State: state})
	}
	for i := range 1200 * scale {
		id := fmt.Sprintf("r_history_%06d", i)
		write("run", id, refs[i%263], runner.Run{ID: id, Ticket: refs[i%263], Task: fmt.Sprintf("s_history_%06d", i+4), Project: projects[i%263], Profile: "implementer-1", Role: "implementer", State: runner.RunEnded, Started: at, Ended: at.Add(time.Minute), Usage: harness.Usage{CostUSD: 0.125, InputTokens: 1000, OutputTokens: 100}})
	}
	s := &idleTraffic{Store: db}
	s.reset()
	srv := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return at.Add(24 * time.Hour) }})
	tb.Cleanup(srv.Close)
	socket := filepath.Join(dir, "top.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		tb.Fatal(err)
	}
	hs := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := &idleResponse{ResponseWriter: w}
		srv.ServeHTTP(out, r)
		s.mu.Lock()
		s.requests[r.URL.Path]++
		s.requestBytes += max(r.ContentLength, 0)
		s.bytes += out.bytes
		s.mu.Unlock()
	})}
	var wg sync.WaitGroup
	wg.Go(func() { _ = hs.Serve(l) })
	tb.Cleanup(func() { _ = hs.Close(); wg.Wait() })
	tb.Setenv("ISTARI_SOCKET", socket)
	tb.Setenv("ISTARI_TOKEN", "")
	tb.Setenv("NO_COLOR", "1")
	config := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(config, []byte(billingConfig+"\n[[project]]\nname = \"search\"\n[[project.repos]]\nrepo = \"acme/search\"\n"), 0o600); err != nil {
		tb.Fatal(err)
	}
	return &cli.Options{Config: config}, s
}

func idleModels(tb testing.TB, opts *cli.Options, clients int) []tea.Model {
	tb.Helper()
	var models []tea.Model
	for range clients {
		m, err := cli.TopModel(context.Background(), opts, "", io.Discard)
		if err != nil {
			tb.Fatal(err)
		}
		next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 36})
		models = append(models, next)
	}
	return models
}

func TestTopPollReadsEachCompleteListAtMostOnce(t *testing.T) {
	// Not parallel: sets ISTARI_SOCKET, ISTARI_TOKEN and NO_COLOR.
	opts, traffic := idleFixture(t, 1)
	models := idleModels(t, opts, 1)
	traffic.reset()
	models[0], _ = models[0].Update(tui.PollMsg{})
	models[0], _ = models[0].Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("P")})
	if frame := sgrRe.ReplaceAllString(models[0].View(), ""); !strings.Contains(strings.Split(frame, "\n")[0], "search") {
		t.Fatalf("project switch has no search header: %s", frame)
	}
	models[0], _ = models[0].Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("P")})
	models[0], _ = models[0].Update(tea.WindowSizeMsg{Width: 160, Height: 60})
	for _, msg := range []tea.Msg{
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("service#1")},
		tea.KeyMsg{Type: tea.KeyEnter}, tea.KeyMsg{Type: tea.KeyEnter},
		tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("R")},
	} {
		models[0], _ = models[0].Update(msg)
	}
	if frame := sgrRe.ReplaceAllString(models[0].View(), ""); !strings.Contains(frame, "r_history_000000") {
		t.Fatalf("retained run history missing: %s", frame)
	}
	traffic.mu.Lock()
	defer traffic.mu.Unlock()
	if traffic.requests["/v1/top.poll"] != 1 || len(traffic.requests) != 1 {
		t.Errorf("idle requests = %v, want one top.poll", traffic.requests)
	}
	if traffic.bytes > 12000 {
		t.Errorf("idle response bytes = %d, want at most 12000", traffic.bytes)
	}
	for _, op := range []string{"run.list", "task.list", "ticket.list"} {
		if n := traffic.requests["/v1/"+op]; n > 1 {
			t.Errorf("%s requests = %d, want at most 1", op, n)
		}
	}
	t.Logf("response bytes=%d requests=%v store lists=%v", traffic.bytes, traffic.requests, traffic.lists)
}

func TestTopPollRefreshesParentProgressAcrossProjects(t *testing.T) {
	// Not parallel: sets ISTARI_SOCKET, ISTARI_TOKEN and NO_COLOR.
	opts, traffic := idleFixture(t, 1)
	ctx := context.Background()
	write := func(ref string, change func(*core.Ticket)) {
		t.Helper()
		rec, err := traffic.Get(ctx, "ticket", ref)
		if err != nil {
			t.Fatal(err)
		}
		var tk core.Ticket
		if err := json.Unmarshal(rec.Data, &tk); err != nil {
			t.Fatal(err)
		}
		change(&tk)
		data, err := json.Marshal(tk)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := traffic.Append(ctx, store.Event{Type: "ticket.updated", Ticket: ref}, store.Change{Kind: "ticket", ID: ref, IfVersion: rec.Version, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	write("gh:acme/service#5", func(tk *core.Ticket) { tk.State = core.TicketInProgress; tk.Children = []string{"gh:acme/search#2"} })
	m := idleModels(t, opts, 1)[0]
	if frame := m.View(); !strings.Contains(frame, "0/1 children done") {
		t.Fatalf("initial frame has no 0/1 progress: %s", frame)
	}
	write("gh:acme/search#2", func(tk *core.Ticket) { tk.State = core.TicketDone })
	m, _ = m.Update(tui.PollMsg{})
	if frame := m.View(); !strings.Contains(frame, "1/1 children done") {
		t.Fatalf("updated frame has no 1/1 progress: %s", frame)
	}
}

func BenchmarkTopIdle(b *testing.B) {
	// Not parallel: each fixture sets the daemon socket environment.
	for _, clients := range []int{1, 2} {
		for _, phase := range []string{"bootstrap", "warm", "cadence"} {
			b.Run(fmt.Sprintf("clients=%d/%s", clients, phase), func(b *testing.B) {
				opts, traffic := idleFixture(b, 1)
				models := idleModels(b, opts, clients)
				traffic.reset()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if phase == "bootstrap" {
						models = idleModels(b, opts, clients)
					} else {
						if phase == "cadence" {
							time.Sleep(500 * time.Millisecond)
						}
						for i := range models {
							models[i], _ = models[i].Update(tui.PollMsg{})
							_ = models[i].View()
						}
					}
				}
				b.StopTimer()
				traffic.mu.Lock()
				defer traffic.mu.Unlock()
				b.ReportMetric(float64(traffic.bytes)/float64(b.N), "response-B/op")
				b.ReportMetric(float64(traffic.requestBytes)/float64(b.N), "request-B/op")
				requests := 0
				for _, n := range traffic.requests {
					requests += n
				}
				b.ReportMetric(float64(requests)/float64(b.N), "requests/op")
				b.Logf("store lists=%v", traffic.lists)
			})
		}
	}
}

func BenchmarkTopIdleHistoryScale(b *testing.B) {
	// Not parallel: fixtures set the daemon socket environment.
	for _, scale := range []int{1, 2} {
		b.Run(fmt.Sprintf("history=%d", scale), func(b *testing.B) {
			opts, _ := idleFixture(b, scale)
			m := idleModels(b, opts, 1)[0]
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				m, _ = m.Update(tui.PollMsg{})
				_ = m.View()
			}
		})
	}
}

func BenchmarkTopMonitoringStore(b *testing.B) {
	// Not parallel: fixtures set the daemon socket environment.
	for _, scale := range []int{1, 2} {
		b.Run(fmt.Sprintf("history=%d", scale), func(b *testing.B) {
			_, traffic := idleFixture(b, scale)
			ctx := context.Background()
			kinds := []string{"ticket", "task", "run", "pull_request"}
			initial, err := traffic.Monitor(ctx, "", kinds)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := traffic.Monitor(ctx, initial.Cursor, kinds); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestTopIdleTrafficDoesNotGrowWithCompletedHistory(t *testing.T) {
	// Not parallel: fixtures set the daemon socket environment.
	var idleBytes, activeBytes int
	for _, scale := range []int{1, 2} {
		opts, traffic := idleFixture(t, scale)
		m := idleModels(t, opts, 1)[0]
		traffic.reset()
		m, _ = m.Update(tui.PollMsg{})
		traffic.mu.Lock()
		idle := traffic.bytes
		requests := traffic.requests["/v1/top.poll"]
		traffic.mu.Unlock()
		if idle > 12000 || requests != 1 {
			t.Fatalf("scale %d idle bytes/requests = %d/%d", scale, idle, requests)
		}
		rec, err := traffic.Get(context.Background(), "run", "r_history_000000")
		if err != nil {
			t.Fatal(err)
		}
		var run runner.Run
		if err := json.Unmarshal(rec.Data, &run); err != nil {
			t.Fatal(err)
		}
		run.State, run.Usage.CostUSD = runner.RunRunning, 0.25
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := traffic.Append(context.Background(), store.Event{Type: "run.usage", Ticket: run.Ticket}, store.Change{Kind: "run", ID: run.ID, IfVersion: rec.Version, Data: data}); err != nil {
			t.Fatal(err)
		}
		traffic.reset()
		m, _ = m.Update(tui.PollMsg{})
		if frame := m.View(); !strings.Contains(frame, "1/4 slots") {
			t.Fatalf("scale %d frame omits run activity: %s", scale, frame)
		}
		traffic.mu.Lock()
		active := traffic.bytes
		traffic.mu.Unlock()
		if active > 12000 {
			t.Fatalf("scale %d active bytes = %d, want at most 12000", scale, active)
		}
		if scale == 1 {
			idleBytes, activeBytes = idle, active
		} else if idle != idleBytes || active != activeBytes {
			t.Errorf("double history idle/active bytes = %d/%d, want %d/%d", idle, active, idleBytes, activeBytes)
		}
		t.Logf("history scale=%d idle bytes=%d active bytes=%d", scale, idle, active)
	}
}
