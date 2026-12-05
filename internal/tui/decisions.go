package tui

import (
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// WaitingKind is the group of an item that waits for a human (spec
// section 10.3).
type WaitingKind int

// The groups of the Decisions screen, in the order of the screen.
const (
	// WaitingQuestion is an open question of a ticket's journal; the
	// spec approval is one too.
	WaitingQuestion WaitingKind = iota
	// WaitingPullRequest is a pull request in awaiting_approval.
	WaitingPullRequest
	// WaitingHold is a hold that a human lifts.
	WaitingHold
)

// WaitingItem is an item that waits for a human: a question, a pull
// request or a hold (spec section 10.3).
type WaitingItem struct {
	Kind WaitingKind
	// Ticket is the ref of the item's ticket, Title its title.
	Ticket, Title string
	// Question is the id of a question; Spec reports whether it asks for
	// the spec approval. Text is the text of the question.
	Question string
	Spec     bool
	Text     string
	// Gate is the id of the approve task of a pull request, PR its URL and
	// Refusal the reason auto-merge did not merge it ("": not known).
	Gate, PR, Refusal string
	// Hold is the hold reason of a hold.
	Hold string
	// Age is how long the item waits.
	Age time.Duration
}

// waitingGroups are the titles and the sign colors of the groups.
var waitingGroups = [...]struct {
	title string
	role  Role
}{
	WaitingQuestion:    {"QUESTIONS", RoleWarn},
	WaitingPullRequest: {"PULL REQUESTS", RoleNote},
	WaitingHold:        {"HOLDS", RoleErr},
}

// decisionsLeft is the width of the Waiting for you panel in a terminal
// w columns wide.
func decisionsLeft(w int) int { return (w - 6) * 34 / 100 }

// decisionsScreen is the body of the Decisions tab, h lines high: the
// items that wait for a human on the left (spec section 10.3).
func (m Model) decisionsScreen(h int) []string {
	w := m.opts.Width
	left := m.waitingPanel(decisionsLeft(w), h)
	out := make([]string, h)
	for i := range h {
		line := m.st.space(2) + left[i]
		out[i] = line + m.st.space(w-lipgloss.Width(line))
	}
	return out
}

// waitingPanel is the Waiting for you panel: the groups with their count,
// each item on two lines.
func (m Model) waitingPanel(w, h int) []string {
	s := m.st
	inner := w - 4
	items := m.status().Waiting
	var body []string
	for kind, g := range waitingGroups {
		var group []WaitingItem
		for _, it := range items {
			if it.Kind == WaitingKind(kind) {
				group = append(group, it)
			}
		}
		if len(group) == 0 {
			continue
		}
		if len(body) > 0 {
			body = append(body, "")
		}
		head := s.fg(g.role).Render("◆") + s.space(1) + s.fg(RoleTextDim).Bold(true).Render(g.title)
		body = append(body, s.spread(head, s.fg(RoleTextDim).Bold(true).Render(strconv.Itoa(len(group))), inner))
		for _, it := range group {
			body = append(body, m.waitingLines(it, inner)...)
		}
	}
	return m.panel("Waiting for you", strconv.Itoa(len(items))+" items", body, w, h, true)
}

// waitingLines are the two lines of an item: the ticket, its mark and its
// age, then what it is about.
func (m Model) waitingLines(it WaitingItem, w int) []string {
	s := m.st
	dim := s.fg(RoleTextDim)
	first := s.fg(RoleAccent).Render(ticketRef(it.Ticket))
	second := it.Title
	switch it.Kind {
	case WaitingQuestion:
		if it.Spec {
			first += s.space(1) + s.fg(RoleWarn).Render("spec")
		} else {
			second, _, _ = strings.Cut(it.Text, "\n")
		}
	case WaitingPullRequest:
		first += s.space(1) + dim.Render("PR #"+path.Base(it.PR))
	case WaitingHold:
		second = it.Hold
	}
	return []string{
		s.spread(first, dim.Render(age(it.Age)), w),
		fit(w, seg{s.fg(RoleText), second}),
	}
}
