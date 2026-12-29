package tui

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/core"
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
	WaitingDirect
	// WaitingHold is a hold that a human lifts.
	WaitingHold
)

// WaitingItem is an item that waits for a human: a question, a pull
// request or a hold (spec section 10.3).
type WaitingItem struct {
	Kind WaitingKind
	// Ticket is the ref of the item's ticket, Title its title and URL the
	// ticket in the tracker ("": not known).
	Ticket, Title, URL string
	// Question is the id of a question; Spec reports whether it asks for
	// the spec approval. Text is the text of the question.
	Question string
	Spec     bool
	Text     string
	// Gate is the id of the approve task of a pull request, PR its URL and
	// Refusal the reason auto-merge did not merge it ("": not known).
	Gate, PR, Refusal string
	DirectTarget      string
	Evidence          string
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
	WaitingDirect:      {"DIRECT APPROVALS", RoleNote},
	WaitingHold:        {"HOLDS", RoleErr},
}

// decisionsLeft is the width of the Waiting for you panel in a terminal
// w columns wide.
func decisionsLeft(w int) int { return (w - 6) * 34 / 100 }

// decisionsScreen is the body of the Decisions tab, h lines high: the
// items that wait for a human on the left, the selected one on the right
// (spec section 10.3).
func (m Model) decisionsScreen(h int) []string {
	w := m.opts.Width
	items := m.waiting()
	sel := m.selectedItem(items)
	right := func(w int) []string {
		if sel < 0 {
			return m.panel("", "", nil, w, h, false, fillRange{})
		}
		return m.itemPanel(items[sel], w, h)
	}
	var columns [][]string
	switch {
	case w >= narrowWidth:
		left := decisionsLeft(w)
		columns = [][]string{m.waitingPanel(items, sel, left, h), right(w - left - 6)}
	case m.fullPreview:
		columns = [][]string{right(w - 4)}
	default:
		columns = [][]string{m.waitingPanel(items, sel, w-4, h)}
	}
	out := make([]string, h)
	for i := range h {
		line := ""
		for _, c := range columns {
			line += m.st.space(2) + c[i]
		}
		out[i] = line + m.st.space(w-lipgloss.Width(line))
	}
	return out
}

// waiting are the items of the selected project in the order of the
// screen: by group, in the order of Status.Waiting within a group.
func (m Model) waiting() []WaitingItem {
	items := slices.Clone(m.status().Waiting)
	slices.SortStableFunc(items, func(a, b WaitingItem) int { return cmp.Compare(a.Kind, b.Kind) })
	return items
}

// selectedItem is the index of the selected item, or -1 without items.
func (m Model) selectedItem(items []WaitingItem) int {
	if len(items) == 0 {
		return -1
	}
	return min(m.item, len(items)-1)
}

// waitingPanel is the Waiting for you panel: the groups with their count,
// each item on two lines; the selected item sel is filled.
func (m Model) waitingPanel(items []WaitingItem, sel, w, h int) []string {
	s := m.st
	inner := w - 4
	var body []string
	// selEnd is the line after the selected item.
	selEnd := 0
	for i, it := range items {
		if i == 0 || it.Kind != items[i-1].Kind {
			if i > 0 {
				body = append(body, "")
			}
			n := 0
			for _, other := range items {
				if other.Kind == it.Kind {
					n++
				}
			}
			g := waitingGroups[it.Kind]
			head := s.fg(g.role).Render("◆") + s.space(1) + s.fg(RoleTextDim).Bold(true).Render(g.title)
			body = append(body, s.spread(head, s.fg(RoleTextDim).Bold(true).Render(strconv.Itoa(n)), inner))
		}
		body = append(body, m.waitingLines(it, inner, i == sel)...)
		if i == sel {
			selEnd = len(body)
		}
	}
	// The panel scrolls so that the selected item stays in it.
	from := max(selEnd-(h-2), 0)
	body = body[from:]
	fill := fillRange{}
	if sel >= 0 {
		fill = fillRange{selEnd - 2 - from, selEnd - from}
	}
	return m.panel("Waiting for you", strconv.Itoa(len(items))+" items", body, w, h, true, fill)
}

