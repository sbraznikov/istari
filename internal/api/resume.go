package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// resume makes an unfinished ticket's work go on now (spec sections 4.1 and
// 4.6, istari ticket resume): a paused hold is lifted, and a claimed task
// whose run is gone goes back to ready without waiting for its lease. The
// next run starts from the ticket, its journal and its branch, with the main
// branch merged in. Tasks whose attempts ran out are istari ticket retry's.
func (s *Server) resume(ctx context.Context, actor, ref string) (core.Ticket, error) {
	if err := requireHuman(actor, "a ticket is resumed"); err != nil {
		return core.Ticket{}, err
	}
	tk, err := s.tickets.Get(ctx, ref)
	if err != nil {
		return core.Ticket{}, err
	}
	if tk.State == core.TicketDone || tk.State == core.TicketCanceled {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidState, Message: ref + " is " + string(tk.State) + ": there is nothing to resume"}
	}
	all, err := s.tasks.List(ctx)
	if err != nil {
		return core.Ticket{}, err
	}
	for _, task := range all {
		if task.Ticket != ref {
			continue
		}
		if task.State == core.TaskClaimed {
			if s.runner != nil {
				if run, ok := s.runner.Working(ctx, task.ID); ok {
					return core.Ticket{}, &core.Error{Code: core.CodeInvalidState, Message: "task " + task.ID + " is running in run " + run + "; stop it with istari run stop first"}
				}
			}
			if err := s.tasks.Revoke(ctx, actor, task.ID); err != nil {
				return core.Ticket{}, err
			}
		}
	}
	if tk.Hold == "paused" {
		return s.tickets.ClearHold(ctx, actor, ref, "paused")
	}
	return tk, nil
}

// unhold is a human's decision on an exceeded budget (spec section 7.5,
// istari ticket unhold), or on a needs_input hold that no answer lifts,
// because it has no open question (spec section 4.3). With the runner off no
// budget is configured here, so nothing counts as spent.
func (s *Server) unhold(ctx context.Context, actor, ref string, anyway bool) (core.Ticket, error) {
	if err := requireHuman(actor, "a hold is lifted"); err != nil {
		return core.Ticket{}, err
	}
	tk, err := s.tickets.Get(ctx, ref)
	if err != nil {
		return core.Ticket{}, err
	}
	if tk.Hold == "needs_input" {
		return s.unholdUnasked(ctx, actor, ref)
	}
	return s.budgetRunner().LiftBudgetHold(ctx, actor, ref, anyway)
}

// budgetRunner is the runner that lifts budget holds; with the runner off it
// is one without a budget.
func (s *Server) budgetRunner() *runner.Runner {
	if s.runner != nil {
		return s.runner
	}
	return runner.New(s.store, s.tasks, s.tickets, s.spaces, runner.RunnerOptions{})
}

// unholdUnasked clears a needs_input hold that has no open question; while a
// question is open, only answers lift the hold.
func (s *Server) unholdUnasked(ctx context.Context, actor, refText string) (core.Ticket, error) {
	open, tk, err := s.clearUnasked(ctx, actor, refText)
	if len(open) > 0 {
		msg := fmt.Sprintf("ticket %s is on hold for needs_input with %d open question(s): answer them with istari ticket answer or a comment on the ticket: %s", refText, len(open), strings.Join(open, "; "))
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidState, Message: msg}
	}
	return tk, err
}

// clearUnasked clears the ticket's needs_input hold when its journal has no
// open question. Otherwise it changes nothing and returns the open questions.
func (s *Server) clearUnasked(ctx context.Context, actor, refText string) ([]string, core.Ticket, error) {
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return nil, core.Ticket{}, &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return nil, core.Ticket{}, err
	}
	if open := journal.Summarize(entries).OpenQuestions; len(open) > 0 {
		return open, core.Ticket{}, nil
	}
	if handled, err := s.resolveSplit(ctx, refText); handled || err != nil {
		if err != nil {
			return nil, core.Ticket{}, err
		}
		tk, err := s.tickets.Get(ctx, refText)
		return nil, tk, err
	}
	tk, err := s.tickets.ClearHold(ctx, actor, refText, "needs_input")
	return nil, tk, err
}

