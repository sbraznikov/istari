package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// TopPollRequest resumes monitoring with an opaque token. Empty means bootstrap.
type TopPollRequest struct {
	Token string `json:"token,omitempty"`
}

// TopPoll is one atomic monitoring update. Reset replaces all client state.
// Runs exclude credentials and local transcript and worktree paths.
type TopPoll struct {
	Token    string                   `json:"token"`
	Reset    bool                     `json:"reset"`
	Runs     []runner.Run             `json:"runs,omitempty"`
	Tasks    []core.Task              `json:"tasks,omitempty"`
	Tickets  []TicketView             `json:"tickets,omitempty"`
	Journals map[string]TicketJournal `json:"journals,omitempty"`
	Events   []store.Event            `json:"events,omitempty"`
	Daily    DailyBudget              `json:"daily"`
}

type monitoringState struct {
	mu         sync.Mutex // serializes cache updates and response construction
	generation string
	cursor     store.Cursor
	records    map[monitorKey]store.Record
	events     map[string][]store.Event
	days       map[string]float64
	openTasks  map[string]core.Task
	tickets    map[string]core.Ticket
	checks     map[string]store.Event
	merge      map[string]store.Event
}

type monitorKey struct{ kind, id string }

// monitoringRead overlays the pending transaction on the last successful read.
// It supplies the existing WAITING and journal rules without database reads.
type monitoringRead struct {
	store.Store
	base    *monitoringState
	records map[monitorKey]store.Record
	events  map[string][]store.Event
}

func (m monitoringRead) Get(_ context.Context, kind, id string) (store.Record, error) {
	key := monitorKey{kind, id}
	if r, ok := m.records[key]; ok {
		return r, nil
	}
	if r, ok := m.base.records[key]; ok {
		return r, nil
	}
	return store.Record{}, store.ErrNotFound
}