// waitingLines are the two lines of an item: the ticket, its mark and its
// age, then its ticket title. The lines of the selected item are filled.
func (m Model) waitingLines(it WaitingItem, w int, selected bool) []string {
	s := m.st
	if selected {
		s = s.filled()
	}
	dim := s.fg(RoleTextDim)
	// Only the selected item has its second line in the text color
	// (docs/tui/decisions.png).
	secondRole := RoleTextDim
	if selected {
		secondRole = RoleText
	}
	first := s.fg(RoleAccent).Bold(selected).Render(ticketRef(it.Ticket))
	second := it.Title
	switch it.Kind {
	case WaitingQuestion:
		if it.Spec {
			first += s.space(1) + s.fg(RoleWarn).Render("spec")
		}
	case WaitingDirect:
		first += s.space(1) + s.fg(RoleNote).Render("direct "+it.DirectTarget)
	case WaitingPullRequest:
		if it.PR != "" {
			first += s.space(1) + dim.Render(prName(it))
		}
	}
	return []string{
		s.spread(first, dim.Render(age(it.Age)), w),
		s.fit(fit(w, seg{s.fg(secondRole), second}), w),
	}
}

// DecisionAction is what the operator does with an item of the Decisions
// screen (spec section 10.3). Each is the API call of a CLI command.
type DecisionAction int

// The actions of the Decisions screen.
const (
	// DecisionAnswer answers a question with Text (istari ticket answer).
	DecisionAnswer DecisionAction = iota
	// DecisionApprove approves the spec change of a spec approval (istari
	// ticket answer) or a pull request (istari gate approve).
	DecisionApprove
	// DecisionReject rejects the spec change of a spec approval (istari
	// ticket answer --reject) or returns a pull request for rework (istari
	// gate reject), with the reason Text.
	DecisionReject
	// DecisionUnhold lifts a hold (istari ticket unhold).
	DecisionUnhold
	// DecisionUnholdAnyway lifts a budget_exceeded hold with the budget
	// spent (istari ticket unhold --anyway).
	DecisionUnholdAnyway
	// DecisionRetry restarts the failed tasks of an attempts_exhausted
	// hold and lifts it (istari ticket retry).
	DecisionRetry
	// DecisionResume lifts a paused hold (istari ticket resume).
	DecisionResume
	// DecisionStop stops the run Run (istari run stop).
	DecisionStop
	// DecisionPause puts a ticket on the paused hold (istari ticket pause).
	DecisionPause
	// DecisionCancel cancels a ticket (istari ticket cancel).
	DecisionCancel
	// DecisionRaiseSize raises the size label (istari ticket size).
	DecisionRaiseSize
)

// pausePrompt is the prompt of p on the ticket of it with the hold hold:
// a paused ticket is unpaused (istari ticket resume), another one paused.
func pausePrompt(it WaitingItem, hold string) *prompt {
	ref := ticketRef(it.Ticket)
	if hold == holdPaused {
		return &prompt{d: Decision{Action: DecisionResume, Item: it}, question: "unpause " + ref}
	}
	return &prompt{d: Decision{Action: DecisionPause, Item: it}, question: "pause " + ref}
}

// Decision is an action of the operator on a waiting item. An action of
// the Agents or the Tickets screen has an item with only its ticket.
type Decision struct {
	Action DecisionAction
	Item   WaitingItem
	// Run is the id of the run to stop; "": the action is not a stop.
	Run string
	// Text is the answer, rejection reason or new size; "": none.
	Text string
}

// prompt is a decision in the footer: first its text input when it takes a
// text, then its confirmation.
type prompt struct {
	multiline bool
	editor    answerEditor
	d         Decision
	// typing reports whether the text input is open.
	typing bool
	// label is what the text input asks for; question is the confirmation
	// without the text.
	label, question string
}

