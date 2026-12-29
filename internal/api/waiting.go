package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// TicketView is a ticket as istari ticket list and istari ticket show give
// it: the ticket and what it waits for (spec section 9).
type TicketView struct {
	core.Ticket
	DeliveryStatus []string `json:"delivery_status,omitempty"`
	Waiting        string   `json:"waiting"`
}

// noWait is the value of a ticket that waits for nothing.
const noWait = "-"

// views gives each ticket what it waits for. It reads only what istari
// stored: no request goes to GitHub or to the tracker (spec section 9).
func (s *Server) views(ctx context.Context, all []core.Ticket) ([]TicketView, error) {
	tasks, err := s.tasks.List(ctx)
	if err != nil {
		return nil, err
	}
	// A task is open when its needs let it run: a waiting task of a new
	// round is not, so it does not mask the stage before it.
	open := map[string][]core.Task{}
	for _, task := range tasks {
		if task.State == core.TaskReady || task.State == core.TaskClaimed || task.State == core.TaskBlocked {
			open[task.Ticket] = append(open[task.Ticket], task)
		}
	}
	out := make([]TicketView, len(all))
	for i, tk := range all {
		w, err := s.waiting(ctx, tk, open[tk.Ref])
		if err != nil {
			return nil, err
		}
		out[i] = TicketView{Ticket: tk, Waiting: w}
		if tk.Delivery.Mode == "direct" && s.journal != nil {
			ref, err := tickets.ParseRef(tk.Ref)
			if err != nil {
				return nil, err
			}
			entries, err := s.journal.Stored(ctx, ref)
			if err != nil {
				return nil, err
			}
			out[i].DeliveryStatus = journal.Summarize(entries).DirectStatus()
		}
	}
	return out, nil
}

// waiting gives the first row of the table in spec section 9 that applies
// to the ticket with its open tasks.
func (s *Server) waiting(ctx context.Context, tk core.Ticket, open []core.Task) (string, error) {
	if tk.State == core.TicketDone || tk.State == core.TicketCanceled {
		return noWait, nil
	}
	switch tk.Hold {
	case "":
		return s.waitingForTasks(ctx, tk, open)
	case "needs_input":
		return s.waitingForInput(ctx, tk)
	case "waiting_dependency":
		return s.waitingForNeeds(ctx, tk)
	default:
		return "hold: " + tk.Hold, nil
	}
}

// waitingForTasks names the agent of a claimed task, else the stage that
// waits for GitHub or a human, else the stage of a ready task that waits for
// a free slot.
func (s *Server) waitingForTasks(ctx context.Context, tk core.Ticket, open []core.Task) (string, error) {
	for _, task := range open {
		// Only a run holds a task as an agent; code's own claim is no run.
		if profile, ok := strings.CutPrefix(task.Owner, "agent:"); ok && task.State == core.TaskClaimed {
			check, err := s.runningCheck(ctx, tk, task)
			if err != nil || check != "" {
				return check, err
			}
			return fmt.Sprintf("agent: %s (%s)", profile, stageOf(task)), nil
		}
	}
	stages := map[string]core.Task{}
	for _, task := range open {
		stages[stageOf(task)] = task
	}
	if tk.Delivery.Mode == "direct" {
		if _, ok := stages[pipeline.StageVerify]; ok {
			return "candidate verification", nil
		}
		if _, ok := stages["approve"]; ok {
			return "direct approval", nil
		}
		if _, ok := stages[pipeline.StageMerge]; ok {
			return "direct publication or target CI", nil
		}
		for _, task := range open {
			if task.State == core.TaskReady {
				return stageOf(task) + ": queued", nil
			}
		}
		return noWait, nil
	}
	pr, watched, err := s.pullRequestOf(ctx, tk)
	if err != nil {
		return "", err
	}
	if _, ok := stages[pipeline.StageVerify]; ok {
		if len(pr.Running) > 0 {
			return fmt.Sprintf("verify: CI pending (%s)", strings.Join(pr.Running, ", ")), nil
		}
		return "verify: CI pending", nil
	}
	if task, ok := stages["implement"]; ok && task.State == core.TaskReady && pipeline.RoundOf(task) > 1 && watched && pr.Checks == "failure" {
		return "verify: CI red, rework round", nil
	}
	if _, ok := stages["approve"]; ok {
		return s.waitingForApproval(ctx, tk, pr)
	}
	if _, ok := stages[pipeline.StageMerge]; ok {
		return "merge: queued", nil
	}
	for _, task := range open {
		if task.State == core.TaskReady {
			return stageOf(task) + ": queued", nil
		}
	}
	return noWait, nil
}

// checkMoments names the moment of a check as the waiting value gives it.
var checkMoments = map[string]string{runner.MomentCheckpoint: "checkpoint", runner.MomentPR: "pr open"}

// runningCheck is the check that the run holding task runs now, as
// "<moment>: <check> running <time>", or "" when the last check event of
// that run is no check.started. The run is the one of the last claim of the
// task: a check event before that claim in the log is of an earlier run.
func (s *Server) runningCheck(ctx context.Context, tk core.Ticket, task core.Task) (string, error) {
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: tk.Ref}, 0)
	if err != nil {
		return "", err
	}
	var last *store.Event
	for i := range events {
		switch e := &events[i]; {
		case e.Task != task.ID:
		case e.Type == "task.claimed":
			last = nil
		case e.Type == runner.EventCheckStarted || e.Type == runner.EventCheckEnded:
			last = e
		}
	}
	if last == nil || last.Type != runner.EventCheckStarted {
		return "", nil
	}
	var p runner.CheckEvent
	if err := json.Unmarshal(last.Payload, &p); err != nil {
		return "", err
	}
	moment := cmp.Or(checkMoments[p.Moment], p.Moment)
	return fmt.Sprintf("%s: %s running %s", moment, p.Check, wholeUnit(s.clock().Sub(last.At))), nil
}