// answer records a human's answer to an open question of the ticket (spec
// section 4.6, istari ticket answer); the answer to the last one lifts
// needs_input. A rejection (Reject) answers the question "spec approval":
// the plan is not accepted, a replan round starts, and then the hold is
// lifted (spec 4.3).
func (s *Server) answer(ctx context.Context, r TicketAnswerRequest) (core.Ticket, error) {
	if err := requireHuman(r.Actor, "a question is answered"); err != nil {
		return core.Ticket{}, err
	}
	rejected := r.Reject != ""
	switch {
	case rejected && r.Text != "":
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidTicket, Message: "a rejection has its reason, not an answer text"}
	case rejected:
		r.Text = r.Reject
	}
	if strings.TrimSpace(r.Text) == "" {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidTicket, Message: "an answer needs a text"}
	}
	ref, err := tickets.ParseRef(r.Ref)
	if err != nil {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
	}
	if _, err := s.tickets.Get(ctx, r.Ref); err != nil {
		return core.Ticket{}, err
	}
	_, err = s.journal.Answer(ctx, s.tickets, ref, journal.Reply{Status: r.Status, Question: r.Question, Actor: r.Actor, Text: r.Text, Rejected: rejected})
	if errors.Is(err, journal.ErrNoOpenQuestion) {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidState, Message: fmt.Sprintf("ticket %s has no open question: istari ticket unhold lifts a needs_input hold without one", r.Ref)}
	}
	if err != nil {
		return core.Ticket{}, err
	}
	if r.Status == "interim" || r.Status == "proposal" {
		return s.tickets.Get(ctx, r.Ref)
	}
	if s.plans != nil {
		if err := s.plans.ResolveSplit(withoutKey(ctx), ref); err != nil {
			return core.Ticket{}, err
		}
	}
	if rejected {
		return s.replan(ctx, r.Actor, r.Ref)
	}
	return s.tickets.Get(ctx, r.Ref)
}

// replan starts the replan round of a rejected spec change, then lifts the
// hold when no question is open any more: the rejected plan hands out no
// implement task (spec 4.3).
func (s *Server) replan(ctx context.Context, actor, refText string) (core.Ticket, error) {
	if err := s.engine.Replan(ctx, refText, actor); err != nil {
		return core.Ticket{}, err
	}
	open, cleared, err := s.clearUnasked(ctx, actor, refText)
	switch {
	case err != nil:
		return core.Ticket{}, err
	case len(open) > 0:
		return s.tickets.Get(ctx, refText) // another question still holds it
	}
	return cleared, nil
}

// answerAgain answers a repeated ticket.answer. The answer entry is the
// first write, and the key records it; when the hold clear after it failed,
// the ticket keeps needs_input without an open question, and the repeat
// clears the hold. When that clear fails again, the repeat reports it. A hold
// event after the answer is a later decision: the repeat leaves it. After a
// rejection the repeat starts the replan round first, as the first call did,
// so a hold lifted by a repeat never hands out the rejected plan (spec 4.3).
func (s *Server) answerAgain(ctx context.Context, done requestRecord) (any, error) {
	tk, err := s.tickets.Get(ctx, done.Ticket)
	if err != nil {
		return tk, err
	}
	if tk.Hold == "needs_input" {
		if later, err := s.holdChangedSince(ctx, done); err != nil || later {
			return tk, err
		}
	}
	if handled, err := s.resolveSplit(ctx, done.Ticket); handled || err != nil {
		if err != nil {
			return nil, err
		}
		return s.tickets.Get(ctx, done.Ticket)
	}
	if tk.Hold != "needs_input" {
		return tk, nil
	}
	rejected, err := s.lastAnswerRejects(ctx, done.Ticket)
	if err != nil {
		return tk, err
	}
	if rejected {
		return s.replan(ctx, done.Actor, done.Ticket) // the replan may be what failed
	}
	open, cleared, err := s.clearUnasked(ctx, done.Actor, done.Ticket)
	if len(open) > 0 {
		return tk, nil // the answer was not to the last question
	}
	return cleared, err
}

// lastAnswerRejects tells whether the ticket's latest answer entry is the
// rejection of a spec change.
func (s *Server) lastAnswerRejects(ctx context.Context, refText string) (bool, error) {
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == journal.Answer {
			return entries[i].Rejected, nil
		}
	}
	return false, nil
}

