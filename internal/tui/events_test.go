package tui_test

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tui"
)

// at is a time of 2026-12-01 in the local zone: the screen shows local
// times.
func at(h, m, s int) time.Time { return time.Date(2026, 12, 1, h, m, s, 0, time.Local) }

// event is one event of the log, with a payload made from p.
func event(t *testing.T, cursor, typ string, when time.Time, actor, project, ticket string, p map[string]any) store.Event {
	t.Helper()
	ev := store.Event{Cursor: store.Cursor(cursor), Type: typ, At: when, Actor: actor, Project: project, Ticket: ticket}
	if p != nil {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		ev.Payload = b
	}
	return ev
}

// logOf is a fake Options.Events: it gives the events after the cursor,
// in the order of the log.
func logOf(events *[]store.Event) func(store.Cursor) ([]store.Event, error) {
	return func(after store.Cursor) ([]store.Event, error) {
		for i, ev := range *events {
			if ev.Cursor == after {
				return (*events)[i+1:], nil
			}
		}
		return *events, nil
	}
}

// run runs cmd and gives its message to m; a batch is run in order. A
// tick is not run: the tests of follow mode run it.
func run(m tui.Model, cmd tea.Cmd) tui.Model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		for _, c := range b {
			m = run(m, c)
		}
		return m
	}
	next, _ := m.Update(msg)
	return next.(tui.Model)
}

// eventsScreen is the model on the Events screen after its first load.
func eventsScreen(t *testing.T, o tui.Options) tui.Model {
	t.Helper()
	if o.Height == 0 {
		o.Height = 30
	}
	m := newModel(t, o)
	m = run(m, m.Init())
	return press(m, "3")
}

func threeEvents(t *testing.T) []store.Event {
	t.Helper()
	return []store.Event{
		event(t, "c1", "ticket.transitioned", at(23, 11, 38), "system", "billing", "gh:acme/service#198", map[string]any{"from": "in_progress", "to": "in_review"}),
		event(t, "c2", "task.claimed", at(23, 11, 40), "agent:reviewer-1", "billing", "gh:acme/service#198", nil),
		event(t, "c3", "ticket.checkpoint", at(23, 14, 5), "agent:implementer-1", "billing", "gh:acme/service#211", nil),
	}
}

// fields are the words of a line, without the border.
func fields(line string) []string {
	return strings.Fields(strings.Trim(line, "│ "))
}

func indexOf(ls []string, prefix string) int {
	for i, l := range ls {
		if strings.HasPrefix(strings.TrimLeft(l, "│ "), prefix) {
			return i
		}
	}
	return -1
}

func TestTheEventsScreenShowsTheLogAsATableNewestFirst(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log)})
	ls := lines(m)
	if !strings.HasPrefix(ls[1], "╭─ Events ─") || !strings.HasSuffix(ls[1], "╮") {
		t.Errorf("the line under the header = %q, want the top border of the Events panel", ls[1])
	}
	h := indexOf(ls, "TIME")
	if h < 0 {
		t.Fatalf("the screen has no table header:\n%s", strings.Join(ls, "\n"))
	}
	if got, want := strings.Join(fields(ls[h]), " "), "TIME EVENT TICKET ACTOR DETAIL"; got != want {
		t.Errorf("the table header = %q, want %q", got, want)
	}
	want := [][]string{
		{"23:14:05", "ticket.checkpoint", "service#211", "implementer-1"},
		{"23:11:40", "task.claimed", "service#198", "reviewer-1"},
		{"23:11:38", "ticket.transitioned", "service#198", "system"},
	}
	for i, w := range want {
		got := fields(ls[h+1+i])
		if len(got) < len(w) || strings.Join(got[:len(w)], " ") != strings.Join(w, " ") {
			t.Errorf("row %d = %q, want it to start with %q", i+1, ls[h+1+i], strings.Join(w, " "))
		}
	}
	// The columns line up with the header, as in docs/tui/events.png.
	for _, col := range []string{"EVENT", "TICKET", "ACTOR"} {
		x := utf8.RuneCountInString(ls[h][:max(strings.Index(ls[h], col), 0)])
		row := []rune(ls[h+1])
		if x <= 0 || row[x-1] != ' ' || row[x] == ' ' {
			t.Errorf("the column %s starts at %d of the header, but row 1 is %q", col, x, ls[h+1])
		}
	}
	last := ls[len(ls)-2]
	if !strings.HasPrefix(last, "╰") || !strings.HasSuffix(last, "╯") {
		t.Errorf("the line above the footer = %q, want the bottom border of the panel", last)
	}
}