// decisionsKey handles a key of the Decisions screen; ok reports whether
// the key was one.
func (m Model) decisionsKey(msg tea.KeyMsg) (_ Model, ok bool) {
	if m.fullPreview {
		if msg.Type != tea.KeyEsc {
			return m, false
		}
		m.fullPreview = false
		return m, true
	}
	switch msg.String() {
	case "enter":
		m.fullPreview = m.opts.Width < narrowWidth
	case "j", "down":
		m.item = max(min(m.item+1, len(m.status().Waiting)-1), 0)
	case "k", "up":
		m.item = max(m.item-1, 0)
	default:
		items := m.waiting()
		sel := m.selectedItem(items)
		if sel < 0 {
			return m, false
		}
		it := items[sel]
		switch msg.String() {
		case "o":
			return m.open(it.URL), true
		case "g":
			if it.Kind == WaitingDirect {
				return m, true
			}
			return m.open(it.PR), true
		case "a", "r":
			// The approve task closed after the last refresh: the pull
			// request waits for the merge, and an empty gate id would go to
			// the API (spec section 10.3).
			if it.Kind == WaitingPullRequest && it.Gate == "" {
				m.refusal = prApproved
				return m, true
			}
		}
		p := actionPrompt(it, msg.String())
		if p == nil {
			return m, false
		}
		m.prompt = p
	}
	return m, true
}

// prApproved is the footer line of a and r on a pull request item without
// a gate.
const prApproved = "the pull request is approved already; it waits for the merge"

// prName is "PR #<number>" for the pull request URL of it, or "the pull
// request" without one.
func prName(it WaitingItem) string {
	if it.PR == "" {
		return "the pull request"
	}
	return "PR #" + path.Base(it.PR)
}

// open opens url with Options.OpenURL (spec section 10.4: o the ticket in
// the tracker, g the pull request); "" opens nothing. The footer shows why
// it failed.
func (m Model) open(url string) Model {
	if m.opts.OpenURL == nil || url == "" {
		return m
	}
	if err := m.opts.OpenURL(url); err != nil {
		m.refusal = err.Error()
	}
	return m
}

// actionPrompt is the prompt of the action that key starts on it, or nil
// when the key starts no action on an item of its kind (spec section 10.3).
func actionPrompt(it WaitingItem, key string) *prompt {
	ref := ticketRef(it.Ticket)
	ask := func(a DecisionAction, question string) *prompt {
		return &prompt{d: Decision{Action: a, Item: it}, question: question}
	}
	text := func(a DecisionAction, label, question string) *prompt {
		return &prompt{d: Decision{Action: a, Item: it}, typing: true, label: label, question: question}
	}
	switch it.Kind {
	case WaitingQuestion:
		switch {
		case !it.Spec && key == "e":
			p := text(DecisionAnswer, "", "")
			p.multiline = true
			return p
		case !it.Spec && key == "a":
			return text(DecisionAnswer, "answer "+ref, "answer "+ref+" with")
		case it.Spec && key == "a":
			return ask(DecisionApprove, "approve the spec change of "+ref)
		case it.Spec && key == "r":
			return text(DecisionReject, "reason to reject the spec change of "+ref, "reject the spec change of "+ref+":")
		}
	case WaitingPullRequest, WaitingDirect:
		pr := prName(it) + " of " + ref
		if it.Kind == WaitingDirect {
			pr = "direct delivery of " + ref + " to " + it.DirectTarget
		}
		switch key {
		case "a":
			return ask(DecisionApprove, "approve "+pr)
		case "r":
			return text(DecisionReject, "reason to return "+ref+" for rework", "return "+pr+" for rework:")
		}
	case WaitingHold:
		if key == "b" && it.Hold == holdBudget {
			return text(DecisionRaiseSize, "new size of "+ref, "raise the size of "+ref+" to")
		}
		if key == "u" {
			return ask(DecisionUnhold, "lift the hold "+it.Hold+" of "+ref)
		}
		if l, ok := holdLifts[it.Hold]; ok && key == l.key {
			return ask(l.action, fmt.Sprintf(l.question, ref))
		}
	}
	return nil
}

