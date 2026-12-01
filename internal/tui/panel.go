package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// panel draws a panel of spec section 10.0: a rounded border with the
// title on the left and the counter on the right of the top line. The
// border of the focused panel is in the accent color, the others are in
// the border color. The panel is width columns wide and height lines high;
// content lines that do not fit are cut, missing lines are blank.
func (s styles) panel(title, counter string, focused bool, width, height int, content []string) []string {
	border, titleStyle := s.fg(RoleBorder), s.fg(RoleTextDim)
	if focused {
		border, titleStyle = s.fg(RoleAccent), s.fg(RoleAccent).Bold(true)
	}
	inner := max(width-4, 0)
	top := border.Render("╭─") + s.space(1) + titleStyle.Render(title) + s.space(1)
	end := s.space(1) + counter + s.space(1) + border.Render("─╮")
	if counter == "" {
		end = border.Render("╮")
	}
	top += border.Render(strings.Repeat("─", max(width-lipgloss.Width(top)-lipgloss.Width(end), 0))) + end
	out := []string{top}
	for i := range max(height-2, 0) {
		line := ""
		if i < len(content) {
			line = content[i]
		}
		out = append(out, border.Render("│")+s.space(1)+s.fit(line, inner)+s.space(1)+border.Render("│"))
	}
	return append(out, border.Render("╰"+strings.Repeat("─", max(width-2, 0))+"╯"))
}

// fit cuts or pads line to width columns.
func (s styles) fit(line string, width int) string {
	if w := lipgloss.Width(line); w <= width {
		return line + s.space(width-w)
	}
	return s.r.NewStyle().MaxWidth(width).Render(line)
}

// spread puts left at the start and right at the end of width columns.
func (s styles) spread(left, right string, width int) string {
	return left + s.space(width-lipgloss.Width(left)-lipgloss.Width(right)) + right
}
