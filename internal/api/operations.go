package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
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

// Requests of the operations. Actor names who acts: on the local socket the
// caller says who it is; remote authentication comes later (spec section 11).
type (
	TaskCreateRequest struct {
		Actor string `json:"actor"`
		core.NewTask
	}
	TaskShowRequest struct {
		ID string `json:"id"`
	}
	TaskActRequest struct {
		Actor string `json:"actor"`
		ID    string `json:"id"`
	}
	// GateRejectRequest returns the ticket of the approve task ID for
	// rework, for Reason (spec 4.3).
	GateRejectRequest struct {
		Actor  string `json:"actor"`
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	TaskClaimRequest struct {
		Actor string `json:"actor"`
		ID    string `json:"id,omitempty"`   // claim this task, or
		Role  string `json:"role,omitempty"` // the oldest ready task of this role ("" = any)
	}
	LeaseRequest struct {
		Lease  core.Lease `json:"lease"`
		Reason string     `json:"reason,omitempty"` // fail
		Kind   string     `json:"kind,omitempty"`   // block
	}
	TicketCreateRequest struct {
		Actor   string `json:"actor"`
		Ref     string `json:"ref"`
		Project string `json:"project,omitempty"`
	}
	TicketShowRequest struct {
		Ref string `json:"ref"`
	}
	TicketFireRequest struct {
		Actor   string `json:"actor"`
		Ref     string `json:"ref"`
		Trigger string `json:"trigger"`
	}
	TicketHoldRequest struct {
		Actor  string `json:"actor"`
		Ref    string `json:"ref"`
		Reason string `json:"reason"` // hold: the reason; unhold: only a hold of this reason ("" = any)
	}
	ActorRequest struct {
		Actor string `json:"actor"`
	}
	RunRequest struct {
		ID string `json:"id"`
	}
	RunActRequest struct {
		Actor string `json:"actor"`
		ID    string `json:"id"`
	}
	RunLogsRequest struct {
		ID    string               `json:"id"`
		After runner.TranscriptPos `json:"after"` // from an earlier answer's next
	}
	PushRequest struct {
		Actor  string `json:"actor"`
		Branch string `json:"branch,omitempty"` // "": the ticket's own branch
		Force  bool   `json:"force,omitempty"`  // with a lease on what istari last saw
	}
	TicketPlanRequest struct {
		Actor string       `json:"actor"`
		Plan  tickets.Plan `json:"plan"`
	}
	PROpenRequest struct {
		Actor string `json:"actor"`
		Title string `json:"title"`
		Body  string `json:"body"` // Summary, Evidence, Merge Danger
	}
	PlanSubmitRequest struct {
		Actor string `json:"actor"`
		Plan  string `json:"plan"` // the YAML the planner wrote: code parses it
	}
	ReviewSubmitRequest struct {
		Actor  string `json:"actor"`
		Report string `json:"report"` // the YAML the reviewer wrote: code parses it
	}
	ReviewReplyRequest struct {
		Actor   string `json:"actor"`
		Finding int    `json:"finding"` // the finding's number in the latest review, from 1
		Text    string `json:"text"`    // why it is not a flaw in this place
	}
	AskRequest struct {
		Actor    string `json:"actor"`
		Question string `json:"question"` // verbatim, as the agent wrote it
	}
	AssumeRequest struct {
		Actor      string `json:"actor"`
		Assumption string `json:"assumption"` // verbatim, as the agent wrote it
	}
	RefineSubmitRequest struct {
		Actor  string `json:"actor"`
		Result string `json:"result"` // the YAML the refiner wrote, as written: code parses it
	}
	CheckpointRequest struct {
		Actor   string `json:"actor"`
		Message string `json:"message"` // "<done>; <next>"
	}
	// CycleRequest supplies phase intent, never a command or check result.
	CycleRequest struct {
		Actor string `json:"actor"`
		Cycle string `json:"cycle,omitempty"`
	}
	RunCompleteRequest struct {
		Evidence *journal.CompletionEvidence `json:"evidence,omitempty"`
		Actor    string                      `json:"actor"`
		Message  string                      `json:"message,omitempty"`
		// CIUnrelated is an implementer's answer that the red CI of its pull
		// request is not caused by the change, and why (spec 4.3).
		CIUnrelated string `json:"ci_unrelated,omitempty"`
	}
	DispatchRequest struct {
		Actor   string `json:"actor"`
		Project string `json:"project,omitempty"` // empty: all projects
	}
	TimerScheduleRequest struct {
		Actor   string          `json:"actor"`
		In      string          `json:"in,omitempty"` // a Go duration from the daemon's now, or
		At      time.Time       `json:"at,omitzero"`  // a moment
		Op      string          `json:"op"`
		Request json.RawMessage `json:"request"`
	}
	TicketReadyRequest struct {
		Actor string `json:"actor"`
		Ref   string `json:"ref"`
	}
	TicketResumeRequest struct {
		Actor string `json:"actor"`
		Ref   string `json:"ref"`
	}
	TicketGrantRoundRequest struct {
		Actor  string `json:"actor"`
		Ref    string `json:"ref"`
		Reason string `json:"reason"`
	}
	// TicketGrantRoundResponse says whether a review round was granted and
	// which round it is.
	TicketGrantRoundResponse struct {
		Granted bool `json:"granted"`
		Round   int  `json:"round,omitempty"`
	}
	TicketUnholdBudgetRequest struct {
		Actor  string `json:"actor"`
		Ref    string `json:"ref"`
		Anyway bool   `json:"anyway,omitempty"` // lift the hold with the budget still spent
	}
	TicketAnswerRequest struct {
		Actor    string `json:"actor"`
		Ref      string `json:"ref"`
		Question string `json:"question,omitempty"` // the question's id; "" = the one the text names, else the oldest open one
		Text     string `json:"text"`
		// Reject, when set, rejects the spec change of the plan with this
		// reason instead of an answer text (spec 4.3).
		Reject string `json:"reject,omitempty"`
	}
	TicketPriorityRequest struct {
		Actor    string `json:"actor"`
		Ref      string `json:"ref"`
		Priority string `json:"priority"`
	}
	// TicketSizeRequest raises a ticket's size label for a trusted human.
	TicketSizeRequest struct {
		Actor string `json:"actor"`
		Ref   string `json:"ref"`
		Size  string `json:"size"`
	}
	Empty struct{}
)

// TicketJournal is the answer of ticket.journal: the stored journal entries
// of a ticket in order, and the work state they give (spec section 4.6), the
// source of the ticket's work state block in the tracker.
type TicketJournal struct {
	Entries   []journal.Entry   `json:"entries"`
	WorkState journal.WorkState `json:"work_state"`
}

// DailyBudget is the answer of budget.daily: what the runs that started on
// the day of the daemon's local time cost, and the daily budget of the
// installation (spec section 7.5). BudgetUSD 0: no cap.
type DailyBudget struct {
	Day       string  `json:"day"` // YYYY-MM-DD
	SpentUSD  float64 `json:"spent_usd"`
	BudgetUSD float64 `json:"budget_usd"`
}

var errNoActor = errors.New("the request names no actor")

func needActor(actor string) error {
	if actor == "" {
		return errNoActor
	}
	return nil
}

func (r *TicketGrantRoundRequest) validate() error { return needActor(r.Actor) }

func (r *TaskCreateRequest) validate() error   { return needActor(r.Actor) }
func (r *TaskActRequest) validate() error      { return needActor(r.Actor) }
func (r *TaskClaimRequest) validate() error    { return needActor(r.Actor) }
func (r *LeaseRequest) validate() error        { return needActor(r.Lease.Owner) }
func (r *TicketCreateRequest) validate() error { return needActor(r.Actor) }
func (r *TicketFireRequest) validate() error   { return needActor(r.Actor) }
func (r *TicketHoldRequest) validate() error   { return needActor(r.Actor) }
func (r *TicketReadyRequest) validate() error  { return needActor(r.Actor) }
func (r *DispatchRequest) validate() error     { return needActor(r.Actor) }
func (r *ActorRequest) validate() error        { return needActor(r.Actor) }
func (r *RunActRequest) validate() error       { return needActor(r.Actor) }
func (r *RunCompleteRequest) validate() error  { return needActor(r.Actor) }
func (r *CycleRequest) validate() error        { return needActor(r.Actor) }
func (r *PushRequest) validate() error         { return needActor(r.Actor) }
func (r *CheckpointRequest) validate() error   { return needActor(r.Actor) }
func (r *RefineSubmitRequest) validate() error { return needActor(r.Actor) }
func (r *PlanSubmitRequest) validate() error   { return needActor(r.Actor) }
func (r *ReviewSubmitRequest) validate() error { return needActor(r.Actor) }
func (r *PROpenRequest) validate() error       { return needActor(r.Actor) }
func (r *TicketPlanRequest) validate() error   { return needActor(r.Actor) }
func (r *ReviewReplyRequest) validate() error {
	switch {
	case r.Finding < 1:
		return errors.New("a reply names a finding by its number, from 1")
	case strings.TrimSpace(r.Text) == "":
		return errors.New("a reply needs its text: why the finding is not a flaw here")
	}
	return needActor(r.Actor)
}
func (r *TimerScheduleRequest) validate() error {
	if r.In != "" {
		d, err := time.ParseDuration(r.In)
		if err != nil || d <= 0 || !r.At.IsZero() {
			return errors.New("in must be a positive duration, and at must then be empty")
		}
	} else if r.At.IsZero() {
		return errors.New("the request names no time: in or at")
	}
	return needActor(r.Actor)
}

// CodeSyncDisabled refuses istari sync when no tracker is configured.
const CodeSyncDisabled = "sync_disabled"

// CodeRateLimited refuses a submit that GitHub refused for the rate limit:
// the result is not wrong, it is to be submitted again later (#192, #208).
const CodeRateLimited = "rate_limited"

// OK is the response of operations that return nothing else.
type OK struct {
	OK bool `json:"ok"`
}

// orEmpty answers an empty list as [], not null.
func orEmpty(list []runner.Workspace, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []runner.Workspace{}
	}
	return list, nil
}

