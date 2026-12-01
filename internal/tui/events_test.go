package tui_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tui"
)

// at is a time of 2026-12-01 in a zone 2 hours east of UTC: the screen
// shows it in UTC (S1.6), 2 hours earlier.
func at(h, m, s int) time.Time {
	return time.Date(2026, 12, 1, h+2, m, s, 0, time.FixedZone("UTC+2", 2*60*60))
}

// event is one event of the log, with the JSON of p as its payload; nil:
// no payload.
func event(t *testing.T, cursor, typ string, when time.Time, actor, project, ticket string, p any) store.Event {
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
		// The log records a journal entry as journal.<kind>.
		"journal.checkpoint": "38;2;143;214;147",
		"journal.decision":   "38;2;230;195;105",
		"journal.question":   "38;2;127;214;208",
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

var timeRe = regexp.MustCompile(`\d\d:\d\d:\d\d`)

// rowTimes are the times of the table rows, top to bottom.
func rowTimes(m tui.Model) []string {
	var out []string
	for _, l := range lines(m) {
		if strings.HasPrefix(l, "│") {
			if t := timeRe.FindString(l); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// filterLine is the line under the top border of the panel.
func filterLine(m tui.Model) string { return lines(m)[2] }

// typeText types each rune of text as a key.
func typeText(m tui.Model, text string) tui.Model {
	for _, r := range text {
		next, _ := m.Update(runes(string(r)))
		m = next.(tui.Model)
	}
	return m
}

func fiveEvents(t *testing.T) []store.Event {
	t.Helper()
	return []store.Event{
		event(t, "c1", "ticket.transitioned", at(23, 1, 0), "system", "billing", "gh:acme/service#198", nil),
		event(t, "c2", "task.claimed", at(23, 2, 0), "agent:reviewer-1", "billing", "gh:acme/service#198", nil),
		event(t, "c3", "task.expired", at(23, 3, 0), "agent:implementer-2", "website", "gh:acme/web#57", nil),
		event(t, "c4", "ticket.checkpoint", at(23, 4, 0), "agent:implementer-1", "billing", "gh:acme/service#211", nil),
		event(t, "c5", "task.renewed", at(23, 5, 0), "agent:implementer-1", "billing", "gh:acme/service#211", nil),
	}
}

func TestAFilterNarrowsTheListAsItIsTyped(t *testing.T) {
	t.Parallel()
	log := fiveEvents(t)
	m := press(eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log)}), "/")
	// A bare word matches any column; "type:" with no value matches all.
	counts := []int{5, 0, 0, 0, 5, 5, 3, 3, 3}
	for i, r := range "type:task" {
		m = typeText(m, string(r))
		if got := len(rowTimes(m)); got != counts[i] {
			t.Errorf("after %q the table has %d rows, want %d", "type:task"[:i+1], got, counts[i])
		}
	}
	m = typeText(m, " project:billing")
	if got, want := rowTimes(m), []string{"23:05:00", "23:02:00"}; !slices.Equal(got, want) {
		t.Errorf("with project:billing the rows = %v, want %v", got, want)
	}
	m = typeText(m, " ticket:service#211")
	if got, want := rowTimes(m), []string{"23:05:00"}; !slices.Equal(got, want) {
		t.Errorf("with ticket:service#211 the rows = %v, want %v", got, want)
	}
	for _, chip := range []string{" type: task ", " project: billing ", " ticket: service#211 "} {
		if !strings.Contains(filterLine(m), chip) {
			t.Errorf("the filter line = %q, want the chip %q", filterLine(m), chip)
		}
	}

	// esc leaves the filter and keeps it: keys are of the screen again.
	m = press(m, "esc")
	typed := filterLine(m)
	if m = typeText(m, "j"); filterLine(m) != typed || len(rowTimes(m)) != 1 {
		t.Errorf("after esc and j the filter line = %q and the rows %v, want the filter kept", filterLine(m), rowTimes(m))
	}

	// Backspace widens the list again.
	m = press(m, "/")
	for range len(" ticket:service#211") {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
		m = next.(tui.Model)
	}
	if got := len(rowTimes(m)); got != 2 {
		t.Errorf("after backspace the table has %d rows, want 2", got)
	}
}

func TestATypeFilterTakesSeveralFamilies(t *testing.T) {
	t.Parallel()
	log := fiveEvents(t)
	m := press(eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log)}), "/")
	m = typeText(m, "type:ticket,task.exp")
	if got, want := rowTimes(m), []string{"23:04:00", "23:03:00", "23:01:00"}; !slices.Equal(got, want) {
		t.Errorf("with type:ticket,task.exp the rows = %v, want %v", got, want)
	}
	if !strings.Contains(filterLine(m), " type: ticket, task.exp ") {
		t.Errorf("the filter line = %q, want the chip \" type: ticket, task.exp \"", filterLine(m))
	}
}

