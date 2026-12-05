package tui

import (
	"strings"
)

// markdown breaks text into lines of at most w columns, as wrap does, and
// highlights the Markdown signs with color roles (spec sections 10.3,
// 10.5): code in backticks is info, the other text is text. The signs
// stay, so the characters of each line are those of wrap.
func (s styles) markdown(text string, w int) []string {
	var out []string
	for _, src := range strings.Split(text, "\n") {
		md := mdLine{ticks: strings.Count(src, "`")}
		for _, wl := range wrap(src, w) {
			out = append(out, md.render(s, wl))
		}
	}
	return out
}

// mdLine is the state of a source line that goes on from one of its
// wrapped lines to the next.
type mdLine struct {
	// ticks is the number of backticks in the source line, seen the
	// backticks before the current one.
	ticks, seen int
	// code reports whether a backtick span is open.
	code bool
}

// render highlights wl, the next wrapped line of the source line.
func (md *mdLine) render(s styles, wl string) string {
	var b strings.Builder
	run, role := "", RoleText
	put := func(r Role, text string) {
		if r != role && run != "" {
			b.WriteString(s.fg(role).Render(run))
			run = ""
		}
		run, role = run+text, r
	}
	for _, c := range wl {
		r := RoleText
		if c == '`' {
			// A backtick opens a span when a backtick after it on the
			// source line closes it; the last of an odd number stays text.
			if md.code || md.seen+1 < md.ticks {
				r = RoleInfo
				md.code = !md.code
			}
			md.seen++
		} else if md.code {
			r = RoleInfo
		}
		put(r, string(c))
	}
	if run != "" {
		b.WriteString(s.fg(role).Render(run))
	}
	return b.String()
}
