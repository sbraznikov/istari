package tui

import (
	"github.com/charmbracelet/lipgloss"
)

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
