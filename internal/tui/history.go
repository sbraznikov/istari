package tui

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func stageTitle(state string) string {
	switch state {
	case "planning":
		return "Planning"
	case "in_progress":
		return "Implementation"
	case "in_review":
		return "Review"
	case "awaiting_approval":
		return "Delivery"
	case "done":
		return "Done"
	case "canceled":
		return "Canceled"
	}
	return state
}

// outcome selects recorded results for the default history. The journal
// retains technical notes and transitions separately (spec section 10.2).
func outcome(e journal.Entry) (string, Role) {
	switch {
	case e.Kind == journal.Checkpoint && e.Checkpoint != nil:
		if e.Checkpoint.Red {
			return "✗ " + e.Checkpoint.Done, RoleErr
		}
		return "✓ " + e.Checkpoint.Done, RoleOK
	case e.Kind == journal.Plan && e.Plan != nil:
		return "Plan · " + e.Plan.Summary, RoleReview
	case e.Kind == journal.Review && e.Review != nil:
		result := "Review · " + e.Review.Verdict
		if e.Review.Summary != "" {
			result += " · " + e.Review.Summary
		}
		return result, RoleReview
	case e.Kind == journal.Answer:
		if e.Rejected {
			return "Rejected · " + e.Text, RoleWarn
		}
		return "Answer · " + e.Text, RoleInfo
	case e.Kind == journal.Decision && e.Decision != nil && e.Decision.Chosen != "":
		return e.Decision.Problem + " · " + choice(*e.Decision), RoleInfo
	case e.Kind == journal.CI && e.CI != nil:
		return "✗ CI · " + e.CI.Check, RoleErr
	case e.Kind == journal.Transition && e.Transition != nil && e.Transition.From != e.Transition.To:
		switch e.Transition.To {
		case "planning":
			return "Planning started", RoleInfo
		case "in_progress":
			return "Implementation started", RoleInfo
		case "in_review":
			return "Review started", RoleReview
		case "done":
			return "✓ Ticket completed", RoleOK
		case "canceled":
			return "Ticket canceled", RoleWarn
		}
	}
	return "", RoleText
}

func (m Model) ticketHistory(r TicketRow, w int) []string {
	s := m.st
	dim := s.fg(RoleTextDim)
	var out []string
	heading := func(title string) { out = append(out, "", dim.Bold(true).Render(title)) }
	var latest *journal.CheckpointEntry
	const recentLimit = 8
	count := 0
	previous := ""
	questions := map[string]string{}
	for _, e := range r.Journal {
		if e.Kind == journal.Question && e.ID != "" {
			questions[e.ID] = e.Text
		}
	}
	for _, e := range slices.Backward(r.Journal) {
		if e.Kind == journal.Checkpoint && latest == nil {
			latest = e.Checkpoint
		}
		value, role := outcome(e)
		if count >= recentLimit && latest != nil {
			break
		}
		if count >= recentLimit || value == "" {
			continue
		}
		if e.Kind == journal.Answer && questions[e.ID] != "" {
			value = cardSummary(questions[e.ID], max(1, w/2)) + " · " + value
		}
		if value == previous {
			continue
		}
		previous = value
		if count == 0 {
			heading("HISTORY · UTC")
		}
		count++
		stamp := ""
		if !e.At.IsZero() {
			stamp = e.At.UTC().Format("02 Jan 15:04  ")
		}
		summary := cardSummary(strings.Join(strings.Fields(value), " "), max(1, min(180, 2*(w-len(stamp)))))
		out = append(out, m.wrapSegments(w, seg{dim, stamp}, seg{s.fg(role), summary})...)
	}
	if latest != nil && len(latest.Checks) > 0 {
		heading("CHECKS · LAST CHECKPOINT")
		var checks []string
		for _, name := range slices.Sorted(maps.Keys(latest.Checks)) {
			switch result := latest.Checks[name]; result {
			case "green":
				checks = append(checks, s.fg(RoleOK).Render("✓ "+name))
			case "red":
				checks = append(checks, s.fg(RoleErr).Render("✗ "+name))
			default:
				checks = append(checks, dim.Render(name+" "+result))
			}
		}
		out = append(out, strings.Split(s.r.NewStyle().Width(max(1, w)).Render(strings.Join(checks, "   ")), "\n")...)
	}
	if len(r.Children) > 0 {
		heading(fmt.Sprintf("CHILDREN · %d/%d done", r.CompletedChildren, len(r.Children)))
		children := map[string]TicketRow{}
		for _, p := range m.opts.Projects {
			for _, child := range p.Tickets {
				children[child.Ref] = child
			}
		}
		for _, ref := range r.Children {
			child := children[ref]
			out = append(out, m.wrapSegments(w, seg{s.fg(RoleAccent), ticketRef(ref)}, seg{dim, "  " + stageTitle(child.State)}, seg{s.fg(RoleText), "  " + child.Title})...)
		}
	}
	return out
}