func ok(err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return OK{OK: true}, nil
}

func (s *Server) operations() map[string]operation {
	t, k := s.tasks, s.tickets
	// Answers to a write repeated with its idempotency key, built from the
	// current projections: the write itself is not performed again.
	okAgain := func(context.Context, requestRecord) (any, error) { return OK{OK: true}, nil }
	taskAgain := func(ctx context.Context, r requestRecord) (any, error) { return t.Get(ctx, r.Task) }
	leaseAgain := func(ctx context.Context, r requestRecord) (any, error) { return t.LeaseOf(ctx, r.Task, r.Actor) }
	ticketAgain := func(ctx context.Context, r requestRecord) (any, error) { return k.Get(ctx, r.Ticket) }
	timerAgain := func(ctx context.Context, r requestRecord) (any, error) {
		timers, err := s.sched.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, timer := range timers {
			if timer.ID == r.Timer {
				return timer, nil
			}
		}
		return nil, &core.Error{Code: core.CodeNotFound, Message: "timer " + r.Timer + " does not exist"}
	}

	return map[string]operation{
		"task.list": read(func(ctx context.Context, _ Empty) (any, error) { return t.List(ctx) }),
		"task.show": read(func(ctx context.Context, r TaskShowRequest) (any, error) { return t.Get(ctx, r.ID) }),
		"task.create": write(taskAgain, func(ctx context.Context, r TaskCreateRequest) (any, error) {
			return t.Create(ctx, r.Actor, r.NewTask)
		}),
		"task.claim": write(leaseAgain, func(ctx context.Context, r TaskClaimRequest) (any, error) {
			if r.ID != "" {
				return t.Claim(ctx, r.Actor, r.ID)
			}
			return t.ClaimReady(ctx, r.Actor, r.Role)
		}),
		"task.renew":    write(leaseAgain, func(ctx context.Context, r LeaseRequest) (any, error) { return t.Renew(ctx, r.Lease) }),
		"task.release":  write(okAgain, func(ctx context.Context, r LeaseRequest) (any, error) { return ok(t.Release(ctx, r.Lease)) }),
		"task.complete": write(okAgain, func(ctx context.Context, r LeaseRequest) (any, error) { return ok(t.Complete(ctx, r.Lease)) }),
		"task.fail":     write(okAgain, func(ctx context.Context, r LeaseRequest) (any, error) { return ok(t.Fail(ctx, r.Lease, r.Reason)) }),
		"task.block":    write(okAgain, func(ctx context.Context, r LeaseRequest) (any, error) { return ok(t.Block(ctx, r.Lease, r.Kind)) }),
		"task.unblock":  write(okAgain, func(ctx context.Context, r TaskActRequest) (any, error) { return ok(t.Unblock(ctx, r.Actor, r.ID)) }),
		"task.cancel":   write(okAgain, func(ctx context.Context, r TaskActRequest) (any, error) { return ok(t.Cancel(ctx, r.Actor, r.ID)) }),
		"task.retry":    write(okAgain, func(ctx context.Context, r TaskActRequest) (any, error) { return ok(t.Retry(ctx, r.Actor, r.ID)) }),

		"ticket.content": read(s.ticketContent),
		"ticket.list": read(func(ctx context.Context, _ Empty) (any, error) {
			all, err := k.List(ctx)
			if err != nil {
				return nil, err
			}
			return s.views(ctx, all)
		}),
		"ticket.show": read(func(ctx context.Context, r TicketShowRequest) (any, error) {
			tk, err := k.Get(ctx, r.Ref)
			if err != nil {
				return nil, err
			}
			views, err := s.views(ctx, []core.Ticket{tk})
			if err != nil {
				return nil, err
			}
			return views[0], nil
		}),
		// ticket.journal is for the operator (istari top, spec section
		// 10.2): an agent reads its journal in its brief.
		"ticket.journal": read(func(ctx context.Context, r TicketShowRequest) (any, error) {
			if _, err := k.Get(ctx, r.Ref); err != nil {
				return nil, err
			}
			ref, err := tickets.ParseRef(r.Ref)
			if err != nil {
				return nil, &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
			}
			entries, err := s.journal.Stored(ctx, ref)
			if err != nil {
				return nil, err
			}
			return TicketJournal{Entries: entries, WorkState: journal.Summarize(entries)}, nil
		}),
		"ticket.create": write(ticketAgain, func(ctx context.Context, r TicketCreateRequest) (any, error) {
			return k.Create(ctx, r.Actor, r.Ref, r.Project)
		}),
		// ticket.fire never admits (spec 4.5, 7.7): admission checks trust
		// and the standard, so it goes through ticket.ready or the sync.
		"ticket.fire": write(ticketAgain, func(ctx context.Context, r TicketFireRequest) (any, error) {
			if r.Trigger == "accept" {
				return nil, &core.Error{Code: core.CodeInvalidTransition, Message: "a ticket is admitted with istari ticket ready, not by firing accept"}
			}
			return k.Fire(ctx, r.Actor, r.Ref, r.Trigger)
		}),
		"ticket.resume": write(s.resumeAgain, func(ctx context.Context, r TicketResumeRequest) (any, error) {
			return s.resume(ctx, r.Actor, r.Ref)
		}),
		// ticket.grant_round grants a ticket whose review rounds ran out one
		// more (spec 4.3, 7.6): humans only. The journal notes who granted
		// it and why. A repeat answers the last grant.
		"ticket.grant_round": write(s.lastGrant, func(ctx context.Context, r TicketGrantRoundRequest) (any, error) {
			round, granted, err := s.engine.GrantRound(ctx, r.Ref, r.Actor, r.Reason)
			if err != nil || !granted {
				return TicketGrantRoundResponse{}, err
			}
			ref, err := tickets.ParseRef(r.Ref)
			if err != nil {
				return nil, err
			}
			if err := s.journal.Append(ctx, ref, grantNote(r.Actor, round, r.Reason)); err != nil {
				return nil, err
			}
			return TicketGrantRoundResponse{Granted: true, Round: round}, nil
		}),
		"ticket.unhold_budget": write(s.unholdAgain, func(ctx context.Context, r TicketUnholdBudgetRequest) (any, error) {
			return s.unhold(ctx, r.Actor, r.Ref, r.Anyway)
		}),
		"ticket.answer": write(s.answerAgain, func(ctx context.Context, r TicketAnswerRequest) (any, error) {
			return s.answer(ctx, r)
		}),
		// A repeat recovers again: recover skips the tickets istari has, so
		// it recovers only what the first call left, or reports what still
		// fails.
		"recover": convergent(write(okAgain, func(ctx context.Context, r ActorRequest) (any, error) {
			return s.recoverTickets(ctx, r.Actor)
		})),
		"ticket.hold": write(ticketAgain, func(ctx context.Context, r TicketHoldRequest) (any, error) {
			return k.SetHold(ctx, r.Actor, r.Ref, r.Reason)
		}),
		// ticket.priority sets a ticket's priority (spec 4.9): humans only.
		// A synced ticket's label is written at once.
		"ticket.priority": write(ticketAgain, func(ctx context.Context, r TicketPriorityRequest) (any, error) {
			if s.syncer != nil {
				return s.syncer.SetPriority(ctx, r.Actor, r.Ref, r.Priority)
			}
			return k.SetPriority(ctx, r.Actor, r.Ref, r.Priority)
		}),
		// ticket.size raises a synced ticket's size label for a trusted
		// member; the budget follows the size (spec 4.7 and 7.5).
		"ticket.size": write(ticketAgain, func(ctx context.Context, r TicketSizeRequest) (any, error) {
			if err := requireHuman(r.Actor, "the size of a ticket is raised"); err != nil {
				return nil, err
			}
			if s.syncer == nil {
				return nil, &core.Error{Code: tickets.CodeNotTrusted, Message: "no project has a ticket tracker: nobody is trusted to raise the size of " + r.Ref}
			}
			return s.syncer.RaiseSize(ctx, r.Actor, r.Ref, r.Size)
		}),
		// Gates: the tasks a human performs (spec section 9), and the approve
		// task where istari gate approve stands in for a GitHub review (4.3).
		"gate.list": read(func(ctx context.Context, _ Empty) (any, error) {
			all, err := t.List(ctx)
			if err != nil {
				return nil, err
			}
			gates := []core.Task{}
			for _, task := range all {
				if task.Role == pipeline.RoleHuman && task.State == core.TaskReady {
					gates = append(gates, task)
					continue
				}
				switch _, open, err := s.openMergeGate(ctx, task); {
				case err != nil:
					return nil, err
				case open:
					gates = append(gates, task)
				}
			}
			return gates, nil
		}),
		"gate.approve": write(s.approveAgain, func(ctx context.Context, r TaskActRequest) (any, error) {
			if !strings.HasPrefix(r.Actor, "human:") {
				return nil, &core.Error{Code: core.CodeHumanOnly, Message: "a gate is approved by a human, not " + r.Actor}
			}
			task, err := t.Get(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			if task.Role == pipeline.RoleGitHubReview {
				return s.approveMerge(ctx, r.Actor, task)
			}
			if task.Role != pipeline.RoleHuman {
				return nil, &core.Error{Code: core.CodeInvalidTask, Message: r.ID + " is a " + task.Role + " task, not a gate"}
			}
			lease, err := t.Claim(ctx, r.Actor, r.ID)
			if err != nil {
				return nil, err
			}
			if err := t.Complete(ctx, lease); err != nil {
				return nil, err
			}
			return t.Get(ctx, r.ID)
		}),
		"gate.reject": write(s.rejectAgain, func(ctx context.Context, r GateRejectRequest) (any, error) {
			return s.rejectMerge(ctx, r.Actor, r.ID, r.Reason)
		}),
		// Runs (spec sections 7.2 and 9).
		"run.list": read(func(ctx context.Context, _ Empty) (any, error) { return s.runs.List(ctx) }),
		// The slots paused because their harness did not start (spec 7.3).
		"runner.slots": read(func(context.Context, Empty) (any, error) {
			if s.runner == nil {
				return nil, nil
			}
			return s.runner.Paused(), nil
		}),
		// The GitHub requests of the last hour by kind and the quota left (#208).
		"github.requests": read(func(context.Context, Empty) (any, error) {
			if s.github == nil {
				return nil, nil
			}
			return s.github.Stats(), nil
		}),
		// The merge mode and the review rules of the main branch of each
		// repository, for istari doctor (spec 11).
		"merge.rules": read(func(ctx context.Context, _ Empty) (any, error) {
			return s.mergeRules(ctx), nil
		}),
		// The spend of the day against the daily budget (spec sections 7.5 and 10).
		"budget.daily": read(func(ctx context.Context, _ Empty) (any, error) {
			runs, err := s.runs.List(ctx)
			if err != nil {
				return nil, err
			}
			now := s.clock()
			return DailyBudget{Day: now.Format(time.DateOnly), SpentUSD: runner.DailySpend(runs, now), BudgetUSD: s.daily}, nil
		}),
		"run.show": read(func(ctx context.Context, r RunRequest) (any, error) { return s.runs.Get(ctx, r.ID) }),
		"run.logs": read(func(ctx context.Context, r RunLogsRequest) (any, error) { return s.runLogs(ctx, r) }),
		"run.stop": write(okAgain, func(ctx context.Context, r RunActRequest) (any, error) {
			if s.runner == nil {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "the runner is off"}
			}
			return ok(s.runner.Stop(ctx, r.ID, r.Actor))
		}),
		// run.complete is istari complete: the agent's word that its work is
		// done; the runner completes the task when the harness exits.
		"run.complete": write(okAgain, func(ctx context.Context, r RunCompleteRequest) (any, error) {
			run, isAgent := runOf(ctx)
			if !isAgent {
				return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari complete is for an agent: it needs the run token in ISTARI_TOKEN"}
			}
			if run.Role == "implementer" {
				if run.Completed != "" {
					return ok(nil)
				}
				if err := s.requirePullRequest(ctx, run, r.Evidence); err != nil {
					return nil, err
				}
			}
			if r.CIUnrelated != "" {
				if err := s.ciUnrelated(ctx, run, r.CIUnrelated); err != nil {
					return nil, err
				}
			}
			if run.Role == "reviewer" {
				// The verdict needs the report (spec 7.6): a reviewer that
				// ends without one fails its run, and the attempt counts.
				if _, submitted, err := s.reviewOf(ctx, run.Ticket, run.Task); err != nil {
					return nil, err
				} else if !submitted {
					return nil, &core.Error{Code: core.CodeInvalidState, Message: "submit the review with istari review submit before istari complete"}
				}
			}
			if run.Role == "planner" {
				if err := s.requirePlan(ctx, run); err != nil {
					return nil, err
				}
			}
			_, err := s.runs.Complete(ctx, run.ID, r.Message)
			return ok(err)
		}),
		// vcs.push pushes an agent's work to its ticket branch, and only
		// there (spec sections 2.1 and 11): the implementer's run alone.
		"vcs.push": write(okAgain, func(ctx context.Context, r PushRequest) (any, error) { return ok(s.push(ctx, r)) }),
		"whoami":   read(func(ctx context.Context, _ Empty) (any, error) { return s.whoami(ctx) }),
		// pr.open is istari pr open (spec 7.7): the full checks run by code,
		// the description checked, a draft linked to the ticket.
		"delivery.submit": write(okAgain, func(ctx context.Context, r ActorRequest) (any, error) {
			run, agent := runOf(ctx)
			if !agent || run.Role != "implementer" {
				return nil, &core.Error{Code: CodeTokenForbidden, Message: "delivery submission needs an implementer run token"}
			}
			tk, err := s.tickets.Get(ctx, run.Ticket)
			if err != nil {
				return nil, err
			}
			if tk.Delivery.Mode != "direct" || run.Completed != "" {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "submit an active direct implementation"}
			}
			if s.saves == nil {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "configure workspaces before submission"}
			}
			candidate, err := s.saves.Submit(ctx, run, tk.Delivery)
			if errors.Is(err, runner.ErrMainRed) {
				if _, holdErr := s.tickets.SetHold(ctx, "system", run.Ticket, "needs_input"); holdErr != nil {
					return nil, holdErr
				}
				if _, yieldErr := s.runs.Yield(ctx, run.ID, err.Error()); yieldErr != nil {
					return nil, yieldErr
				}
			}
			if err != nil {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: err.Error()}
			}
			return candidate, nil
		}),
		"pr.open": write(okAgain, func(ctx context.Context, r PROpenRequest) (any, error) {
			run, isAgent := runOf(ctx)
			switch {
			case !isAgent:
				return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari pr open is for the implementer: it needs the run token in ISTARI_TOKEN"}
			case run.Role != "implementer":
				return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the implementer opens a pull request, not the " + run.Role}
			}
			ticket, err := s.tickets.Get(ctx, run.Ticket)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if ticket.Delivery.Mode == "direct" {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "direct mode requires istari delivery submit instead of a pull request"}
			}
			if s.prs == nil {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "pull requests are off: istari has no GitHub access"}
			}
			pr, err := s.prs.Open(ctx, run, r.Title, r.Body)
			if errors.Is(err, runner.ErrMainRed) {
				// Not the agent's failure: its task waits for the hold to
				// be lifted, without spending an attempt (spec 7.7).
				if _, yerr := s.runs.Yield(ctx, run.ID, err.Error()); yerr != nil {
					return nil, yerr
				}
			}
			if err != nil {
				return nil, &core.Error{Code: core.CodeInvalidState, Message: err.Error()}
			}
			return pr, nil
		}),
		// plan.submit is istari plan submit (spec 4.9): code checks the plan
		// against the repository and the ticket, records it, and splits.
		"plan.submit": write(okAgain, func(ctx context.Context, r PlanSubmitRequest) (any, error) { return s.submitPlan(ctx, r) }),
		// review.submit is istari review submit (spec 7.6): code checks the
		// findings and records the report; the verdict is the pipeline's.
		"review.submit": write(okAgain, func(ctx context.Context, r ReviewSubmitRequest) (any, error) { return s.submitReview(ctx, r) }),
		// review.reply is istari review reply (spec 7.6): the implementer's
		// answer to a finding of the latest review, in the ticket journal.
		"review.reply": write(okAgain, func(ctx context.Context, r ReviewReplyRequest) (any, error) { return s.replyToFinding(ctx, r) }),
		// ask is istari ask (spec 4.6): an agent's question in the ticket
		// journal and the hold needs_input, which ends the run.
		"ask": write(okAgain, func(ctx context.Context, r AskRequest) (any, error) {
			run, isAgent := runOf(ctx)
			if !isAgent {
				return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari ask is for an agent: it needs the run token in ISTARI_TOKEN"}
			}
			q, err := s.questions.Ask(ctx, run, r.Question)
			return s.yieldOnQuestion(ctx, run, q, err)
		}),
		// assume is istari assume (spec 7.1): an agent's assumption in the
		// ticket journal, as the repository's questions mode and
		// max_assumptions allow.
		"assume": write(okAgain, func(ctx context.Context, r AssumeRequest) (any, error) {
			run, isAgent := runOf(ctx)
			if !isAgent {
				return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari assume is for an agent: it needs the run token in ISTARI_TOKEN"}
			}
			ref, err := tickets.ParseRef(run.Ticket)
			if err != nil {
				return nil, err
			}
			settings, err := s.engine.SettingsOf(ctx, ref.Repo)
			if err != nil {
				return nil, err
			}
			e, err := s.questions.Assume(ctx, run, r.Assumption, runner.QuestionSettings{Mode: settings.Questions, MaxAssumptions: settings.MaxAssumptions})
			if err == nil && e.Kind == journal.Assumption && s.prs != nil {
				// The assumption is in the journal already: a failed update of
				// the description is logged, and the next istari pr open
				// writes the section again.
				if perr := s.prs.UpdateAssumptions(ctx, run.Ticket); perr != nil {
					log.Printf("istari: assumptions of the pull request of %s: %v", run.Ticket, perr)
				}
			}
			return s.yieldOnQuestion(ctx, run, e, err)
		}),
		// refine.submit is the refiner's structured result (spec 4.5): code
		// checks and applies it; what it rejects fails the run, unless a later
		// result of the run is accepted.
		"refine.submit": write(okAgain, func(ctx context.Context, r RefineSubmitRequest) (any, error) {
			run, isAgent := runOf(ctx)
			switch {
			case !isAgent:
				return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari refine submit is for the refiner: it needs the run token in ISTARI_TOKEN"}
			case run.Role != "refiner":
				return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the refiner submits a refine result, not the " + run.Role}
			case s.refines == nil:
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "refining is off: istari has no ticket tracker"}
			}
			res, err := runner.ParseRefine([]byte(r.Result))
			if err == nil {
				err = s.refines.Apply(ctx, run, res)
			}
			if err != nil {
				return nil, s.rejectOrYield(ctx, run, err)
			}
			if _, err := s.runs.Accept(ctx, run.ID); err != nil {
				return nil, err
			}
			return OK{OK: true}, nil
		}),
		"cycle.red": write(s.cycleAgain, func(ctx context.Context, r CycleRequest) (any, error) {
			return s.cycle(ctx, r, "red")
		}),
		"cycle.green": write(s.cycleAgain, func(ctx context.Context, r CycleRequest) (any, error) {
			return s.cycle(ctx, r, "green")
		}),
		// checkpoint saves local recovery content and metadata (spec sections 4.6 and 7.7).
		"checkpoint": write(okAgain, func(ctx context.Context, r CheckpointRequest) (any, error) {
			run, isAgent := runOf(ctx)
			switch {
			case !isAgent:
				return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari checkpoint is for an agent: it needs the run token in ISTARI_TOKEN"}
			case run.Role != "implementer":
				return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the implementer makes checkpoints, not the " + run.Role}
			case s.saves == nil:
				return nil, &core.Error{Code: core.CodeInvalidState, Message: "checkpoints are off: istari has no workspaces"}
			}
			e, err := s.saves.Make(ctx, run, r.Message)
			if err != nil {
				return nil, err
			}
			return e.Checkpoint, nil
		}),
		// ticket.plan is istari ticket create (spec section 4.9): a set of
		// linked tickets, validated as a whole before the first write.
		"ticket.plan": write(func(ctx context.Context, done requestRecord) (any, error) { return s.planAgain(ctx, done) },
			func(ctx context.Context, r TicketPlanRequest) (any, error) { return s.createPlan(ctx, r) }),
		// Ticket worktrees (spec section 7.2).
		"workspace.list": read(func(ctx context.Context, _ Empty) (any, error) {
			if s.spaces == nil {
				return []runner.Workspace{}, nil
			}
			return s.spaces.List(ctx)
		}),
		"workspace.orphans": read(func(ctx context.Context, _ Empty) (any, error) {
			if s.spaces == nil {
				return []runner.Workspace{}, nil
			}
			all, err := k.List(ctx)
			if err != nil {
				return nil, err
			}
			return orEmpty(s.spaces.Orphans(ctx, all))
		}),
		"workspace.prune": write(okAgain, func(ctx context.Context, _ ActorRequest) (any, error) {
			if s.spaces == nil {
				return []runner.Workspace{}, nil
			}
			all, err := k.List(ctx)
			if err != nil {
				return nil, err
			}
			return orEmpty(s.spaces.Prune(ctx, all))
		}),
		"dispatch.pause": write(okAgain, func(ctx context.Context, r DispatchRequest) (any, error) { return ok(t.Pause(ctx, r.Actor, r.Project)) }),
		"dispatch.resume": write(okAgain, func(ctx context.Context, r DispatchRequest) (any, error) {
			return ok(t.Resume(ctx, r.Actor, r.Project))
		}),
		// ticket.ready admits a ticket by hand (spec 4.5): the actor must be
		// human:<tracker login> of a trusted member.
		"ticket.ready": write(ticketAgain, func(ctx context.Context, r TicketReadyRequest) (any, error) {
			if s.syncer == nil {
				return nil, &core.Error{Code: CodeSyncDisabled, Message: "no project has a ticket tracker"}
			}
			login, ok := strings.CutPrefix(r.Actor, "human:")
			if !ok || login == "" {
				return nil, &core.Error{Code: tickets.CodeNotTrusted, Message: "admission needs a human actor: human:<tracker login>"}
			}
			if err := s.syncer.Ready(ctx, login, r.Ref); err != nil {
				return nil, err
			}
			return k.Get(ctx, r.Ref)
		}),
		// sync.run polls the tracker now. It writes, but a repeat is harmless,
		// so it takes no idempotency key.
		"sync.run": read(func(ctx context.Context, _ Empty) (any, error) {
			if s.syncer == nil {
				return nil, &core.Error{Code: CodeSyncDisabled, Message: "no project has a ticket tracker to sync"}
			}
			return s.syncer.Sync(ctx)
		}),
		"timer.list": read(func(ctx context.Context, _ Empty) (any, error) { return s.sched.List(ctx) }),
		"timer.schedule": write(timerAgain, func(ctx context.Context, r TimerScheduleRequest) (any, error) {
			at := r.At
			if r.In != "" {
				d, _ := time.ParseDuration(r.In) // validated
				at = s.clock().Add(d)
			}
			return s.sched.Schedule(ctx, r.Actor, at, r.Op, r.Request)
		}),

		"ticket.unhold": write(ticketAgain, func(ctx context.Context, r TicketHoldRequest) (any, error) {
			return k.ClearHold(ctx, r.Actor, r.Ref, r.Reason)
		}),
	}
}