func TestTheFilterLineCountsTheMatchingEventsOfTheLastHour(t *testing.T) {
	t.Parallel()
	log := append([]store.Event{event(t, "c0", "task.claimed", at(22, 29, 59), "system", "billing", "gh:acme/service#1", nil)}, fiveEvents(t)...)
	now := func() time.Time { return at(23, 30, 0) }
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log), Clock: now})
	if got := filterLine(m); !strings.HasSuffix(got, " 5 events in the last hour │") {
		t.Errorf("the filter line = %q, want it to end with 5 events in the last hour", got)
	}
	m = typeText(press(m, "/"), "type:task")
	if got := filterLine(m); !strings.HasSuffix(got, " 3 events in the last hour │") {
		t.Errorf("with type:task the filter line = %q, want it to end with 3 events in the last hour", got)
	}
}

// update gives msg to m and returns the model and its command.
func update(m tui.Model, msg tea.Msg) (tui.Model, tea.Cmd) {
	next, cmd := m.Update(msg)
	return next.(tui.Model), cmd
}

func TestInFollowModeANewEventAppearsOnTopWithinOneSecond(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := threeEvents(t)
		m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 30, Events: logOf(&log)})
		m, next := update(m, m.Init()())
		// The read after the last page is empty: then follow mode waits.
		m, tick := update(m, next())
		m = press(m, "3")
		if got := lines(m)[1]; !strings.HasSuffix(got, " ● following ─╮") {
			t.Errorf("the top border = %q, want ● following on the right", got)
		}
		if tick == nil {
			t.Fatal("after the first read there is no command to read again")
		}

		log = append(log, event(t, "c4", "ticket.hold_set", at(23, 20, 0), "system", "billing", "gh:acme/service#205", nil))
		start := time.Now()
		msg := tick()
		m, load := update(m, msg)
		if load == nil {
			t.Fatal("the follow tick gives no read of the log")
		}
		m, _ = update(m, load())
		if took := time.Since(start); took >= time.Second {
			t.Errorf("the new event came after %v, want under 1s", took)
		}
		if got := rowTimes(m); len(got) != 4 || got[0] != "23:20:00" {
			t.Errorf("after the follow read the rows = %v, want the new event 23:20:00 on top", got)
		}

		// f stops following: a tick reads nothing.
		m, cmd := update(m, runes("f"))
		if cmd != nil {
			t.Error("f that stops following gives a command")
		}
		if got := lines(m)[1]; strings.Contains(got, "following") {
			t.Errorf("after f the top border = %q, want no following", got)
		}
		if _, load := update(m, msg); load != nil {
			t.Error("a follow tick after f gives a read of the log")
		}

		// f again reads the events that came in the meantime.
		log = append(log, event(t, "c5", "ticket.checkpoint", at(23, 21, 0), "agent:implementer-1", "billing", "gh:acme/service#211", nil))
		m, load = update(m, runes("f"))
		if load == nil {
			t.Fatal("f that starts following gives no read of the log")
		}
		m, _ = update(m, load())
		if got := rowTimes(m); len(got) != 5 || got[0] != "23:21:00" {
			t.Errorf("after f again the rows = %v, want the new event 23:21:00 on top", got)
		}
	})
}

func TestFOffAndOnWithinOneTickKeepsOneChainOfReads(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := threeEvents(t)
		m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 30, Events: logOf(&log)})
		m, next := update(m, m.Init()())
		// The empty read after the last page waits for a tick: chain A.
		m, tickA := update(m, next())
		m, _ = update(press(m, "3"), runes("f"))
		m, readB := update(m, runes("f"))
		if readB == nil {
			t.Fatal("f that starts following gives no read of the log")
		}
		if _, readA := update(m, tickA()); readA != nil {
			t.Error("the tick of the chain before f and f gives a read: two chains read the log")
		}
		if _, tickB := update(m, readB()); tickB == nil {
			t.Error("the empty read of the chain after f gives no tick: follow mode stops")
		}
	})
}

func TestTheLogIsReadPageByPageWithoutWaitingForTheFollowTick(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		log := fiveEvents(t)
		all := logOf(&log)
		pages := func(after store.Cursor) ([]store.Event, error) {
			evs, err := all(after)
			return evs[:min(len(evs), 2)], err
		}
		m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 30, Events: pages})
		start := time.Now()
		cmd := m.Init()
		for range 3 {
			m, cmd = update(m, cmd())
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("three pages took %v, want no wait between them", took)
		}
		if got := rowTimes(press(m, "3")); len(got) != 5 {
			t.Errorf("after three pages the rows = %v, want the 5 events", got)
		}
	})
}

