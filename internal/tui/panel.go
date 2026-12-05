package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// panel draws a panel of spec section 10.0: a rounded border with the
// title on the left and the counter on the right of the top line. The
// border of the focused panel is in the accent color, the others are in
// the border color. The panel is width columns wide and height lines high;
// content lines that do not fit are cut, missing lines are blank. The
// padding of the content lines in fill is on the surface, as the selected
// row.
func (s styles) panel(title, counter string, focused bool, width, height int, content []string, fill fillRange) []string {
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
		ps := fill.pad(s, i)
		out = append(out, border.Render("│")+ps.space(1)+ps.fit(line, inner)+ps.space(1)+border.Render("│"))
	}
	return append(out, border.Render("╰"+strings.Repeat("─", max(width-2, 0))+"╯"))
}

// fillRange are the body lines from..to-1 of a panel that are filled: the
// selected row (spec section 10.0). The zero value fills no line.
type fillRange struct{ from, to int }

// pad is the style of the padding of body line i: the surface for a
// filled line, the screen background for the others.
func (f fillRange) pad(s styles, i int) styles {
	if i >= f.from && i < f.to {
		return s.filled()
	}
	return s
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