// sgrBefore returns the SGR parameters right before the first text in the
// row of the event at time hms, or "" when there is no such row.
func sgrBefore(m tui.Model, hms, text string) string {
	for _, l := range strings.Split(m.View(), "\n") {
		if !strings.Contains(plain(l), hms) {
			continue
		}
		re := regexp.MustCompile("\x1b\\[([0-9;]*)m" + regexp.QuoteMeta(text))
		if s := re.FindStringSubmatch(l); s != nil {
			return s[1]
		}
	}
	return ""
}

func TestTheEventTypeIsColoredByFamily(t *testing.T) {
	t.Parallel()
	// The colors of istari-dark (theme.go), as termenv writes them: it
	// truncates a channel it converts to float and back.
	cases := map[string]string{
		"ticket.checkpoint":   "38;2;143;214;147", // ok #8fd694
		"task.claimed":        "38;2;138;179;255", // accent #8ab4ff
		"ticket.transitioned": "38;2;195;166;255", // review #c3a6ff
		"ticket.hold_set":     "38;2;230;195;105", // warn #e6c36a
		"decision.proposed":   "38;2;230;195;105",
		"task.expired":        "38;2;240;138;138", // err #f08a8a
		"ticket.question":     "38;2;127;214;208", // info #7fd6d0
		"ticket.assumption":   "38;2;240;168;117", // note #f0a875
	}
	for typ, want := range cases {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			// The event is the second row: the selected first row is bold.
			log := []store.Event{
				event(t, "c1", typ, at(22, 0, 0), "agent:planner-1", "billing", "gh:acme/service#211", nil),
				event(t, "c2", "task.created", at(23, 0, 0), "system", "billing", "gh:acme/service#211", nil),
			}
			m := eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log)})
			if got := sgrBefore(m, "22:00:00", typ); !strings.Contains(got, want) {
				t.Errorf("the type %s has the SGR %q, want the foreground %s", typ, got, want)
			}
		})
	}
}

func TestALeaseRenewalIsDimmedExceptItsTicket(t *testing.T) {
	t.Parallel()
	log := []store.Event{
		event(t, "c1", "task.renewed", at(23, 14, 2), "agent:implementer-1", "billing", "gh:acme/service#211", nil),
		event(t, "c2", "task.created", at(23, 15, 0), "system", "billing", "gh:acme/service#211", nil),
	}
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log)})
	const dim = "38;2;139;147;161" // text_dim #8b93a1
	for _, text := range []string{"23:14:02", "task.renewed", "implementer-1"} {
		if got := sgrBefore(m, "23:14:02", text); !strings.Contains(got, dim) {
			t.Errorf("%s in the renewal row has the SGR %q, want text_dim %s", text, got, dim)
		}
	}
	// docs/tui/mockups.html keeps the ticket of a renewal in accent.
	if got := sgrBefore(m, "23:14:02", "service#211"); !strings.Contains(got, "38;2;138;179;255") {
		t.Errorf("the ticket of the renewal has the SGR %q, want accent", got)
	}
}

func TestTheSystemActorIsDimmedAndTheSelectedTypeIsBold(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log)})
	if got := sgrBefore(m, "23:11:38", "system"); !strings.Contains(got, "38;2;139;147;161") {
		t.Errorf("the actor system has the SGR %q, want text_dim", got)
	}
	if got := strings.Split(sgrBefore(m, "23:14:05", "ticket.checkpoint"), ";"); !slices.Contains(got, "1") {
		t.Errorf("the type of the selected row has the SGR %q, want bold", got)
	}
}

// surfaceBg is the SGR of the surface background of istari-dark, #262b36.
const surfaceBg = "48;2;38;43;54"

// selectedRows returns the plain text of the table rows whose background
// is the surface: the selected rows.
func selectedRows(m tui.Model) []string {
	var out []string
	for _, l := range strings.Split(m.View(), "\n") {
		if strings.Contains(l, surfaceBg) && strings.Contains(plain(l), ":") {
			out = append(out, strings.Join(fields(plain(l)), " "))
		}
	}
	return out
}

func runes(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

func TestTheSelectedEventIsAFillThatJAndKMove(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log)})
	steps := []struct {
		keys []tea.KeyMsg
		want string
	}{
		{nil, "23:14:05"},
		{[]tea.KeyMsg{runes("j")}, "23:11:40"},
		{[]tea.KeyMsg{{Type: tea.KeyDown}, runes("j")}, "23:11:38"},
		{[]tea.KeyMsg{runes("k")}, "23:11:40"},
		{[]tea.KeyMsg{{Type: tea.KeyUp}, runes("k")}, "23:14:05"},
	}
	for _, st := range steps {
		for _, k := range st.keys {
			next, _ := m.Update(k)
			m = next.(tui.Model)
		}
		got := selectedRows(m)
		if len(got) != 1 || !strings.HasPrefix(got[0], st.want) {
			t.Errorf("after %v the rows with the surface fill = %q, want only the row of %s", st.keys, got, st.want)
		}
	}
}