func (m monitoringRead) Read(_ context.Context, after store.Cursor, f store.Filter, limit int) ([]store.Event, error) {
	if f.TypePrefix == "" {
		// WAITING reads check state only for current tasks, not old runs.
		current := map[string]core.Task{}
		for id, task := range m.base.openTasks {
			if task.Ticket == f.Ticket {
				current[id] = task
			}
		}
		for key, rec := range m.records {
			if key.kind != "task" {
				continue
			}
			var task core.Task
			if err := json.Unmarshal(rec.Data, &task); err != nil {
				return nil, err
			}
			if task.Ticket == f.Ticket {
				current[task.ID] = task
			}
		}
		latest := map[string]store.Event{}
		for id, task := range current {
			if task.State == core.TaskClaimed {
				latest[id] = m.base.checks[id]
			}
		}
		for _, e := range m.events[f.Ticket] {
			if e.Type == "task.claimed" || e.Type == runner.EventCheckStarted || e.Type == runner.EventCheckEnded {
				if _, ok := latest[e.Task]; ok {
					latest[e.Task] = e
				}
			}
		}
		var out []store.Event
		for _, e := range latest {
			if e.Cursor > after {
				out = append(out, e)
			}
		}
		slices.SortFunc(out, func(a, b store.Event) int { return strings.Compare(string(a.Cursor), string(b.Cursor)) })
		return out, nil
	}
	if f.TypePrefix == "merge.auto_" {
		e := m.base.merge[f.Ticket]
		for _, next := range m.events[f.Ticket] {
			if strings.HasPrefix(next.Type, f.TypePrefix) {
				e = next
			}
		}
		if e.Cursor > after {
			return []store.Event{e}, nil
		}
		return nil, nil
	}
	var out []store.Event
	for _, list := range [][]store.Event{m.base.events[f.Ticket], m.events[f.Ticket]} {
		for _, e := range list {
			if e.Cursor <= after || (f.Project != "" && e.Project != f.Project) || !strings.HasPrefix(e.Type, f.TypePrefix) {
				continue
			}
			out = append(out, e)
			if limit > 0 && len(out) == limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func (s *Server) topPoll(ctx context.Context, req TopPollRequest) (any, error) {
	m := &s.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.generation == "" {
		m.generation = rand.Text()
		m.records = map[monitorKey]store.Record{}
		m.events = map[string][]store.Event{}
		m.days = map[string]float64{}
		m.openTasks = map[string]core.Task{}
		m.tickets = map[string]core.Ticket{}
		m.checks = map[string]store.Event{}
		m.merge = map[string]store.Event{}
	}
	var after store.Cursor
	decoded, err := base64.RawURLEncoding.DecodeString(req.Token)
	if err == nil {
		if cursor, ok := strings.CutPrefix(string(decoded), "v1:"+m.generation+":"); ok && len(cursor) == 20 && cursor <= string(m.cursor) {
			if seq, err := strconv.ParseInt(cursor, 10, 64); err == nil && seq >= 0 && !strings.ContainsAny(cursor, "+-") {
				after = store.Cursor(cursor)
			}
		}
	}
	reset := after == ""
	from := after
	if m.cursor == "" || (from != "" && m.cursor < from) {
		from = m.cursor
	}
	read, err := s.store.Monitor(ctx, from, []string{"ticket", "task", "run", "pull_request"})
	if err != nil {
		return nil, err
	}
	now := s.clock()
	pending := monitoringRead{base: m, records: map[monitorKey]store.Record{}, events: map[string][]store.Event{}}
	changed := map[string]bool{}
	journalChanged := map[string]bool{}
	out := TopPoll{Reset: reset, Journals: map[string]TicketJournal{}}
	var runs []runner.Run
	var tasks []core.Task
	var allTickets []core.Ticket
	// Decode the complete update before publishing any cache state.
	for _, rec := range read.Records {
		pending.records[monitorKey{rec.Kind, rec.ID}] = rec
		switch rec.Kind {
		case "run":
			var r runner.Run
			if err := json.Unmarshal(rec.Data, &r); err != nil {
				return nil, fmt.Errorf("top poll run: %w", err)
			}
			runs = append(runs, r)
			changed[r.Ticket] = true
			r.Dir, r.Transcript = "", ""
			r.ReviewInput = nil
			out.Runs = append(out.Runs, r)
		case "task":
			var task core.Task
			if err := json.Unmarshal(rec.Data, &task); err != nil {
				return nil, fmt.Errorf("top poll task: %w", err)
			}
			tasks = append(tasks, task)
			changed[task.Ticket] = true
			out.Tasks = append(out.Tasks, task)
		case "ticket":
			var tk core.Ticket
			if err := json.Unmarshal(rec.Data, &tk); err != nil {
				return nil, fmt.Errorf("top poll ticket: %w", err)
			}
			changed[tk.Ref] = true
			journalChanged[tk.Ref] = true
		case "pull_request":
			var pr vcs.Tracked
			if err := json.Unmarshal(rec.Data, &pr); err != nil {
				return nil, fmt.Errorf("top poll pull request: %w", err)
			}
			changed[rec.ID] = true
		}
	}
	for _, e := range read.Events {
		if strings.HasPrefix(e.Type, journal.EventPrefix) {
			var entry journal.Entry
			if err := json.Unmarshal(e.Payload, &entry); err != nil {
				return nil, fmt.Errorf("top poll journal: %w", err)
			}
			journalChanged[e.Ticket] = true
		}
		changed[e.Ticket] = true
		if e.Cursor > m.cursor {
			pending.events[e.Ticket] = append(pending.events[e.Ticket], e)
		}
		if e.Type == runner.EventCheckStarted || e.Type == runner.EventCheckEnded || e.Type == journal.EventPrefix+string(journal.Checkpoint) {
			out.Events = append(out.Events, e)
		}
	}
	// Tickets are small current summaries. Completed run/task history stays indexed.
	for ref, tk := range m.tickets {
		if replacement, ok := pending.records[monitorKey{"ticket", ref}]; ok {
			tk = core.Ticket{}
			if err := json.Unmarshal(replacement.Data, &tk); err != nil {
				return nil, err
			}
		}
		allTickets = append(allTickets, tk)
	}
	for key, rec := range pending.records {
		if key.kind != "ticket" {
			continue
		}
		if _, ok := m.records[key]; ok {
			continue
		}
		var tk core.Ticket
		if err := json.Unmarshal(rec.Data, &tk); err != nil {
			return nil, err
		}
		allTickets = append(allTickets, tk)
	}
	slices.SortFunc(allTickets, func(a, b core.Ticket) int { return strings.Compare(a.Ref, b.Ref) })
	clock := func() time.Time { return now }
	current := &Server{store: pending, clock: clock, tickets: core.NewTickets(pending, core.TicketOptions{}), journal: journal.New(nil, pending, clock)}
	if s.watch != nil {
		current.watch = vcs.NewWatcher(s.vcs, pending, vcs.WatcherOptions{})
	}
	open := map[string][]core.Task{}
	// Only open tasks are retained in a separate index below.
	for _, task := range m.openTasks {
		open[task.Ticket] = append(open[task.Ticket], task)
	}
	for _, task := range tasks {
		list := open[task.Ticket]
		list = slices.DeleteFunc(list, func(old core.Task) bool { return old.ID == task.ID })
		if task.State == core.TaskReady || task.State == core.TaskClaimed || task.State == core.TaskBlocked {
			list = append(list, task)
		}
		open[task.Ticket] = list
	}
	for _, tk := range allTickets {
		for _, need := range tk.Needs {
			if changed[need] {
				changed[tk.Ref] = true
			}
		}
		// Only running check ages change the WAITING text without an event.
		for _, task := range open[tk.Ref] {
			if task.State == core.TaskClaimed && m.checks[task.ID].Type == runner.EventCheckStarted {
				changed[tk.Ref] = true
				break
			}
		}
		if !reset && !changed[tk.Ref] {
			continue
		}
		slices.SortFunc(open[tk.Ref], func(a, b core.Task) int { return strings.Compare(a.ID, b.ID) })
		waiting, err := current.waiting(ctx, tk, open[tk.Ref])
		if err != nil {
			return nil, err
		}
		view := TicketView{Ticket: tk, Waiting: waiting}
		if reset || journalChanged[tk.Ref] || tk.Delivery.Mode == "direct" {
			ref, err := tickets.ParseRef(tk.Ref)
			if err != nil {
				return nil, err
			}
			entries, err := current.journal.Stored(ctx, ref)
			if err != nil {
				return nil, err
			}
			state := journal.Summarize(entries)
			out.Journals[tk.Ref] = TicketJournal{Entries: entries, WorkState: state}
			if tk.Delivery.Mode == "direct" {
				view.DeliveryStatus = state.DirectStatus()
			}
		}
		out.Tickets = append(out.Tickets, view)
	}
	dayChanges := map[string]float64{}
	for _, r := range runs {
		if old, ok := m.records[monitorKey{"run", r.ID}]; ok {
			var previous runner.Run
			if err := json.Unmarshal(old.Data, &previous); err != nil {
				return nil, err
			}
			dayChanges[previous.Started.In(now.Location()).Format(time.DateOnly)] -= previous.Usage.CostUSD
		}
		dayChanges[r.Started.In(now.Location()).Format(time.DateOnly)] += r.Usage.CostUSD
	}
	// No operation below can fail. Commit replacements, summaries and cursor together.
	for day, cost := range dayChanges {
		m.days[day] += cost
	}
	for _, task := range tasks {
		delete(m.openTasks, task.ID)
		if task.State == core.TaskReady || task.State == core.TaskClaimed || task.State == core.TaskBlocked {
			m.openTasks[task.ID] = task
		}
	}
	maps.Copy(m.records, pending.records)
	for _, tk := range allTickets {
		m.tickets[tk.Ref] = tk
	}
	for ref, events := range pending.events {
		for _, e := range events {
			switch {
			case strings.HasPrefix(e.Type, journal.EventPrefix):
				m.events[ref] = append(m.events[ref], e)
			case strings.HasPrefix(e.Type, "merge.auto_"):
				m.merge[ref] = e
			case e.Type == "task.claimed" || e.Type == runner.EventCheckStarted || e.Type == runner.EventCheckEnded:
				m.checks[e.Task] = e
			}
		}
	}
	m.cursor = read.Cursor
	out.Daily = DailyBudget{Day: now.Format(time.DateOnly), SpentUSD: m.days[now.Format(time.DateOnly)], BudgetUSD: s.daily}
	out.Token = base64.RawURLEncoding.EncodeToString([]byte("v1:" + m.generation + ":" + string(read.Cursor)))
	return out, nil
}