func TestANewEventOnTopKeepsTheSelectedEvent(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	m := press(eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log)}), "j")
	log = append(log, event(t, "c4", "ticket.hold_set", at(23, 20, 0), "system", "billing", "gh:acme/service#205", nil))
	m = run(m, m.Init())
	if got := selectedRows(m); len(got) != 1 || !strings.HasPrefix(got[0], "23:11:40") {
		t.Errorf("after a new event the selected rows = %q, want the row of 23:11:40 as before", got)
	}
}

func TestTJumpsToTheTicketOfTheSelectedEvent(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	m := press(eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log)}), "j", "t")
	if got := footerOf(m); !strings.HasPrefix(got, " ⏎  open   r  resume") {
		t.Errorf("after t the footer = %q, want the keys of the Tickets screen", got)
	}
	if got, want := m.Ticket(), "gh:acme/service#198"; got != want {
		t.Errorf("Ticket() = %q, want %q", got, want)
	}
}

func TestCCopiesTheCursorOfTheSelectedEvent(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	var copied []string
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log), Copy: func(s string) error {
		copied = append(copied, s)
		return nil
	}})
	press(m, "j", "j", "c")
	if want := []string{"c1"}; !slices.Equal(copied, want) {
		t.Errorf("copied = %v, want %v", copied, want)
	}
}

func TestACursorThatCannotBeCopiedIsShownAsAFailure(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log), Copy: func(string) error {
		return errors.New("no clipboard")
	}})
	m = press(m, "c")
	if got := lines(m)[1]; !strings.Contains(got, "✗ cursor c3 not copied: no clipboard") {
		t.Errorf("the line under the header = %q, want the copy failure", got)
	}
	if got := rowTimes(m); len(got) != 3 {
		t.Errorf("with the failure the rows = %v, want the 3 events", got)
	}
}

func TestTheDetailIsAShortTextForEachType(t *testing.T) {
	t.Parallel()
	ref := "gh:acme/service#211"
	entry := func(e journal.Entry) journal.Entry { e.Actor = "agent:implementer-1"; return e }
	cases := []struct {
		typ     string
		payload any
		want    string
	}{
		{"journal.checkpoint", entry(journal.Entry{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "slice 3 green", Commit: "c09d2aa1f3e4b5"}}), "slice 3 green · c09d2aa"},
		{"ticket.checkpoint", entry(journal.Entry{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "slice 2 green", Commit: "a41c9e2"}}), "slice 2 green · a41c9e2"},
		{"task.renewed", map[string]any{"lease_until": at(23, 7, 0)}, "lease +5m"},
		{"task.claimed", map[string]any{"lease_until": at(23, 12, 30)}, "lease +10m30s"},
		{"task.expired", map[string]any{"owner": "agent:implementer-2"}, "lease lost, task back to ready"},
		{"ticket.transitioned", map[string]any{"from": "in_progress", "to": "in_review", "trigger": "pr"}, "in_progress → in_review"},
		{"ticket.hold_set", map[string]any{"reason": "needs_input", "state": "planning"}, "on hold: needs input"},
		{"journal.decision", entry(journal.Entry{Kind: journal.Decision, Decision: &journal.DecisionEntry{Status: "proposed", Recommended: "B", Options: []journal.Option{{Letter: "A"}, {Letter: "B"}, {Letter: "C"}}}}), "3 options, recommends B"},
		{"journal.decision", entry(journal.Entry{Kind: journal.Decision, Decision: &journal.DecisionEntry{Status: "chosen", Chosen: "B", Options: []journal.Option{{Letter: "A", Gist: "drop v1"}, {Letter: "B", Gist: "keep v1 exporter behind a flag"}}}}), "option B, keep v1 exporter behind a flag"},
		{"journal.assumption", entry(journal.Entry{Kind: journal.Assumption, Text: "cache size taken from current config"}), "cache size taken from current config"},
		{"journal.question", entry(journal.Entry{Kind: journal.Question, ID: "q1", Text: "Is reverse format needed for v1 API?"}), "Is reverse format needed for v1 API?"},
		{"journal.answer", entry(journal.Entry{Kind: journal.Answer, ID: "q1", Text: "reverse format for v1 is not needed"}), "reverse format for v1 is not needed"},
		{"journal.plan", entry(journal.Entry{Kind: journal.Plan, Plan: &journal.PlanEntry{Summary: "x", Slices: []string{"a", "b", "c"}, Seams: []string{"s", "t"}}}), "3 slices, 2 seams"},
		{"vcs.pushed", map[string]any{"sha": "77b0f13", "branch": "istari/211/x"}, `branch=istari/211/x sha=77b0f13`},
	}
	for _, c := range cases {
		t.Run(c.typ+" "+c.want, func(t *testing.T) {
			t.Parallel()
			log := []store.Event{event(t, "c1", c.typ, at(23, 2, 0), "agent:implementer-1", "billing", ref, c.payload)}
			m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log)})
			row := lines(m)[indexOf(lines(m), "TIME")+1]
			if !strings.HasSuffix(strings.TrimRight(row, " │"), "implementer-1     "+c.want) {
				t.Errorf("the row = %q, want the detail %q", row, c.want)
			}
		})
	}
}