// wholeUnit is d in its largest whole unit: 45s, 3m, 1h.
func wholeUnit(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return fmt.Sprintf("%ds", int(max(d, 0)/time.Second))
}

// mainWaits names a CI state of the main head as the waiting value gives it.
var mainWaits = map[string]string{"failure": "red", "pending": "running", vcs.ChecksNone: "no CI", "": "unknown"}

// waitingForApproval reads the last decision of auto mode on the current
// head of the pull request (spec 4.8): the conditions merge.auto_refused
// found failed, or merge.auto_waited's wait for the CI of the main head in
// the state the PR watch read last. Without one, the approval is a GitHub
// review.
func (s *Server) waitingForApproval(ctx context.Context, tk core.Ticket, pr vcs.Tracked) (string, error) {
	const review = "approval: GitHub review"
	head := cmp.Or(pr.SHA, pr.Head)
	if head == "" {
		return review, nil // no watched head: no decision can be of it
	}
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: tk.Ref, TypePrefix: "merge.auto_"}, 0)
	if err != nil {
		return "", err
	}
	if len(events) == 0 {
		return review, nil
	}
	last := events[len(events)-1]
	var decision struct {
		Head    string             `json:"head"`
		Main    string             `json:"main"`    // of merge.auto_waited
		Refused []pipeline.Refusal `json:"refused"` // of merge.auto_refused
	}
	if err := json.Unmarshal(last.Payload, &decision); err != nil {
		return "", err
	}
	if decision.Head != head {
		return review, nil // the decision is of an older head
	}
	if last.Type == pipeline.EventAutoMergeWaited {
		state, ok := mainWaits[pr.MainChecks]
		if !ok { // green now: the wait is as the engine saw it last
			state = mainWaits[decision.Main]
		}
		if pr.MainError != "" { // a table cell has one line
			cause, _, _ := strings.Cut(pr.MainError, "\n")
			state = "read failed: " + cause
		}
		return fmt.Sprintf("approval: auto-merge waits for main CI (%s)", state), nil
	}
	if len(decision.Refused) == 0 {
		return "approval: auto-merge refused", nil
	}
	conditions := make([]string, len(decision.Refused))
	for i, r := range decision.Refused {
		conditions[i] = r.Condition
	}
	return fmt.Sprintf("approval: auto-merge refused (%s)", strings.Join(conditions, ", ")), nil
}

// pullRequestOf is what the PR watch recorded of the ticket's pull request
// at its last poll; it asks GitHub nothing. ok is false without one.
func (s *Server) pullRequestOf(ctx context.Context, tk core.Ticket) (pr vcs.Tracked, ok bool, err error) {
	if s.watch == nil {
		return vcs.Tracked{}, false, nil
	}
	pr, err = s.watch.PullRequestOf(ctx, tk.Ref)
	if errors.Is(err, store.ErrNotFound) {
		return vcs.Tracked{}, false, nil
	}
	return pr, err == nil, err
}

// stageOf is the pipeline stage of a task, or its role for a task the
// pipeline did not make.
func stageOf(task core.Task) string {
	if stage := pipeline.StageOf(task); stage != "" {
		return stage
	}
	return task.Role
}

// waitingForInput names the oldest open question of a needs_input hold.
func (s *Server) waitingForInput(ctx context.Context, tk core.Ticket) (string, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return "", err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return "", err
	}
	if open := journal.Summarize(entries).OpenQuestions; len(open) > 0 {
		// A table cell has one line: the first line of the question.
		first, _, _ := strings.Cut(strings.TrimSpace(open[0]), "\n")
		return fmt.Sprintf("hold: needs_input (%s)", strings.TrimSpace(first)), nil
	}
	return "hold: needs_input", nil
}

// waitingForNeeds names the needs of the ticket that are not done; a need
// in the ticket's own repository goes by its number alone. A need istari
// does not have is not done; each other error of the store goes to the
// caller (CODING_STANDARDS S4.1).
func (s *Server) waitingForNeeds(ctx context.Context, tk core.Ticket) (string, error) {
	own, _ := tickets.ParseRef(tk.Ref) // a ref that does not parse matches no need: each keeps its full ref
	var open []string
	for _, need := range tk.Needs {
		n, err := s.tickets.Get(ctx, need)
		var coreErr *core.Error
		switch {
		case errors.As(err, &coreErr) && coreErr.Code == core.CodeNotFound:
			// istari does not have the need: it is open.
		case err != nil:
			return "", err
		case n.State == core.TicketDone:
			continue
		}
		name := need
		if r, err := tickets.ParseRef(need); err == nil && r.Provider == own.Provider && r.Repo != "" && r.Repo == own.Repo {
			name = fmt.Sprintf("#%d", r.Number)
		}
		open = append(open, name)
	}
	if len(open) == 0 {
		return "hold: waiting_dependency", nil
	}
	return fmt.Sprintf("hold: waiting_dependency (%s)", strings.Join(open, ", ")), nil
}
