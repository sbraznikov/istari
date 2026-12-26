package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// EventPlanCreated records the tickets a plan created, by key.
const EventPlanCreated = "ticket.plan_created"

// resolveSplit repairs a pending split before T4 can advance the parent.
func (s *Server) resolveSplit(ctx context.Context, refText string) (bool, error) {
	if s.plans == nil {
		return false, nil
	}
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	pending := journal.PendingSplit(entries)
	if pending == nil {
		return s.resumeRejectedSplit(ctx, refText, entries)
	}
	tk, err := s.tickets.Get(ctx, refText)
	if err != nil || tk.State.Finished() || pending.At.Before(tk.ReopenedAt) {
		return false, err
	}
	return true, s.plans.ResolveSplit(withoutKey(ctx), ref)
}

// resumeRejectedSplit repairs a stop between recording rejection and
// creating its replan tasks. A later planner task already belongs to that
// replan; it must not start another round (spec sections 4.3 and 4.6).
func (s *Server) resumeRejectedSplit(ctx context.Context, ref string, entries []journal.Entry) (bool, error) {
	tk, err := s.tickets.Get(ctx, ref)
	if err != nil || tk.State != core.TicketPlanning {
		return false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Kind != journal.Plan {
			continue
		}
		if e.At.Before(tk.ReopenedAt) || e.Plan == nil || e.Plan.Split == nil || !e.Plan.SplitDone {
			return false, nil
		}
		rejected := slices.ContainsFunc(entries, func(answer journal.Entry) bool {
			return answer.Kind == journal.Answer && answer.ID == e.Plan.ApprovalQuestion && answer.Rejected
		})
		if !rejected {
			return false, nil
		}
		tasks, err := s.tasks.List(ctx)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(tasks, func(task core.Task) bool {
			return task.Ticket == ref && task.Role == "planner" && task.ID != e.Plan.PlannerTask && !task.CreatedAt.Before(e.At)
		}) {
			return false, nil
		}
		_, err = s.replan(ctx, e.Actor, ref)
		return true, err
	}
	return false, nil
}

// withoutKey drops the request's idempotency key from ctx: the writes of a
// plan are many, and only its last one records the request.
func withoutKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestKeyCtx{}, struct{}{})
}

// createPlan creates a plan's tickets in the tracker, mirrors them into
// istari, and records the refs by key in one event, which also records the
// request: a repeat with the same key answers from it. A ticket an agent
// creates while at work on an admitted ticket inherits its admission and
// budget (spec section 4.5).
func (s *Server) createPlan(ctx context.Context, r TicketPlanRequest) (map[string]string, error) {
	if s.syncer == nil || s.tracker == nil {
		return nil, &core.Error{Code: CodeSyncDisabled, Message: "no project has a ticket tracker"}
	}
	repo := r.Plan.Repo
	if repo == "" {
		repo = s.firstRepo
	}
	r.Plan.Repo = repo
	if err := s.synced(r.Plan); err != nil {
		return nil, err
	}
	refs, err := tickets.CreatePlan(withoutKey(ctx), s.tracker, r.Plan, repo)
	if err != nil {
		return nil, &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
	}
	var budgetOf, creator string
	if run, isAgent := runOf(ctx); isAgent {
		budgetOf = run.Ticket
		if run.Role == "implementer" {
			creator = run.Ticket
		}
	}
	out := map[string]string{}
	var list []tickets.Ref
	for _, pt := range r.Plan.Tickets { // in the plan's order
		out[pt.Key] = refs[pt.Key].String()
		list = append(list, refs[pt.Key])
	}
	// Recorded as soon as the tickets exist: a repeat with the same key must
	// not create them again, whatever happens next.
	raw, _ := json.Marshal(map[string]any{"refs": out, "budget_of": budgetOf})
	if _, err := s.store.Append(ctx, store.Event{Type: EventPlanCreated, At: s.clock().UTC(), Actor: r.Actor, Ticket: list[0].String(), Payload: raw}); err != nil {
		return nil, err
	}
	if err := s.syncer.Created(withoutKey(ctx), r.Actor, list, budgetOf); err != nil {
		log.Printf("istari: plan %v: mirroring: %v; the next sync repairs it", out, err)
	}
	if creator != "" {
		// A ticket an implementer files in a sibling repository is a need
		// of its own ticket (spec 4.4).
		if err := s.syncer.Needed(withoutKey(ctx), creator, list); err != nil {
			return nil, fmt.Errorf("api: the tickets %v exist, but they are not needs of %s: %v; ask a human with istari ask to add their Needs lines to %s", out, creator, err, creator)
		}
	}
	return out, nil
}

