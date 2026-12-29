package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tui"
)

// autoRefusedAt begins the journal note on a pull request that auto mode
// leaves to a human (spec section 4.8): "auto-merge refused at <head>:
// <reasons>. The pull request waits …".
const autoRefusedAt = "auto-merge refused at "

// waiting gives st the items of its project that wait for a human (spec
// section 10.3): the open questions of the journals, the pull requests in
// awaiting_approval with an open approve task and the holds that a human
// lifts. A pull request whose approval is done waits for the merge, not for
// a human. A needs_input hold
// with an open question shows as its questions: the last answer lifts it.
func (tr topRows) waiting(st *tui.Status, tickets []api.TicketView) error {
	var questions, prs, direct, holds []tui.WaitingItem
	for _, tk := range tickets {
		if tk.Project != st.Project || tk.State.Finished() {
			continue
		}
		j, err := tr.journal(tk.Ref)
		if err != nil {
			return err
		}
		asked := openQuestions(j.Entries)
		for _, q := range asked {
			questions = append(questions, tui.WaitingItem{
				Kind: tui.WaitingQuestion, Ticket: tk.Ref, Title: tk.Title, Question: q.ID,
				Spec: strings.HasPrefix(q.Text, journal.SpecApproval), Text: q.Text, Age: tr.now.Sub(q.At),
			})
		}
		if tk.State == core.TicketAwaitingApproval && tr.approve[tk.Ref] != "" {
			if tk.Delivery.Mode == "direct" {
				if tk.Hold == "" {
					direct = append(direct, tui.WaitingItem{Kind: tui.WaitingDirect, Ticket: tk.Ref, Title: tk.Title, Gate: tr.approve[tk.Ref], DirectTarget: tk.Delivery.TargetBranch, Evidence: strings.Join(j.WorkState.DirectStatus(), "\n"), Age: tr.now.Sub(inStateSince(tk.Ticket, j.Entries))})
				}
			} else {
				prs = append(prs, tui.WaitingItem{
					Kind: tui.WaitingPullRequest, Ticket: tk.Ref, Title: tk.Title, Gate: tr.approve[tk.Ref],
					PR: j.WorkState.PR, Refusal: autoMergeRefusal(tk, j.Entries), Age: tr.now.Sub(inStateSince(tk.Ticket, j.Entries)),
				})
			}
		}
		if tk.Hold != "paused" && core.HumanHold(tk.Hold) && (tk.Hold != "needs_input" || len(asked) == 0) {
			holds = append(holds, tui.WaitingItem{Kind: tui.WaitingHold, Ticket: tk.Ref, Title: tk.Title, Hold: tk.Hold, Age: tr.now.Sub(tk.Updated)})
		}
	}
	st.Waiting = append(append(append(questions, prs...), direct...), holds...)
	// o opens the ticket and g the pull request on each item (spec 10.4).
	for i := range st.Waiting {
		it := &st.Waiting[i]
		it.URL = tr.byRef[it.Ticket].URL
		if it.PR == "" && tr.byRef[it.Ticket].Delivery.Mode != "direct" {
			it.PR = tr.journals[it.Ticket].WorkState.PR
		}
	}
	return nil
}

// specApproved is the answer that approves a spec change from the
// Decisions screen: an answer without --reject approves (spec 4.3).
const specApproved = "Approved on the Decisions screen of istari top."

// decider does the decisions of the Decisions screen (spec section 10.3).
// Each is the API call of its CLI command, as the actor of the CLI.
type decider struct {
	c     *client
	actor func(ctx context.Context) (string, error)
}

