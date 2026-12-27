package tui

import (
	"strings"
)

// markdown breaks text into lines of at most w columns, as wrap does, and
// highlights the Markdown signs with color roles (spec sections 10.3,
// 10.5): code in backticks is info, a heading line is bold, a list sign
// and a quote sign are text_dim, a table separator is border, the other
// text is text. The signs stay,
// so the characters of each line are those of wrap.
func (s styles) markdown(text string, w int) []string {
	var out []string
	for _, src := range strings.Split(text, "\n") {
		md := newMDLine(src)
		for _, wl := range wrap(src, w) {
			out = append(out, md.render(s, wl))
		}
	}
	return out
}

// mdLine is the state of a source line that goes on from one of its
// wrapped lines to the next.
type mdLine struct {
	// ticks is the number of backticks in the source line; seen is the
	// number of backticks before the current rune.
	ticks, seen int
	// code reports whether a backtick span is open.
	code bool
	// heading reports whether the source line is a heading: all its
	// wrapped lines are bold.
	heading bool
	// sign is the number of runes at the start of the next wrapped line
	// that are a list sign or a quote sign: the signs are ASCII, so their
	// byte length is their rune count. Only the first wrapped line has a
	// sign.
	sign int
	// table reports whether the source line is a table line: each "|"
	// outside a backtick span is border.
	table bool
}

// newMDLine is the state of the source line src before its first wrapped
// line. The first word of src tells a heading, a list sign, a quote sign
// or a table line.
func newMDLine(src string) mdLine {
	md := mdLine{ticks: strings.Count(src, "`")}
	words := strings.Fields(src)
	if len(words) == 0 {
		return md
	}
	first := words[0]
	switch {
	case strings.HasPrefix(first, "#"):
		md.heading = true
	case first == "-" || first == "*" || isNumberSign(first):
		md.sign = len(first)
	case strings.HasPrefix(first, ">"):
		md.sign = len(first) - len(strings.TrimLeft(first, ">"))
	case strings.HasPrefix(first, "|"):
		md.table = true
	}
	return md
}

// isNumberSign reports whether word is the sign of a numbered list item:
// digits followed by a dot, as "1.".
func isNumberSign(word string) bool {
	digits := strings.TrimSuffix(word, ".")
	return len(digits) > 0 && len(digits) < len(word) && strings.Trim(digits, "0123456789") == ""
}

// render highlights wl, the next wrapped line of the source line.
func (md *mdLine) render(s styles, wl string) string {
	var b strings.Builder
	run, role := "", RoleText
	flush := func() {
		if run != "" {
			b.WriteString(s.fg(role).Bold(md.heading).Render(run))
			run = ""
		}
	}
	for i, c := range []rune(wl) {
		r := RoleText
		switch {
		case i < md.sign:
			r = RoleTextDim
		case c == '`':
			// A backtick opens a span when a backtick after it on the
			// source line closes it; the last of an odd number stays text.
			if md.code || md.seen+1 < md.ticks {
				r = RoleInfo
				md.code = !md.code
			}
			md.seen++
		case md.code:
			r = RoleInfo
		case md.table && c == '|':
			r = RoleBorder
		}
		if r != role {
			flush()
			role = r
		}
		run += string(c)
	}
	flush()
	md.sign = 0
	return b.String()
}

// description formats ticket content separately because decision text must
// retain its Markdown signs (spec sections 10.2 and 10.3).
func (s styles) description(text string, width int) []string {
	var out []string
	code := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "```") {
			code = !code
			continue
		}
		if code {
			for _, part := range wrap(line, width) {
				out = append(out, s.fg(RoleInfo).Render(part))
			}
			continue
		}
		if sign, title, ok := strings.Cut(line, " "); ok && len(sign) > 0 && len(sign) <= 6 && strings.Trim(sign, "#") == "" {
			for _, part := range wrap(title, width) {
				out = append(out, s.fg(RoleAccent).Bold(true).Render(part))
			}
			continue
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = line[2:]
			switch {
			case strings.HasPrefix(line, "[ ] "):
				line = "☐ " + line[4:]
			case strings.HasPrefix(line, "[x] "), strings.HasPrefix(line, "[X] "):
				line = "☑ " + line[4:]
			default:
				line = "• " + line
			}
		}
		out = append(out, s.markdown(line, width)...)
	}
	return out
}