// synced refuses a plan with a ticket in a repository istari does not sync:
// the plan's own, or one a ticket names (spec 4.4).
func (s *Server) synced(p tickets.Plan) error {
	repos := []string{p.Repo}
	for _, pt := range p.Tickets {
		if pt.Repo != "" {
			repos = append(repos, pt.Repo)
		}
	}
	for _, repo := range repos {
		if !s.repos[strings.ToLower(repo)] {
			return &core.Error{Code: core.CodeInvalidTicket, Message: repo + " is no repository istari syncs: add it with istari repo add"}
		}
	}
	return nil
}

// planAgain answers a repeated plan from the event of its first time.
func (s *Server) planAgain(ctx context.Context, done requestRecord) (any, error) {
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: done.Ticket, TypePrefix: EventPlanCreated}, 0)
	if err != nil {
		return nil, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		var p struct {
			Refs map[string]string `json:"refs"`
		}
		if json.Unmarshal(events[i].Payload, &p) == nil && len(p.Refs) > 0 {
			return p.Refs, nil
		}
	}
	return nil, &core.Error{Code: core.CodeNotFound, Message: "the plan of this key is not recorded"}
}

// PlanAnswer is what istari plan submit answers.
type PlanAnswer struct {
	Size     string   `json:"size,omitempty"`
	Children []string `json:"children,omitempty"`
}

// requirePlan releases a planner without a plan instead of completing its
// task (spec section 4.3).
func (s *Server) requirePlan(ctx context.Context, run runner.Run) error {
	if s.plans == nil {
		return nil
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	task, err := s.tasks.Get(ctx, run.Task)
	if err != nil {
		return err
	}
	// The task starts this round: a plan from before it cannot complete it.
	if slices.ContainsFunc(entries, func(entry journal.Entry) bool {
		return entry.Kind == journal.Plan && !entry.At.Before(task.CreatedAt)
	}) {
		return nil
	}
	reason := "the round has no plan: submit a plan with istari plan submit or ask a human with istari ask"
	if _, err := s.runs.Yield(ctx, run.ID, reason); err != nil {
		return err
	}
	return &core.Error{Code: core.CodeInvalidState, Message: reason + ". This run ends without a result and costs no attempt: stop now; the task is handed out again"}
}

// submitPlan checks, records and, for a split, carries out the planner's
// plan. What code rejects fails the run, unless a later plan of the run is
// accepted.
func (s *Server) submitPlan(ctx context.Context, r PlanSubmitRequest) (any, error) {
	run, isAgent := runOf(ctx)
	switch {
	case !isAgent:
		return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari plan submit is for the planner: it needs the run token in ISTARI_TOKEN"}
	case run.Role != "planner":
		return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the planner submits a plan, not the " + run.Role}
	case s.plans == nil:
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "planning is off: istari has no workspaces"}
	}
	answer, err := s.applyPlan(ctx, run, r.Plan)
	if err != nil {
		if errors.Is(err, runner.ErrChildStandard) {
			return nil, &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
		}
		return nil, s.rejectOrYield(ctx, run, err)
	}
	if _, err := s.runs.Accept(ctx, run.ID); err != nil {
		return nil, err
	}
	return answer, nil
}

func (s *Server) applyPlan(ctx context.Context, run runner.Run, raw string) (PlanAnswer, error) {
	res, err := runner.ParsePlanResult([]byte(raw))
	if err != nil {
		return PlanAnswer{}, err
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return PlanAnswer{}, err
	}
	settings, err := s.engine.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return PlanAnswer{}, err
	}
	if tk, err := s.tickets.Get(ctx, run.Ticket); err != nil || tk.State != core.TicketPlanning {
		if err != nil {
			return PlanAnswer{}, err
		}
		return PlanAnswer{}, fmt.Errorf("plan: %s is %s; a plan is submitted in planning", run.Ticket, tk.State)
	}
	ps := runner.PlanSettings{MaxSize: settings.MaxSize, Gate: settings.PlanGate, DefaultPriority: s.priority}
	if res, err = s.plans.Check(ctx, run, res, ps); err != nil {
		return PlanAnswer{}, err
	}
	answer := PlanAnswer{Size: res.Size}
	if res.Split != nil && len(res.Split.Tickets) > 0 {
		split := *res.Split
		split.Repo = ref.Repo
		if err := s.synced(split); err != nil {
			return PlanAnswer{}, err
		}
		if s.tracker == nil {
			return PlanAnswer{}, fmt.Errorf("plan: splitting needs the ticket tracker")
		}
		if err := tickets.CheckPlan(ctx, s.tracker, split); err != nil {
			return PlanAnswer{}, err
		}
		// Spec approval holds the checked split before any child exists
		// (spec section 4.3). Other splits keep the immediate T5 path.
		if res.SpecChange == "" {
			if answer.Children, err = s.plans.Split(withoutKey(ctx), run, *res.Split); err != nil {
				return PlanAnswer{}, err
			}
		}
	}
	if err := s.plans.Record(ctx, run, res, ps); err != nil {
		return PlanAnswer{}, err
	}
	return answer, nil
}