// promptKey handles a key while a prompt is open: the text input takes
// the text until ⏎, the confirmation takes y. esc closes the prompt and
// changes nothing.
func (m Model) promptKey(msg tea.KeyMsg) Model {
	p := *m.prompt
	switch {
	case msg.Type == tea.KeyEsc:
		m.prompt = nil
		return m
	case p.typing:
		switch msg.Type {
		case tea.KeyEnter:
			// A decision with a text needs one: the reason of a rejection
			// is mandatory (spec section 4.3).
			p.typing = strings.TrimSpace(p.d.Text) == ""
		case tea.KeyBackspace:
			r := []rune(p.d.Text)
			p.d.Text = string(r[:max(len(r)-1, 0)])
		case tea.KeyRunes, tea.KeySpace:
			p.d.Text += string(msg.Runes)
		}
		m.prompt = &p
		return m
	case msg.String() == "y":
		return m.decide(p.d)
	}
	return m
}

// decide gives d to Options.Decide. The screen shows the statuses that it
// returns; when it fails, the footer shows the reason and nothing changes.
func (m Model) decide(d Decision) Model {
	m.prompt = nil
	if m.opts.Decide == nil {
		return m
	}
	statuses, err := m.opts.Decide(d)
	if err != nil {
		m.refusal = err.Error()
		return m
	}
	m.opts.Projects = statuses
	m.project = min(m.project, max(len(statuses)-1, 0))
	return m
}

// actionFooter is the left part of the footer of a screen: the open
// prompt, else the refusal of the last action before the key hints, else
// the key hints.
func (m Model) actionFooter(hints string) string {
	s := m.st
	text := s.fg(RoleText)
	// room is the width up to "? help".
	room := m.opts.Width - lipgloss.Width(m.hint(hint{"?", "help"})) - 2
	switch p := m.prompt; {
	case p != nil && p.typing:
		keys := s.space(2) + m.hint(hint{"⏎", "confirm"}) + s.space(2) + m.hint(hint{"esc", "cancel"})
		// A long text shows its end, where the operator types.
		typed := []rune(p.d.Text)
		for len(typed) > 0 && lipgloss.Width(p.label+": "+string(typed)+"▏"+keys) > room {
			typed = typed[1:]
		}
		return text.Render(p.label+": "+string(typed)) + s.fg(RoleAccent).Render("▏") + keys
	case p != nil:
		q := p.question
		if p.d.Text != "" {
			if p.d.Action == DecisionRaiseSize {
				q += " " + p.d.Text
			} else {
				q += " " + strconv.Quote(p.d.Text)
			}
		}
		keys := s.space(2) + m.hint(hint{"y", "yes"}) + s.space(2) + m.hint(hint{"esc", "cancel"})
		return text.Bold(true).Render(shorten(q+"?", room-lipgloss.Width(keys))) + keys
	case m.refusal != "":
		// The reason takes the line up to "? help": the next key brings
		// the key hints back.
		return s.fg(RoleErr).Render(shorten("✗ "+m.refusal, room))
	case m.filtering:
		return text.Render(shorten("/ "+m.filter, room))
	case m.feedback != "":
		return text.Render(shorten(m.feedback, room))
	case m.filter != "":
		return text.Render(shorten("/ "+m.filter, room))
	}
	return hints
}

// itemTitles are the titles of the right panel for each group.
var itemTitles = [...]string{WaitingQuestion: "Question", WaitingPullRequest: "Pull request", WaitingDirect: "Direct approval", WaitingHold: "Hold"}