func (s *Server) cycle(ctx context.Context, request CycleRequest, phase string) (any, error) {
	run, active := runOf(ctx)
	switch {
	case !active:
		return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "cycle evidence needs the active run token in ISTARI_TOKEN"}
	case run.Role != "implementer":
		return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the implementer records cycle evidence"}
	case s.saves == nil:
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "cycle checks are off: configure ticket workspaces"}
	}
	service := runner.NewCycles(s.saves)
	if phase == "red" {
		return service.Red(ctx, run)
	}
	return service.Green(ctx, run, request.Cycle)
}

func (s *Server) cycleAgain(ctx context.Context, done requestRecord) (any, error) {
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: done.Ticket, TypePrefix: journal.EventPrefix}, 0)
	if err != nil {
		return nil, err
	}
	var result *journal.CycleEntry
	for _, event := range events {
		var entry journal.Entry
		if err := json.Unmarshal(event.Payload, &entry); err != nil {
			return nil, err
		}
		if entry.Cycle != nil && (event.Cursor == done.Cursor || (result != nil && entry.Cycle.Attempt == result.Attempt)) {
			result = entry.Cycle
		}
	}
	if result == nil {
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "cycle attempt is unavailable; inspect the ticket journal before another cycle"}
	}
	return result, nil
}

