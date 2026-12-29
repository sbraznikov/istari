package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// EventGateApproved records a merge the pull request's author approved with
// istari gate approve, because GitHub refuses the author's own review (spec
// 4.3); its payload names the approver and the head commit approved.
const EventGateApproved = "gate.approved"

// gateApprovedPayload is the payload of EventGateApproved.
type gateApprovedPayload struct {
	By   string `json:"by"`
	Head string `json:"head"`
}

// gateApproval returns who approved pr at its current head with istari gate
// approve, "" when no approval names that head: a push voids it. GitHub is
// asked for the head only once the ticket has an approval, so a pull request
// that waits for one costs no requests.
func (s *Server) gateApproval(ctx context.Context, pr vcs.Tracked) (string, error) {
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: pr.Ticket, TypePrefix: EventGateApproved}, 0)
	if err != nil || len(events) == 0 {
		return "", err
	}
	_, head, err := s.vcs.Author(ctx, pr.Repo, pr.Number)
	if err != nil {
		return "", err
	}
	for i := len(events) - 1; i >= 0; i-- {
		var p gateApprovedPayload
		if json.Unmarshal(events[i].Payload, &p) == nil && p.Head == head {
			return p.By, nil
		}
	}
	return "", nil
}

// isOpenApproveTask reports whether task is an approve task (role
// github_review) that waits for a human (spec 4.3).
func isOpenApproveTask(task core.Task) bool {
	return task.Role == pipeline.RoleGitHubReview && task.State == core.TaskReady
}

// requireGateTrusted refuses login with not_trusted unless it is a trusted
// member of the ticket's repository (spec 4.5). command names the gate
// command in the refusal, and instead says what to do without a ticket sync.
func (s *Server) requireGateTrusted(ctx context.Context, ref tickets.Ref, login, command, instead string) error {
	if s.syncer == nil {
		return &core.Error{Code: tickets.CodeNotTrusted, Message: fmt.Sprintf("without a ticket sync nobody is trusted to use %s; %s", command, instead)}
	}
	err := s.syncer.RequireTrusted(ctx, ref, login)
	if e, ok := errors.AsType[*core.Error](err); ok {
		e.Message = fmt.Sprintf("only a trusted member uses %s: %s", command, e.Message)
	}
	return err
}

// mergeGate is the approve task of a ticket awaiting approval as a gate
// (spec 4.3), with the ticket and its tracked pull request.
type mergeGate struct {
	ticket core.Ticket
	ref    tickets.Ref
	pr     vcs.Tracked
}

// openMergeGate returns task as a merge gate: open when no GitHub App is
// configured, the ticket awaits approval in a merge mode other than manual
// and no gate approval stands at its pull request's head.
func (s *Server) openMergeGate(ctx context.Context, task core.Task) (g mergeGate, open bool, err error) {
	if isOpenApproveTask(task) {
		tk, err := s.tickets.Get(ctx, task.Ticket)
		if err != nil {
			return mergeGate{}, false, err
		}
		if tk.Delivery.Mode == "direct" {
			ref, err := tickets.ParseRef(tk.Ref)
			if err != nil || tk.State != core.TicketAwaitingApproval || tk.Hold != "" {
				return mergeGate{}, false, err
			}
			by, err := s.directApproval(ctx, tk.Ref)
			return mergeGate{ticket: tk, ref: ref}, by == "" && err == nil, err
		}
	}
	if !isOpenApproveTask(task) || s.githubApp || s.watch == nil {
		return mergeGate{}, false, nil
	}
	if g.ticket, err = s.tickets.Get(ctx, task.Ticket); err != nil || g.ticket.State != core.TicketAwaitingApproval {
		return mergeGate{}, false, err
	}
	if g.ref, err = tickets.ParseRef(task.Ticket); err != nil {
		return mergeGate{}, false, nil
	}
	settings, err := s.engine.SettingsOf(ctx, g.ref.Repo)
	if err != nil || settings.Merge.Mode == pipeline.MergeManual {
		return mergeGate{}, false, err
	}
	g.pr, err = s.watch.PullRequestOf(ctx, task.Ticket)
	if errors.Is(err, store.ErrNotFound) {
		return mergeGate{}, false, nil
	}
	if err != nil {
		return mergeGate{}, false, err
	}
	by, err := s.gateApproval(ctx, g.pr)
	return g, err == nil && by == "", err
}