// resumeAgain answers a repeated ticket.resume. While the ticket keeps the
// paused hold that the first call did not clear, the repeat resumes again:
// it revokes the claims that are left and clears the hold. A hold event after
// the first call's first write is a later decision: the repeat leaves it,
// and the claims made since.
func (s *Server) resumeAgain(ctx context.Context, done requestRecord) (any, error) {
	tk, err := s.tickets.Get(ctx, done.Ticket)
	if err != nil || tk.Hold != "paused" {
		return tk, err
	}
	if later, err := s.holdChangedSince(ctx, done); err != nil || later {
		return tk, err
	}
	return s.resume(ctx, done.Actor, done.Ticket)
}

// unholdAgain answers a repeated ticket.unhold_budget. While the ticket
// keeps the budget_exceeded hold that the first call did not clear, the
// repeat lifts it again: it unblocks the tasks that are still blocked and
// clears the hold, or reports the step that still fails. When the first
// write was the waiver of --anyway, the repeat checks no budget and writes no
// second waiver. A hold event after the first call's first write is a later
// decision: the repeat leaves it.
func (s *Server) unholdAgain(ctx context.Context, done requestRecord) (any, error) {
	tk, err := s.tickets.Get(ctx, done.Ticket)
	if err != nil || tk.Hold != "budget_exceeded" {
		return tk, err
	}
	if later, err := s.holdChangedSince(ctx, done); err != nil || later {
		return tk, err
	}
	if done.Type == runner.EventBudgetWaived {
		return s.budgetRunner().LiftWaivedBudgetHold(ctx, done.Actor, done.Ticket)
	}
	return s.unhold(ctx, done.Actor, done.Ticket, false)
}

// recoverTickets rebuilds what istari lost with its database from the
// tracker (spec section 4.6, istari recover): the tickets istari worked on,
// with their state, hold and journal, and the pull requests their journals
// name, which are watched again. A rerun completes what an earlier run
// failed to: it restores the journals again and tracks only a pull request
// that the watch does not track yet.
func (s *Server) recoverTickets(ctx context.Context, actor string) (tickets.SyncReport, error) {
	if err := requireHuman(actor, "istari recover is run"); err != nil {
		return tickets.SyncReport{}, err
	}
	if s.syncer == nil {
		return tickets.SyncReport{}, &core.Error{Code: CodeSyncDisabled, Message: "no project has a ticket tracker"}
	}
	jt, ok := s.tracker.(journal.Tracker)
	if !ok {
		return tickets.SyncReport{}, &core.Error{Code: CodeSyncDisabled, Message: "the ticket tracker keeps no journal"}
	}
	j := journal.New(jt, s.store, s.clock)
	report, err := s.syncer.Recover(ctx, func(ctx context.Context, ref tickets.Ref) error {
		if err := j.Restore(ctx, ref); err != nil {
			return err
		}
		entries, err := j.Stored(ctx, ref)
		if err != nil {
			return err
		}
		if delivery := journal.Summarize(entries).Delivery; delivery != nil {
			if _, err := s.tickets.SelectDelivery(ctx, actor, ref.String(), *delivery); err != nil {
				return err
			}
		}
		if s.watch == nil || journal.Summarize(entries).DirectTarget() != "" {
			return nil
		}
		pr, ok := vcs.PullRequestAt(journal.Summarize(entries).PR)
		if !ok {
			return nil // no pull request yet
		}
		switch _, err := s.watch.PullRequestOf(ctx, ref.String()); {
		case err == nil:
			return nil // an earlier recover tracks it
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		return s.watch.Track(ctx, ref.String(), ref.Repo, pr)
	})
	if err != nil || s.plans == nil {
		return report, err
	}
	all, err := s.tickets.List(ctx)
	if err != nil {
		return report, err
	}
	for _, tk := range all {
		ref, err := tickets.ParseRef(tk.Ref)
		if err != nil {
			return report, err
		}
		if err := s.plans.RestoreSplit(withoutKey(ctx), ref); err != nil {
			return report, err
		}
	}
	return report, nil
}

// requireHuman refuses an action of anyone but a human.
func requireHuman(actor, action string) error {
	if !strings.HasPrefix(actor, "human:") {
		return &core.Error{Code: core.CodeHumanOnly, Message: action + " by a human, not " + actor}
	}
	return nil
}