// itemPanel is the panel of the selected item (spec section 10.3): the
// ticket title and the age, then a question's text, the spec change of the
// spec approval, the summary of a pull request and why auto-merge did not
// merge it, or a hold's reason and the command that lifts it. The question,
// the spec change and the pull request summary have Markdown highlighting.
func (m Model) itemPanel(it WaitingItem, w, h int) []string {
	s := m.st
	inner := w - 4
	dim, text := s.fg(RoleTextDim), s.fg(RoleText)
	waiting := "waiting " + age(it.Age)
	body := []string{s.spread(fit(inner-lipgloss.Width(waiting)-2, seg{text.Bold(true), it.Title}), s.fg(RoleWarn).Bold(true).Render(waiting), inner)}
	section := func(title string, lines ...string) {
		body = append(body, "", dim.Bold(true).Render(title))
		for _, l := range lines {
			for _, wl := range wrap(l, inner) {
				body = append(body, text.Render(wl))
			}
		}
	}
	// markdownSection is a section with the Markdown text of a ticket.
	markdownSection := func(title, md string) {
		body = append(body, "", dim.Bold(true).Render(title))
		body = append(body, s.markdown(md, inner)...)
	}
	title := itemTitles[it.Kind]
	switch {
	case it.Kind == WaitingQuestion && it.Spec:
		title = "Spec approval"
		markdownSection("SPEC CHANGE", it.Text)
	case it.Kind == WaitingQuestion:
		markdownSection("QUESTION", it.Text)
	case it.Kind == WaitingDirect:
		section("TARGET", it.DirectTarget)
		section("DELIVERY", strings.Split(it.Evidence, "\n")...)
	case it.Kind == WaitingPullRequest:
		markdownSection("PULL REQUEST", cmp.Or(it.PR, "—"))
		section("AUTO-MERGE", cmp.Or(it.Refusal, "—"))
	case it.Kind == WaitingHold:
		section("HOLD", it.Hold+": "+core.HoldText(it.Hold))
		section("LIFT WITH", liftCommands(it)...)
	}
	return m.panel(title, ticketRef(it.Ticket), body, w, h, false, fillRange{})
}

// liftCommands are the commands that lift the hold of it (spec section
// 4.1, hold table).
func liftCommands(it WaitingItem) []string {
	commands := []string{"istari ticket unhold %s"}
	if l, ok := holdLifts[it.Hold]; ok {
		commands = l.commands
	}
	out := make([]string, len(commands))
	for i, c := range commands {
		out[i] = fmt.Sprintf(c, it.Ticket)
	}
	return out
}

// holdLift is the action of a hold that a human lifts with more than
// "istari ticket unhold": the key on the Decisions screen, the decision,
// the confirmation question (%s: the ticket reference) and the commands
// that the panel shows (%s: the ticket).
type holdLift struct {
	key      string
	action   DecisionAction
	question string
	commands []string
}

// holdLifts are the hold actions by hold reason (spec sections 4.1, 10.4).
// u unholds every hold; a reason that is not here shows only unhold.
var holdLifts = map[string]holdLift{
	holdBudget:   {"U", DecisionUnholdAnyway, "lift the hold " + holdBudget + " of %s with the budget spent", []string{"istari ticket unhold %s (after raising the size)", "istari ticket unhold --anyway %s"}},
	holdAttempts: {"t", DecisionRetry, "retry the failed tasks of %s", []string{"istari ticket retry %s"}},
	holdPaused:   {"r", DecisionResume, "resume %s", []string{"istari ticket resume %s"}},
}

// The holds that a human lifts with their own command (spec section 4.1).
const (
	holdAttempts = "attempts_exhausted"
	holdPaused   = "paused"
)

// wrap breaks text into lines of at most w columns at spaces. A word wider
// than w stays on a line of its own: the panel cuts it at its border.
func wrap(text string, w int) []string {
	var out []string
	line := ""
	for _, word := range strings.Fields(text) {
		switch {
		case line == "":
			line = word
		case lipgloss.Width(line)+1+lipgloss.Width(word) <= w:
			line += " " + word
		default:
			out = append(out, line)
			line = word
		}
	}
	return append(out, line)
}