// approveMerge records actor's approval of the ticket's pull request at its
// current head (spec 4.3): only without a GitHub App, only from a trusted
// member, and only from the pull request's author, whose own review GitHub
// refuses. The next reconcile completes the approve task with it.
func (s *Server) approveMerge(ctx context.Context, actor string, task core.Task) (core.Task, error) {
	ticket, err := s.tickets.Get(ctx, task.Ticket)
	if err != nil {
		return core.Task{}, err
	}
	if ticket.Delivery.Mode == "direct" {
		return s.approveDelivery(ctx, actor, task)
	}
	if s.githubApp {
		return core.Task{}, &core.Error{Code: core.CodeInvalidTask, Message: fmt.Sprintf("%s is approved by a GitHub review from a member listed in CODEOWNERS: with [github_app] the pull request is the App's, so GitHub takes your review (spec 4.3)", task.ID)}
	}
	g, open, err := s.openMergeGate(ctx, task)
	if err != nil {
		return core.Task{}, err
	}
	if !open {
		return core.Task{}, &core.Error{Code: core.CodeInvalidState, Message: fmt.Sprintf("%s is no open gate: its ticket does not await an approval istari gate approve may give, or the pull request's head is approved already; istari gate list shows the open gates", task.ID)}
	}
	login := strings.TrimPrefix(actor, "human:")
	if err := s.requireGateTrusted(ctx, g.ref, login, "istari gate approve", "approve with a GitHub review"); err != nil {
		return core.Task{}, err
	}
	author, head, err := s.vcs.Author(ctx, g.pr.Repo, g.pr.Number)
	if err != nil {
		return core.Task{}, err
	}
	if !strings.EqualFold(author, login) {
		return core.Task{}, &core.Error{Code: core.CodeInvalidTask, Message: fmt.Sprintf("%s opened the pull request, not %s: GitHub takes your review, so approve it there; istari gate approve stands in only for the author, whose own review GitHub refuses (spec 4.3)", author, login)}
	}
	payload, err := json.Marshal(gateApprovedPayload{By: login, Head: head})
	if err != nil {
		return core.Task{}, err
	}
	if _, err := s.store.Append(ctx, store.Event{Type: EventGateApproved, At: s.clock().UTC(), Actor: actor, Project: g.ticket.Project, Ticket: task.Ticket, Payload: payload}); err != nil {
		return core.Task{}, err
	}
	note := fmt.Sprintf("%s approved the merge of pull request #%d at %s with istari gate approve: GitHub refuses the author's own review, and no GitHub App is configured (spec 4.3). A push to the branch voids the approval.", actor, g.pr.Number, head)
	if err := s.journal.Append(ctx, g.ref, journal.Entry{Kind: journal.Note, Actor: actor, Text: note}); err != nil {
		return core.Task{}, err
	}
	return task, nil
}

// rejectMerge returns the ticket of the approve task id for rework at a
// trusted human's istari gate reject (spec 4.3, T9), as a GitHub review
// "Request changes" does: the reason goes to the journal as the human's
// note, the open tasks of the round end, and a review round starts from
// implement.
func (s *Server) rejectMerge(ctx context.Context, actor, id, reason string) (core.Ticket, error) {
	if !strings.HasPrefix(actor, "human:") {
		return core.Ticket{}, &core.Error{Code: core.CodeHumanOnly, Message: "a ticket is returned for rework at the approve gate by a human, not " + actor}
	}
	if strings.TrimSpace(reason) == "" {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidTask, Message: "istari gate reject needs a reason: the next implementer reads it"}
	}
	task, err := s.tasks.Get(ctx, id)
	if err != nil {
		return core.Ticket{}, err
	}
	tk, err := s.tickets.Get(ctx, task.Ticket)
	if err != nil {
		return core.Ticket{}, err
	}
	if !isOpenApproveTask(task) || tk.State != core.TicketAwaitingApproval {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidState, Message: fmt.Sprintf("%s is not the open approve task of a ticket in awaiting_approval: istari gate reject returns only such a ticket for rework", id)}
	}
	ref, err := tickets.ParseRef(task.Ticket)
	if err != nil {
		return core.Ticket{}, &core.Error{Code: core.CodeInvalidTicket, Message: err.Error()}
	}
	if err := s.requireGateTrusted(ctx, ref, strings.TrimPrefix(actor, "human:"), "istari gate reject", "request changes with a GitHub review"); err != nil {
		return core.Ticket{}, err
	}
	// A human grants no round with a rejection: a ticket with no review
	// round left is refused before any change.
	if err := s.engine.ReviewRoundLeft(ctx, tk.Ref); err != nil {
		if e, ok := errors.AsType[*core.Error](err); ok && e.Code == core.CodeLimitReached {
			e.Message += "; istari gate reject grants no review round: approve the pull request or cancel the ticket"
		}
		return core.Ticket{}, err
	}
	if err := s.journal.Append(ctx, ref, rejectNote(actor, reason)); err != nil {
		return core.Ticket{}, err
	}
	return s.returnForRework(ctx, actor, tk.Ref)
}

// rejectNote is the journal note of a human's istari gate reject.
func rejectNote(actor, reason string) journal.Entry {
	return journal.Entry{Kind: journal.Note, Actor: actor, Text: "returned for rework at the approve gate: " + reason}
}

// returnForRework starts the review round of a rejection whose note is
// written, unless an earlier call started it, and fires T9.
func (s *Server) returnForRework(ctx context.Context, actor, ref string) (core.Ticket, error) {
	all, err := s.tasks.List(ctx)
	if err != nil {
		return core.Ticket{}, err
	}
	if slices.ContainsFunc(all, func(t core.Task) bool { return t.Ticket == ref && isOpenApproveTask(t) }) {
		if err := s.engine.RequestChanges(ctx, ref, actor); err != nil {
			return core.Ticket{}, err
		}
	}
	return s.tickets.Fire(ctx, actor, ref, "changes_requested")
}

// rejectAgain answers a repeated gate.reject. The journal note is the first
// write, and the key records it; when the round or T9 after it failed, the
// ticket still awaits approval, and the repeat does what is missing.
func (s *Server) rejectAgain(ctx context.Context, done requestRecord) (any, error) {
	tk, err := s.tickets.Get(ctx, done.Ticket)
	if err != nil || tk.State != core.TicketAwaitingApproval {
		return tk, err
	}
	return s.returnForRework(ctx, done.Actor, done.Ticket)
}
