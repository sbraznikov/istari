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

// workEntries omits technical notes from default history (spec section 10.2).
func workEntries(entries []journal.Entry) []journal.Entry {
	var work []journal.Entry
	for _, e := range entries {
		switch e.Kind {
		case journal.Checkpoint, journal.Plan, journal.Review, journal.Question, journal.Answer,
			journal.Decision, journal.CI, journal.Transition, journal.Comment,
			journal.Assumption, journal.Size, journal.FindingReply:
			work = append(work, e)
		}
	}
	return work
}

type historyLayout struct {
	heading int
	entries []fillRange
}

func (m Model) ticketHistory(r TicketRow, w int) ([]string, historyLayout) {
	s := m.st
	dim := s.fg(RoleTextDim)
	var out []string
	var history historyLayout
	heading := func(title string) { out = append(out, "", dim.Bold(true).Render(title)) }
	var latest *journal.CheckpointEntry
	for _, e := range slices.Backward(r.Journal) {
		if e.Kind == journal.Checkpoint && latest == nil {
			latest = e.Checkpoint
		}
	}
	if work := workEntries(r.Journal); len(work) > 0 {
		heading("WORK HISTORY · UTC")
		history.heading = len(out) - 1
		for _, block := range m.timelineBlocks(work, w) {
			start := len(out)
			out = append(out, block...)
			history.entries = append(history.entries, fillRange{start, len(out)})
		}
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
	return out, history
}
