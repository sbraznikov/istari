package tui

import (
	"io"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// Profile is the color support of the terminal (spec section 10.5).
type Profile int

// The color profiles. ProfileTrueColor is the zero value: theme colors as
// they are.
const (
	ProfileTrueColor Profile = iota
	// Profile256 maps the theme colors to the nearest of 256 colors.
	Profile256
	// Profile16 maps the theme colors to the nearest of 16 colors.
	Profile16
	// ProfileNoColor has no colors; bold, dimming and signs remain
	// (NO_COLOR, spec section 10.5).
	ProfileNoColor
)

// styles makes the lipgloss styles of a theme. Components ask it for a
// role; they never name a color (spec section 10.5).
type styles struct {
	r       *lipgloss.Renderer
	th      Theme
	noColor bool
	// fill reports whether text is on the surface instead of the screen
	// background: the fill of a selected row (spec section 10.0).
	fill bool
}

// filled returns s with text on the surface: the fill of a selected row.
func (s styles) filled() styles {
	s.fill = true
	return s
}

func newStyles(th Theme, p Profile) styles {
	r := lipgloss.NewRenderer(io.Discard)
	switch p {
	case Profile256:
		r.SetColorProfile(termenv.ANSI256)
	case Profile16:
		r.SetColorProfile(termenv.ANSI)
	case ProfileNoColor:
		// termenv's Ascii profile drops bold and faint too, so use ANSI
		// and set no colors.
		r.SetColorProfile(termenv.ANSI)
	default:
		r.SetColorProfile(termenv.TrueColor)
	}
	return styles{r: r, th: th, noColor: p == ProfileNoColor}
}

// color returns the color of a role, or no color without colors or for
// the color default: then the terminal shows its own color.
func (s styles) color(role Role) lipgloss.TerminalColor {
	if s.noColor || s.th.Colors[role] == ColorDefault {
		return lipgloss.NoColor{}
	}
	return lipgloss.Color(string(s.th.Colors[role]))
}

// fg is text in the color of role on the screen background, or on the
// surface when s is filled. Without colors, text_dim is dimmed instead.
func (s styles) fg(role Role) lipgloss.Style {
	if s.fill {
		return s.on(role, RoleSurface)
	}
	return s.on(role, RoleBg)
}

// on is text in the color of role on a background of the role bg: RoleBg
// for the screen, RoleSurface for the selected row (spec section 10.0).
// Without colors, text_dim is dimmed instead.
func (s styles) on(role, bg Role) lipgloss.Style {
	st := s.r.NewStyle().Foreground(s.color(role)).Background(s.color(bg))
	if s.noColor && role == RoleTextDim {
		st = st.Faint(true)
	}
	return st
}

// chip is text in the color fg on a background of the role bg, padded by a
// space on each side. Without colors, the chip is in reverse video.
func (s styles) chip(fg, bg Role, text string) string {
	st := s.r.NewStyle().Foreground(s.color(fg)).Background(s.color(bg)).Padding(0, 1)
	if s.noColor {
		st = st.Reverse(true)
	}
	return st.Render(text)
}

// space is n columns of screen background.
func (s styles) space(n int) string {
	return s.fg(RoleText).Render(strings.Repeat(" ", max(n, 0)))
}