// approveAgain answers a repeated gate.approve. The claim of a human gate is
// the first write, and the key records it; when the complete after it
// failed, the gate is still claimed by the approver, and the repeat
// completes it. When that complete fails again, the repeat reports it.
func (s *Server) approveAgain(ctx context.Context, done requestRecord) (any, error) {
	task, err := s.tasks.Get(ctx, done.Task)
	if err != nil || task.Role != pipeline.RoleHuman || task.State != core.TaskClaimed || task.Owner != done.Actor {
		return task, err
	}
	lease, err := s.tasks.LeaseOf(ctx, done.Task, done.Actor)
	if err != nil {
		return nil, err
	}
	if err := s.tasks.Complete(ctx, lease); err != nil {
		return nil, err
	}
	return s.tasks.Get(ctx, done.Task)
}

// grantNote is the journal note of a granted review round.
func grantNote(actor string, round int, reason string) journal.Entry {
	return journal.Entry{Kind: journal.Note, Actor: actor, Text: fmt.Sprintf("granted review round %d: %s", round, reason)}
}

// lastGrant answers a repeated ticket.grant_round from the
// ticket.round_granted of the request: only a write that granted a round
// leaves a record. A record from before Cursor has only the ticket's last
// grant. When the first call failed to write the grant's note, the repeat
// writes it; it never grants a second round.
func (s *Server) lastGrant(ctx context.Context, done requestRecord) (any, error) {
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: done.Ticket, TypePrefix: core.EventTicketRoundGranted}, 0)
	if err != nil {
		return nil, err
	}
	i := len(events) - 1
	if done.Cursor != "" {
		i = slices.IndexFunc(events, func(e store.Event) bool { return e.Cursor == done.Cursor })
	}
	if i < 0 {
		return TicketGrantRoundResponse{}, nil
	}
	var p struct {
		Actor  string `json:"actor"`
		Reason string `json:"reason"`
		Round  int    `json:"round"`
	}
	if err := json.Unmarshal(events[i].Payload, &p); err != nil {
		return nil, err
	}
	ref, err := tickets.ParseRef(done.Ticket)
	if err != nil {
		return nil, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return nil, err
	}
	note := grantNote(p.Actor, p.Round, p.Reason)
	if !slices.ContainsFunc(entries, func(e journal.Entry) bool { return e.Kind == note.Kind && e.Text == note.Text }) {
		if err := s.journal.Append(ctx, ref, note); err != nil {
			return nil, err
		}
	}
	return TicketGrantRoundResponse{Granted: true, Round: p.Round}, nil
}

// ciUnrelated records an implementer's answer that the red CI of its pull
// request is not caused by the change; verify then reruns the failed jobs
// once instead of starting a round (spec 4.3).
func (s *Server) ciUnrelated(ctx context.Context, run runner.Run, reason string) error {
	const next = "; complete without --ci-unrelated"
	if run.Role != "implementer" {
		return &core.Error{Code: CodeTokenForbidden, Message: "only the implementer answers a red CI as not caused by the change, not the " + run.Role + next}
	}
	if s.watch == nil {
		return &core.Error{Code: core.CodeInvalidState, Message: "CI is not watched: istari has no GitHub access" + next}
	}
	err := s.watch.Unrelated(ctx, run.Ticket, reason)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &core.Error{Code: core.CodeInvalidState, Message: run.Ticket + " has no pull request istari watches: open it with istari pr open" + next}
	case errors.Is(err, vcs.ErrNotRed):
		return &core.Error{Code: core.CodeInvalidState, Message: err.Error() + ": wait until CI is red" + next}
	}
	return err
}
