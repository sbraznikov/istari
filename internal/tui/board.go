package tui

import (
	"fmt"
	"slices"
)

// boardBody groups tickets by state. Holds do not change their column
// (spec sections 4.1 and 10.1).
func (m Model) boardBody(height int) []string {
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
		}
	}
	return out[:min(len(out), max(height, 0))]
}
