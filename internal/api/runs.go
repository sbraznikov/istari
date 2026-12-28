package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/github/ratelimit"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// CodeTrackerUnavailable answers a submit whose tracker write met an outage:
// the run ends without spending an attempt (spec section 4.2).
const CodeTrackerUnavailable = "tracker_unavailable"

// rejectOrYield ends a submit that code could not take. A tracker outage is
// not the agent's fault: the run yields and its task is handed out again
// without spending an attempt; nothing of the result is kept, the next run
// does the work again. A read that GitHub refused for the rate limit is
// "later": it marks nothing, and the agent submits the same result again
// (#208). Any other refusal rejects the run (spec section 4.2).
func (s *Server) rejectOrYield(ctx context.Context, run runner.Run, err error) error {
	if errors.Is(err, tickets.ErrUnavailable) {
		if _, yerr := s.runs.Yield(ctx, run.ID, err.Error()); yerr != nil {
			return yerr
		}
		log.Printf("istari: %s: %v; tried again when task %s is handed out next", run.Ticket, err, run.Task)
		return &core.Error{Code: CodeTrackerUnavailable, Message: err.Error() +
			". This costs no attempt, and nothing of your result is kept: the next run does the work again. Stop and end your run without istari complete"}
	}
	if errors.Is(err, ratelimit.ErrRateLimited) {
		return &core.Error{Code: CodeRateLimited, Message: err.Error() + "; GitHub refuses for the rate limit: submit the same result again later"}
	}
	if _, rerr := s.runs.Reject(ctx, run.ID, err.Error()); rerr != nil {
		return rerr
	}
	return &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
}

// requirePullRequest refuses completion without a tracked PR and keeps the
// run active so the implementer can finish its work (spec section 4.3).
// Without GitHub access there are no pull requests to require.
func (s *Server) requirePullRequest(ctx context.Context, run runner.Run, evidence *journal.CompletionEvidence) error {
	tk, err := s.tickets.Get(ctx, run.Ticket)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if tk.Delivery.Mode == "direct" {
		if s.saves == nil {
			return &core.Error{Code: core.CodeInvalidState, Message: "restore the workspace and submit a candidate before completion"}
		}
		if err := s.saves.RequireSubmitted(ctx, run, tk.Delivery); err != nil {
			return err
		}
		ref, err := tickets.ParseRef(run.Ticket)
		if err != nil {
			return err
		}
		if s.tracker == nil {
			return &core.Error{Code: core.CodeInvalidState, Message: "restore tracker access before completion"}
		}
		ticket, err := s.tracker.Get(ctx, ref)
		if err != nil {
			return err
		}
		return s.saves.RequireEvidence(ctx, run, ref, ticket.Body, evidence)
	}
	if s.watch == nil {
		return nil
	}
	pr, err := s.watch.PullRequestOf(ctx, run.Ticket)
	if err == nil {
		if s.prs == nil {
			return &core.Error{Code: core.CodeInvalidState, Message: "cannot check implementation evidence. Restore the PR workspace before completion"}
		}
		if err := s.prs.RequirePublished(ctx, run, pr); err != nil {
			return err
		}
		ref, err := tickets.ParseRef(run.Ticket)
		if err != nil {
			return err
		}
		if s.tracker == nil {
			return &core.Error{Code: core.CodeInvalidState, Message: "cannot read the ticket criteria. Restore tracker access before completion"}
		}
		ticket, err := s.tracker.Get(ctx, ref)
		if err == nil {
			err = s.prs.RequireEvidence(ctx, run, ref, ticket.Body, evidence)
		}
		if errors.Is(err, tickets.ErrUnavailable) {
			return s.rejectOrYield(ctx, run, err)
		}
		return err
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	reason := "the ticket has no pull request: an implement task is done only after istari pr open"
	return &core.Error{Code: core.CodeInvalidState, Message: reason + ". Continue in this run. Finish the ticket, wait for checkpoint checks, and open the pull request with istari pr open before istari complete"}
}

// RunLogs is a piece of a run's transcript.
type RunLogs struct {
	// Lines are harness events as the runner wrote them, each with "at",
	// the time it wrote the line (UTC). A line of the old format has no
	// "at".
	Lines []json.RawMessage    `json:"lines"`
	Next  runner.TranscriptPos `json:"next"`  // ask again from here for what follows
	Ended bool                 `json:"ended"` // the run has ended: nothing will follow
	// Removed is when the retention pass removed the transcript; then there
	// are no lines. Zero: the transcript is kept.
	Removed time.Time `json:"removed,omitzero"`
}

// runLogs reads the run's transcript after a position.
func (s *Server) runLogs(ctx context.Context, r RunLogsRequest) (RunLogs, error) {
	run, err := s.runs.Get(ctx, r.ID)
	if err != nil {
		return RunLogs{}, err
	}
	if !run.TranscriptRemoved.IsZero() {
		return RunLogs{Lines: []json.RawMessage{}, Next: r.After, Ended: true, Removed: run.TranscriptRemoved}, nil
	}
	ended := run.State == runner.RunEnded // read before the lines: none can follow these
	lines, next, err := runner.ReadTranscript(run.Transcript, r.After)
	if err != nil {
		return RunLogs{}, err
	}
	return RunLogs{Lines: lines, Next: next, Ended: ended}, nil
}

// Whoami is what an agent learns of itself (spec section 7.2).
type Whoami struct {
	Run            string    `json:"run"`
	Profile        string    `json:"profile"`
	Role           string    `json:"role"`
	Ticket         string    `json:"ticket"`
	Task           string    `json:"task"`
	Permissions    []string  `json:"permissions"`
	LeaseUntil     time.Time `json:"lease_until"`
	LeaseRemaining string    `json:"lease_remaining"`
	BudgetUSD      float64   `json:"budget_usd"` // 0: none
	SpentUSD       float64   `json:"spent_usd"`
	BudgetLeftUSD  float64   `json:"budget_left_usd,omitempty"`
}

func (s *Server) whoami(ctx context.Context) (Whoami, error) {
	run, ok := runOf(ctx)
	if !ok {
		return Whoami{}, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari whoami is for an agent: it needs the run token in ISTARI_TOKEN"}
	}
	task, err := s.tasks.Get(ctx, run.Task)
	if err != nil {
		return Whoami{}, err
	}
	w := Whoami{Run: run.ID, Profile: run.Profile, Role: run.Role, Ticket: run.Ticket, Task: run.Task,
		LeaseUntil: task.LeaseUntil, LeaseRemaining: task.LeaseUntil.Sub(s.clock()).Round(time.Second).String(), BudgetUSD: run.BudgetUSD}
	// Least privilege (spec section 11): only the implementer pushes, and
	// only its own branch; the others read.
	w.Permissions = []string{"act on ticket " + run.Ticket, "work in " + run.Dir}
	if run.Role == "implementer" && s.spaces != nil {
		if ws, err := s.spaces.Get(ctx, run.Ticket); err == nil && ws.Branch != "" {
			w.Permissions = append(w.Permissions, "push to "+ws.Branch)
		}
	} else {
		w.Permissions = append(w.Permissions, "read the repository; no push")
	}
	// The runner keeps the running total of the run's usage in its record:
	// the retention pass may remove the run.usage events.
	w.SpentUSD = run.Estimate.CostUSD
	if w.BudgetUSD > 0 {
		w.BudgetLeftUSD = max(0, w.BudgetUSD-w.SpentUSD)
	}
	return w, nil
}