func TestTheCommitOfACheckpointIsDimmed(t *testing.T) {
	t.Parallel()
	log := []store.Event{event(t, "c1", "journal.checkpoint", at(23, 2, 0), "agent:implementer-1", "billing", "gh:acme/service#211",
		journal.Entry{Kind: journal.Checkpoint, Actor: "agent:implementer-1", Checkpoint: &journal.CheckpointEntry{Done: "slice 3 green", Commit: "c09d2aa"}})}
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log)})
	const dim = "38;2;139;147;161" // text_dim #8b93a1
	if got := sgrBefore(m, "23:02:00", "slice 3 green"); strings.Contains(got, dim) {
		t.Errorf("the text of the checkpoint has the SGR %q, want text, not text_dim", got)
	}
	if got := sgrBefore(m, "23:02:00", " · c09d2aa"); !strings.Contains(got, dim) {
		t.Errorf("the commit of the checkpoint has the SGR %q, want text_dim %s", got, dim)
	}
}

func TestEnterOpensTheDetailsOfTheSelectedEventAndEscapeClosesThem(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	log[0].Task, log[0].Run = "t_91", "r_207"
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: logOf(&log)})
	m = press(m, "j", "j")
	table := m.View()
	m, _ = update(m, tea.KeyMsg{Type: tea.KeyEnter})
	got := strings.Join(lines(m), "\n")
	for _, want := range []string{
		"cursor   c1", "type     ticket.transitioned", "at       2026-12-01T23:11:38",
		"actor    system", "project  billing", "ticket   gh:acme/service#198", "task     t_91", "run      r_207",
		"payload", `    "from": "in_progress",`, `    "to": "in_review"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the details have no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "TIME") {
		t.Errorf("the details show the table:\n%s", got)
	}
	if got := press(m, "esc").View(); got != table {
		t.Errorf("after esc the view =\n%s\nwant the table as before\n%s", plain(got), plain(table))
	}
}

func TestAReadErrorShowsAsAFailureAndTheRowsStay(t *testing.T) {
	t.Parallel()
	log := threeEvents(t)
	read := logOf(&log)
	var fail error
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileNoColor, Events: func(after store.Cursor) ([]store.Event, error) {
		if fail != nil {
			return nil, fail
		}
		return read(after)
	}})
	fail = errors.New("daemon unreachable")
	m, tick := update(m, m.Init()())
	if got := lines(m)[1]; !strings.Contains(got, "✗ events not read: daemon unreachable") {
		t.Errorf("the line under the header = %q, want the read failure", got)
	}
	if got := rowTimes(m); len(got) != 3 {
		t.Errorf("with the failure the rows = %v, want the 3 events", got)
	}
	if tick == nil {
		t.Fatal("after a failed read follow mode reads no more")
	}
	fail = nil
	m = run(m, m.Init())
	if got := lines(m)[1]; strings.Contains(got, "✗") {
		t.Errorf("after a good read the line under the header = %q, want no failure", got)
	}
}

func TestTheTableScrollsToKeepTheSelectedEventInView(t *testing.T) {
	t.Parallel()
	var log []store.Event
	for i := range 20 {
		log = append(log, event(t, fmt.Sprintf("c%02d", i), "task.claimed", at(23, i, 0), "system", "billing", "gh:acme/service#1", nil))
	}
	m := eventsScreen(t, tui.Options{Profile: tui.ProfileTrueColor, Events: logOf(&log), Height: 12})
	for range 15 {
		m = press(m, "j")
	}
	// Row 16 from the top is the event of 23:04.
	if got := selectedRows(m); len(got) != 1 || !strings.HasPrefix(got[0], "23:04:00") {
		t.Errorf("after 15 times j the selected rows in view = %q, want the row of 23:04:00", got)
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
