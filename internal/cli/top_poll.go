package cli

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tui"
)

// topInput is the shared read for the Agents, Tickets and Decisions views.
type topInput struct {
	runs      []runner.Run
	tasks     []core.Task
	tickets   []api.TicketView
	daily     api.DailyBudget
	token     string
	reload    bool
	reset     bool
	events    []store.Event
	journals  map[string]api.TicketJournal
	runOf     map[string]runner.Run
	taskOf    map[string]core.Task
	ticketOf  map[string]api.TicketView
	spent     map[string]float64
	round     map[string]int
	running   map[string]runner.Run
	history   map[string]map[string]runner.Run
	histories map[string][]tui.TicketRun
	open      map[string]core.Task
	dirty     map[string]bool
	rows      map[string]topRow
	mu        *sync.Mutex // serializes poll, action refresh and on-demand history reads
	activity  map[string]time.Time
}

type topRow struct {
	row   tui.TicketRow
	since time.Time
}

func (in *topInput) read(ctx context.Context, c *client) error {
	var delta api.TopPoll
	token := in.token
	if in.reload {
		token = ""
	}
	if err := c.call(ctx, "top.poll", "", api.TopPollRequest{Token: token}, &delta); err != nil {
		// Reconnect must reload the complete state (spec section 10.0).
		in.reload = true
		return err
	}
	if delta.Reset {
		*in = topInput{mu: in.mu, histories: map[string][]tui.TicketRun{}, activity: map[string]time.Time{}, journals: map[string]api.TicketJournal{}, runOf: map[string]runner.Run{}, taskOf: map[string]core.Task{}, ticketOf: map[string]api.TicketView{}, spent: map[string]float64{}, round: map[string]int{}, running: map[string]runner.Run{}, history: map[string]map[string]runner.Run{}, open: map[string]core.Task{}, rows: map[string]topRow{}}
	}
	in.dirty = map[string]bool{}
	for _, r := range delta.Runs {
		old := in.runOf[r.ID]
		in.spent[old.Ticket] -= old.Usage.CostUSD
		in.spent[r.Ticket] += r.Usage.CostUSD
		in.runOf[r.ID] = r
		delete(in.running, r.ID)
		if r.State == runner.RunRunning {
			in.running[r.ID] = r
		}
		if in.history[r.Ticket] == nil {
			in.history[r.Ticket] = map[string]runner.Run{}
		}
		in.history[r.Ticket][r.ID] = r
		delete(in.histories, r.Ticket)
		if r.Started.After(in.activity[r.Ticket]) {
			in.activity[r.Ticket] = r.Started
		}
		if r.Ended.After(in.activity[r.Ticket]) {
			in.activity[r.Ticket] = r.Ended
		}
		in.dirty[r.Ticket] = true
	}
	for _, task := range delta.Tasks {
		in.taskOf[task.ID] = task
		in.round[task.Ticket] = max(in.round[task.Ticket], pipeline.RoundOf(task))
		delete(in.open, task.ID)
		if !finished(task.State) {
			in.open[task.ID] = task
		}
		in.dirty[task.Ticket] = true
	}
	for _, tk := range delta.Tickets {
		in.ticketOf[tk.Ref] = tk
		in.dirty[tk.Ref] = true
	}
	for ref, j := range delta.Journals {
		in.journals[ref] = j
		in.dirty[ref] = true
	}
	for ref, tk := range in.ticketOf {
		for _, child := range tk.Children {
			if in.dirty[child] {
				in.dirty[ref] = true
				break
			}
		}
	}
	in.runs = slices.Collect(maps.Values(in.running))
	in.tasks = slices.Collect(maps.Values(in.open))
	in.tickets = slices.Collect(maps.Values(in.ticketOf))
	slices.SortFunc(in.tickets, func(a, b api.TicketView) int { return strings.Compare(a.Ref, b.Ref) })
	in.token, in.daily, in.events, in.reset = delta.Token, delta.Daily, delta.Events, delta.Reset
	in.reload = false
	return nil
}

func (in topInput) recordedRuns(ref string) []tui.TicketRun {
	in.mu.Lock()
	defer in.mu.Unlock()
	if rows, ok := in.histories[ref]; ok {
		return rows
	}
	var out []tui.TicketRun
	for _, r := range in.history[ref] {
		out = append(out, tui.TicketRun{ID: r.ID, Profile: r.Profile, State: r.State, Started: r.Started, Ended: r.Ended, Cost: r.Usage.CostUSD, InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens})
	}
	slices.SortFunc(out, func(a, b tui.TicketRun) int { return strings.Compare(a.ID, b.ID) })
	in.histories[ref] = out
	return out
}
