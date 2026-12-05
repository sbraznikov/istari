package cli

import (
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
// awaiting_approval and the holds that a human lifts. A needs_input hold
// with an open question shows as its questions: the last answer lifts it.
func (tr topRows) waiting(st *tui.Status, tickets []api.TicketView) error {
	var questions, prs, holds []tui.WaitingItem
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
		if tk.State == core.TicketAwaitingApproval {
			prs = append(prs, tui.WaitingItem{
				Kind: tui.WaitingPullRequest, Ticket: tk.Ref, Title: tk.Title, Gate: tr.approve[tk.Ref],
				PR: j.WorkState.PR, Refusal: autoMergeRefusal(tk, j.Entries), Age: tr.now.Sub(inStateSince(tk.Ticket, j.Entries)),
			})
		}
		if core.HumanHold(tk.Hold) && (tk.Hold != "needs_input" || len(asked) == 0) {
			holds = append(holds, tui.WaitingItem{Kind: tui.WaitingHold, Ticket: tk.Ref, Title: tk.Title, Hold: tk.Hold, Age: tr.now.Sub(tk.Updated)})
		}
	}
	st.Waiting = append(append(questions, prs...), holds...)
	return nil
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
