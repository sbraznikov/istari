package tui

import (
	"fmt"
	"slices"
)

// boardBody groups tickets by state. Holds do not change their column
// (spec sections 4.1 and 10.1).
func (m Model) boardBody(height int) []string {
	needs := m.needsYou()
	columns := []struct{ name, state string }{
		{"Backlog", "new"}, {"Ready", "ready"}, {"Planning", "planning"},
		{"Implementation", "in_progress"}, {"Review", "in_review"},
		{"Delivery", "awaiting_approval"}, {"Done", "done"},
	}
	if m.history {
		columns = append(columns, struct{ name, state string }{"Canceled", "canceled"})
	}
	var out []string
	seen := map[string]bool{}
	for _, column := range columns {
		var rows []TicketRow
		for _, row := range m.status().Tickets {
			if m.needsOnly && !needs[row.Ref] {
				continue
			}
			if row.State == "done" && !m.history && !row.Completed.IsZero() && row.Completed.UTC().Format("2006-01-02") != m.now().UTC().Format("2006-01-02") {
				continue
			}
			if row.State == column.state && !seen[row.Ref] && m.matches(row) {
				rows = append(rows, row)
				seen[row.Ref] = true
			}
		}
		slices.SortFunc(rows, m.compare)
		collapsed := column.state == "new" && !m.backlogOpen || column.state == "done" && !m.doneOpen && !m.history
		collapsed = collapsed && !m.needsOnly
		mark := "− "
		if collapsed {
			mark = "+ "
		}
		out = append(out, m.st.fg(RoleAccent).Bold(true).Render(fmt.Sprintf("%s%s (%d)", mark, column.name, len(rows))))
		if collapsed {
			continue
		}
		for _, row := range rows {
			line := fmt.Sprintf("  %s %s %s · %s", ticketRef(row.Ref), row.priority(), row.Title, age(row.Age))
			out = append(out, m.st.fg(RoleText).Render(pad(line, max(m.opts.Width-2, 1))))
			if len(row.Children) > 0 {
				out = append(out, fmt.Sprintf("  %d/%d children done", row.CompletedChildren, len(row.Children)))
			}
			if row.Hold != "" {
				out = append(out, m.st.fg(RoleWarn).Render("  ◐ "+row.Hold))
			}
			for _, item := range m.status().Waiting {
				if item.Ticket == row.Ref && actionable(item) {
					label := item.Text
					if item.Kind == WaitingPullRequest {
						label = "Approval"
					}
					out = append(out, m.st.fg(RoleWarn).Render("  ? "+label+" · "+age(item.Age)))
				}
			}
		}
	}
	return out[:min(len(out), max(height, 0))]
}

// needsYou counts tickets, not the questions on each ticket (spec 10.3).
func (m Model) needsYou() map[string]bool {
	out := map[string]bool{}
	for _, item := range m.status().Waiting {
		if actionable(item) {
			out[item.Ticket] = true
		}
	}
	return out
}

func actionable(item WaitingItem) bool {
	if item.Kind == WaitingHold && (item.Hold == "paused" || item.Hold == "waiting_dependency") {
		return false
	}
	return item.Kind != WaitingPullRequest || item.Gate != ""
}