// decide does d. The API's refusal comes back as the error.
func (dc decider) decide(ctx context.Context, d tui.Decision) error {
	actor, err := dc.actor(ctx)
	if err != nil {
		return err
	}
	it := d.Item
	var ticket core.Ticket
	switch {
	case d.Action == tui.DecisionAnswer:
		return dc.c.call(ctx, "ticket.answer", "", api.TicketAnswerRequest{Actor: actor, Ref: it.Ticket, Question: it.Question, Text: d.Text}, &ticket)
	case d.Action == tui.DecisionApprove && it.Kind == tui.WaitingQuestion:
		return dc.c.call(ctx, "ticket.answer", "", api.TicketAnswerRequest{Actor: actor, Ref: it.Ticket, Question: it.Question, Text: specApproved}, &ticket)
	case d.Action == tui.DecisionReject && it.Kind == tui.WaitingQuestion:
		return dc.c.call(ctx, "ticket.answer", "", api.TicketAnswerRequest{Actor: actor, Ref: it.Ticket, Question: it.Question, Reject: d.Text}, &ticket)
	case d.Action == tui.DecisionApprove:
		return dc.c.call(ctx, "gate.approve", "", api.TaskActRequest{Actor: actor, ID: it.Gate}, &core.Task{})
	case d.Action == tui.DecisionReject:
		return dc.c.call(ctx, "gate.reject", "", api.GateRejectRequest{Actor: actor, ID: it.Gate, Reason: d.Text}, &ticket)
	case d.Action == tui.DecisionUnhold, d.Action == tui.DecisionUnholdAnyway:
		req := api.TicketUnholdBudgetRequest{Actor: actor, Ref: it.Ticket, Anyway: d.Action == tui.DecisionUnholdAnyway}
		return dc.c.call(ctx, "ticket.unhold_budget", "", req, &ticket)
	case d.Action == tui.DecisionRaiseSize:
		return dc.c.call(ctx, "ticket.size", "", api.TicketSizeRequest{Actor: actor, Ref: it.Ticket, Size: d.Text}, &ticket)
	case d.Action == tui.DecisionRetry:
		_, _, err := retryTicket(ctx, dc.c, actor, it.Ticket, retryReason, "")
		return err
	case d.Action == tui.DecisionResume:
		return dc.c.call(ctx, "ticket.resume", "", api.TicketResumeRequest{Actor: actor, Ref: it.Ticket}, &ticket)
	case d.Action == tui.DecisionStop:
		return dc.c.call(ctx, "run.stop", "", api.RunActRequest{Actor: actor, ID: d.Run}, &api.OK{})
	case d.Action == tui.DecisionPause:
		return dc.c.call(ctx, "ticket.hold", "", api.TicketHoldRequest{Actor: actor, Ref: it.Ticket, Reason: "paused"}, &ticket)
	case d.Action == tui.DecisionCancel:
		return dc.c.call(ctx, "ticket.fire", "", api.TicketFireRequest{Actor: actor, Ref: it.Ticket, Trigger: "cancel"}, &ticket)
	}
	return fmt.Errorf("decide: unknown action %d", d.Action)
}

// openQuestions are the questions of the entries without an answer, oldest
// first.
func openQuestions(entries []journal.Entry) []journal.Entry {
	answered := map[string]bool{}
	for _, e := range entries {
		if e.Kind == journal.Answer {
			answered[e.ID] = true
		}
	}
	var open []journal.Entry
	for _, e := range entries {
		if e.Kind == journal.Question && !answered[e.ID] {
			answered[e.ID] = true // a question asked twice is one item
			open = append(open, e)
		}
	}
	return open
}

// autoMergeRefusal is why auto mode left the pull request of tk to a
// human: the reasons of the last journal note on it, else what the ticket
// waits for ("approval: GitHub review").
func autoMergeRefusal(tk api.TicketView, entries []journal.Entry) string {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Kind != journal.Note || !strings.HasPrefix(e.Text, autoRefusedAt) {
			continue
		}
		_, reasons, _ := strings.Cut(e.Text, ": ")
		reasons, _, _ = strings.Cut(reasons, ". The pull request waits")
		return reasons
	}
	return strings.TrimPrefix(tk.Waiting, "approval: ")
}
