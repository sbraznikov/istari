package tui_test

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tui"
)

// now is the fixed time of the Agents tests: 23:14:10 of the mockup.
var now = time.Date(2026, 12, 1, 23, 14, 10, 0, time.UTC)

func clock() time.Time { return now }

// oneBusyOneFree is a slot with a run of service#211 for 12 minutes and a
// free slot.
func oneBusyOneFree() tui.AgentsData {
	return tui.AgentsData{Slots: []tui.Slot{
		{Profile: "implementer-1", Run: &tui.SlotRun{
			Ticket: "service#211", Stage: "implement", Detail: "slice 3",
			Started: now.Add(-12 * time.Minute), Lease: 5 * time.Minute, LeaseUntil: now.Add(4 * time.Minute),
		}},
		{Profile: "planner-1"},
	}}
}

func agentsModel(t *testing.T, p tui.Profile, data tui.AgentsData) tui.Model {
	t.Helper()
	return newModel(t, tui.Options{Profile: p, Height: 40, Agents: data, Clock: clock})
}

// lineWith returns the index of the first line of ls that contains s, or -1.
func lineWith(ls []string, s string) int {
	return slices.IndexFunc(ls, func(l string) bool { return strings.Contains(l, s) })
}

func TestTheAgentsPanelShowsABusySlotAsATwoLineCardAndAFreeSlotAsIdle(t *testing.T) {
	t.Parallel()
	ls := lines(agentsModel(t, tui.ProfileNoColor, oneBusyOneFree()))
	if top := ls[1]; !regexp.MustCompile(`^  ╭─ Agents ─+ 1 of 2 busy ─╮`).MatchString(top) {
		t.Errorf("the first body line = %q, want the Agents panel border with the counter 1 of 2 busy", top)
	}
	i := lineWith(ls, "implementer-1")
	if i < 0 {
		t.Fatalf("the view has no card of implementer-1:\n%s", strings.Join(ls, "\n"))
	}
	if !regexp.MustCompile(`│ ⣾ implementer-1 +service#211  12m │`).MatchString(ls[i]) {
		t.Errorf("the card line = %q, want the indicator, the name, the ticket and the run time 12m", ls[i])
	}
	if !regexp.MustCompile(`│   implement · slice 3 +lease `).MatchString(ls[i+1]) {
		t.Errorf("the second card line = %q, want the stage and the lease", ls[i+1])
	}
	j := lineWith(ls, "planner-1")
	if j < 0 || !regexp.MustCompile(`│ ○ planner-1 +idle │`).MatchString(ls[j]) {
		t.Errorf("the free slot line = %q, want ○ planner-1 and idle", ls[j])
	}
}

func TestAFreeSlotIsDimmed(t *testing.T) {
	t.Parallel()
	view := agentsModel(t, tui.ProfileNoColor, oneBusyOneFree()).View()
	for _, text := range []string{"○ planner-1", "idle"} {
		m := regexp.MustCompile("\x1b\\[([0-9;]*)m" + text).FindStringSubmatch(view)
		if m == nil {
			t.Fatalf("the view has no styled %q", text)
		}
		if ps := strings.Split(m[1], ";"); !slices.Contains(ps, "2") {
			t.Errorf("%q has the SGR %q, want dimmed (2)", text, m[1])
		}
	}
}

func TestTheQueueShowsReadyTasksWithTheStageAndHeldTicketsWithTheReasonAndAge(t *testing.T) {
	t.Parallel()
	data := oneBusyOneFree()
	data.Queue = []tui.QueueItem{
		{Ticket: "service#214", Stage: "plan"},
		{Ticket: "core#58", Stage: "implement"},
		{Ticket: "service#209", Hold: "needs_input", Since: now.Add(-3 * time.Hour)},
		{Ticket: "service#177", Hold: "budget_exceeded", Since: now.Add(-9*time.Hour - 20*time.Minute)},
	}
	ls := lines(agentsModel(t, tui.ProfileNoColor, data))
	i := lineWith(ls, "╭─ Queue ")
	if i < 0 {
		t.Fatalf("the view has no Queue panel:\n%s", strings.Join(ls, "\n"))
	}
	if !regexp.MustCompile(`╭─ Queue ─+ 2 ready · 2 on hold ─╮`).MatchString(ls[i]) {
		t.Errorf("the Queue border = %q, want the counter 2 ready · 2 on hold", ls[i])
	}
	want := []string{
		`│ · service#214 +plan │`,
		`│ · core#58 +implement │`,
		`│ ◐ service#209 +decision  3h │`,
		`│ ◐ service#177 +budget  9h │`,
	}
	for k, w := range want {
		if got := ls[i+1+k]; !regexp.MustCompile(w).MatchString(got) {
			t.Errorf("queue line %d = %q, want it to match %q", k+1, got, w)
		}
	}
	if agents := lineWith(ls, "╰"); agents >= i {
		t.Errorf("the Queue panel starts on line %d, want it under the Agents panel, which ends on line %d", i, agents)
	}
}

// reportFormat is the ticket card of docs/tui/agents.png.
func reportFormat() tui.TicketCard {
	return tui.TicketCard{
		Title: "Use new report format", State: "in_progress", Priority: "P1", Size: "M",
		Attempt: 1, MaxAttempts: 3,
		Branch:   "istari/service-211/report-format",
		Needs:    []tui.Need{{Ticket: "core#57", State: "in_progress"}},
		RunSpend: 1.92, TicketSpend: 4.10, TicketBudget: 15,
		Checkpoint: &tui.Checkpoint{At: time.Date(2026, 12, 1, 23, 2, 0, 0, time.UTC), Summary: "slice 2 green"},
	}
}

func TestTheTicketPanelShowsTheTicketOfTheSelectedRun(t *testing.T) {
	t.Parallel()
	data := oneBusyOneFree()
	data.Slots[0].Run.Card = reportFormat()
	ls := lines(agentsModel(t, tui.ProfileNoColor, data))
	i := lineWith(ls, "╭─ service#211 ")
	if i < 0 {
		t.Fatalf("the view has no ticket panel:\n%s", strings.Join(ls, "\n"))
	}
	want := []string{
		`╭─ service#211 ─+ P1 · size M · attempt 1 of 3 ─╮  $`,
		`│ Use new report format +in_progress  │  $`,
		`│ ✓ refine ── ✓ plan ── ● implement ── ○ review ── ○ approval ── ○ done +│  $`,
		`│ +│  $`,
		`│ branch     istari/service-211/report-format +run        \$1\.92 · ticket \$4\.10 / \$15 +│  $`,
		`│ needs      core#57 in_progress +checkpoint 23:02 slice 2 green +│  $`,
		`╰─+╯  $`,
	}
	for k, w := range want {
		if got := ls[i+k]; !regexp.MustCompile(w).MatchString(got) {
			t.Errorf("ticket panel line %d = %q, want it to match %q", k, got, w)
		}
	}
	if !strings.HasPrefix(ls[i], "  ╭─ Agents ") {
		t.Errorf("the line of the ticket panel's top = %q, want the Agents panel on its left", ls[i])
	}
}

// twoRuns has two busy slots, each with its own ticket and activity.
func twoRuns() tui.AgentsData {
	data := oneBusyOneFree()
	data.Slots[0].Run.Card = reportFormat()
	data.Slots[0].Run.Activity = []tui.Activity{{At: utc(23, 10, 2), Kind: tui.ActivitySay, Text: "reading the report"}}
	data.Slots = append(data.Slots, tui.Slot{Profile: "implementer-2", Run: &tui.SlotRun{
		Ticket: "core#57", Stage: "implement", Detail: "slice 1",
		Started: now.Add(-3 * time.Minute), Lease: 5 * time.Minute, LeaseUntil: now.Add(4 * time.Minute),
		Card:     tui.TicketCard{Title: "Map the export fields", State: "in_progress", Priority: "P2", Size: "S", Attempt: 1, MaxAttempts: 3},
		Activity: []tui.Activity{{At: utc(23, 11, 0), Kind: tui.ActivitySay, Text: "mapping the fields"}},
	}})
	return data
}

func TestJSelectsTheNextRunAndTheRightPanelsShowIt(t *testing.T) {
	t.Parallel()
	m := agentsModel(t, tui.ProfileNoColor, twoRuns())
	for _, step := range []struct {
		key                     string
		ticket, title, activity string
	}{
		{"j", "core#57", "Map the export fields", "mapping the fields"},
		{"k", "service#211", "Use new report format", "reading the report"},
		{"down", "core#57", "Map the export fields", "mapping the fields"},
		{"up", "service#211", "Use new report format", "reading the report"},
	} {
		m = press(m, step.key)
		view := strings.Join(lines(m), "\n")
		for _, want := range []string{"╭─ " + step.ticket + " ", step.title, step.activity} {
			if !strings.Contains(view, want) {
				t.Errorf("after %s the view has no %q:\n%s", step.key, want, view)
			}
		}
	}
}

func TestTheCardOfTheSelectedRunIsFilled(t *testing.T) {
	t.Parallel()
	m := press(agentsModel(t, tui.ProfileTrueColor, twoRuns()), "j")
	ls := strings.Split(m.View(), "\n")
	// surface of istari-dark is #262b36: 38;43;54.
	const fill = "48;2;38;43;54"
	for profile, filled := range map[string]bool{"implementer-1": false, "implementer-2": true} {
		i := lineWith(ls, profile)
		if i < 0 {
			t.Fatalf("the view has no card of %s", profile)
		}
		if got := strings.Contains(ls[i], fill) && strings.Contains(ls[i+1], fill); got != filled {
			t.Errorf("the card of %s is filled = %v, want %v", profile, got, filled)
		}
	}
}

func TestTheFillOfTheSelectedCardCoversTheInnerWidthOfThePanel(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Theme: fillTheme(), Profile: tui.ProfileTrueColor, Height: 40, Agents: twoRuns(), Clock: clock}), "j")
	ls := strings.Split(m.View(), "\n")
	one, idle, two := leftPanelLine(ls, "implementer-1"), leftPanelLine(ls, "planner-1"), leftPanelLine(ls, "implementer-2")
	if one < 0 || idle < 0 || two < 0 {
		t.Fatalf("the Agents panel has not the three slots:\n%s", plain(m.View()))
	}
	cases := map[string]struct {
		line int
		want string
	}{
		"the first card line of the selected run":  {two, bgOfSurface},
		"the second card line of the selected run": {two + 1, bgOfSurface},
		"the blank line before the selected card":  {two - 1, bgOfScreen},
		"the first card line of the other run":     {one, bgOfScreen},
		"the second card line of the other run":    {one + 1, bgOfScreen},
		"the idle slot":                            {idle, bgOfScreen},
	}
	for name, c := range cases {
		if got := paddingBgs(t, ls[c.line]); got != [2]string{c.want, c.want} {
			t.Errorf("the padding of %s %q has the backgrounds %q, want %q", name, plain(ls[c.line]), got, c.want)
		}
	}
}

func TestUnderOneHundredColumnsTheRightPanelsAreHidden(t *testing.T) {
	t.Parallel()
	data := twoRuns()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 30, Width: 99, Agents: data, Clock: clock})
	ls := lines(m)
	view := strings.Join(ls, "\n")
	for _, hidden := range []string{"╭─ service#211 ", "╭─ Activity "} {
		if strings.Contains(view, hidden) {
			t.Errorf("at 99 columns the view has %q, want the right panels hidden:\n%s", hidden, view)
		}
	}
	if top := ls[1]; !regexp.MustCompile(`^  ╭─ Agents ─+ 2 of 3 busy ─╮  $`).MatchString(top) || len([]rune(top)) != 99 {
		t.Errorf("the Agents border = %q, want it over the whole width of 99 columns", top)
	}
}

func TestAtNinetyColumnsEnterOpensTheTicketAndActivityFullScreenAndEscGoesBack(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 30, Width: 90, Agents: twoRuns(), Clock: clock})
	m = press(m, "enter")
	ls := lines(m)
	view := strings.Join(ls, "\n")
	for _, want := range []string{"╭─ service#211 ", "╭─ Activity "} {
		if !strings.Contains(view, want) {
			t.Errorf("after enter the view has no %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "╭─ Agents ") {
		t.Errorf("after enter the view still has the Agents panel:\n%s", view)
	}
	if top := ls[1]; len([]rune(top)) != 90 || !strings.HasSuffix(top, "╮  ") {
		t.Errorf("the ticket border = %q, want it over the whole width of 90 columns", top)
	}
	if back := strings.Join(lines(press(m, "esc")), "\n"); !strings.Contains(back, "╭─ Agents ") {
		t.Errorf("after esc the view has no Agents panel:\n%s", back)
	}
}

func TestAFailedPollIsShownUntilAPollSucceeds(t *testing.T) {
	t.Parallel()
	pollErr := errors.New("istari daemon is not running")
	m := newModel(t, tui.Options{
		Profile: tui.ProfileNoColor, Height: 40, Agents: oneBusyOneFree(), Clock: clock,
		Poll: func() (tui.PollData, error) { return tui.PollData{Agents: oneBusyOneFree()}, pollErr },
	})
	next, _ := m.Update(tui.PollMsg{})
	if got := lines(next.(tui.Model))[1]; !strings.Contains(got, "✗ poll: istari daemon is not running") {
		t.Errorf("after a failed poll the line under the header = %q, want the failure", got)
	}
	pollErr = nil
	next, _ = next.Update(tui.PollMsg{})
	if got := strings.Join(lines(next.(tui.Model)), "\n"); strings.Contains(got, "✗ poll:") {
		t.Errorf("after a poll that succeeded the view still has the failure:\n%s", got)
	}
}

// leaseBar returns the lease bar on the second line of the card of
// implementer-1.
func leaseBar(t *testing.T, m tui.Model) string {
	t.Helper()
	ls := lines(m)
	i := lineWith(ls, "implementer-1")
	if i < 0 {
		t.Fatalf("the view has no card of implementer-1:\n%s", strings.Join(ls, "\n"))
	}
	bar := regexp.MustCompile(`lease ([━─]+) │`).FindStringSubmatch(ls[i+1])
	if bar == nil {
		t.Fatalf("the second card line = %q, want a lease bar", ls[i+1])
	}
	return bar[1]
}

func TestTheLeaseBarDecreasesAndIsFullAgainAfterARenewal(t *testing.T) {
	t.Parallel()
	at := now
	data := oneBusyOneFree()
	data.Slots[0].Run.LeaseUntil = now.Add(5 * time.Minute)
	polled := data
	m := newModel(t, tui.Options{
		Profile: tui.ProfileNoColor, Height: 40, Agents: data,
		Clock: func() time.Time { return at },
		Poll:  func() (tui.PollData, error) { return tui.PollData{Agents: polled}, nil },
	})
	if got, want := leaseBar(t, m), "━━━━━━━━"; got != want {
		t.Errorf("with the full lease left the bar = %q, want %q", got, want)
	}
	at = now.Add(150 * time.Second)
	if got, want := leaseBar(t, m), "━━━━────"; got != want {
		t.Errorf("with half the lease left the bar = %q, want %q", got, want)
	}
	polled = oneBusyOneFree()
	polled.Slots[0].Run.LeaseUntil = at.Add(5 * time.Minute)
	next, _ := m.Update(tui.PollMsg{})
	if got, want := leaseBar(t, next.(tui.Model)), "━━━━━━━━"; got != want {
		t.Errorf("after the renewal the bar = %q, want %q", got, want)
	}
}

// busyRun is oneBusyOneFree with the run id and the ticket of its run.
func busyRun() tui.AgentsData {
	data := oneBusyOneFree()
	data.Slots[0].Run.ID = "r_5e1"
	data.Slots[0].Run.Ref = "gh:acme/service#211"
	return data
}

func actionsModel(t *testing.T, data tui.AgentsData, o tui.Options) tui.Model {
	t.Helper()
	o.Profile, o.Height, o.Agents, o.Clock = tui.ProfileNoColor, 40, data, clock
	return newModel(t, o)
}

func TestSStopsTheSelectedRunAfterY(t *testing.T) {
	t.Parallel()
	d := &decided{}
	m := press(actionsModel(t, busyRun(), tui.Options{Decide: d.decide}), "s")
	if got, want := footerOf(m), "stop the run r_5e1 of service#211?"; !strings.HasPrefix(got, want) {
		t.Fatalf("footer after s = %q, want it to start with %q", got, want)
	}
	if len(d.got) != 0 {
		t.Fatalf("decisions before y = %+v, want none", d.got)
	}
	press(m, "y")
	want := tui.Decision{Action: tui.DecisionStop, Item: tui.WaitingItem{Ticket: "gh:acme/service#211"}, Run: "r_5e1"}
	if len(d.got) != 1 || d.got[0] != want {
		t.Errorf("decisions after y = %+v, want %+v", d.got, want)
	}
}

func TestPOnTheAgentsScreenPausesTheTicketOfTheRunAndUnpausesAPausedOneAfterY(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		hold, question string
		action         tui.DecisionAction
	}{
		"a ticket without a hold": {"", "pause service#211?", tui.DecisionPause},
		"a paused ticket":         {"paused", "unpause service#211?", tui.DecisionResume},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data := busyRun()
			data.Slots[0].Run.Hold = c.hold
			d := &decided{}
			m := press(actionsModel(t, data, tui.Options{Decide: d.decide}), "p")
			if got := footerOf(m); !strings.HasPrefix(got, c.question) {
				t.Fatalf("footer after p = %q, want it to start with %q", got, c.question)
			}
			press(m, "y")
			want := tui.Decision{Action: c.action, Item: tui.WaitingItem{Ticket: "gh:acme/service#211"}}
			if len(d.got) != 1 || d.got[0] != want {
				t.Errorf("decisions after y = %+v, want %+v", d.got, want)
			}
		})
	}
}

func TestARefusedStopShowsTheReasonInTheFooter(t *testing.T) {
	t.Parallel()
	reason := errors.New("invalid_state: run r_5e1 has ended")
	d := &decided{err: reason}
	m := press(actionsModel(t, busyRun(), tui.Options{Decide: d.decide}), "s", "y")
	if got, want := footerOf(m), "✗ "+reason.Error(); !strings.HasPrefix(got, want) {
		t.Errorf("footer = %q, want it to start with %q", got, want)
	}
}

// opened records the URLs that the TUI gives to Options.OpenURL, and
// answers each with err.
type opened struct {
	got []string
	err error
}

func (o *opened) open(url string) error {
	o.got = append(o.got, url)
	return o.err
}

func TestOAndGOnTheAgentsScreenOpenTheTicketAndThePullRequestOfTheRun(t *testing.T) {
	t.Parallel()
	data := busyRun()
	data.Slots[0].Run.URL = "https://github.com/acme/service/issues/211"
	data.Slots[0].Run.PR = "https://github.com/acme/service/pull/230"
	for key, want := range map[string]string{"o": data.Slots[0].Run.URL, "g": data.Slots[0].Run.PR} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			o := &opened{}
			press(actionsModel(t, data, tui.Options{OpenURL: o.open}), key)
			if !slices.Equal(o.got, []string{want}) {
				t.Errorf("opened = %v, want %v", o.got, []string{want})
			}
		})
	}
}

func TestWithoutAPullRequestGOpensNothingAndAFailedOpenShowsInTheFooter(t *testing.T) {
	t.Parallel()
	data := busyRun()
	data.Slots[0].Run.URL = "https://github.com/acme/service/issues/211"
	o := &opened{err: errors.New("open: no browser")}
	m := press(actionsModel(t, data, tui.Options{OpenURL: o.open}), "g")
	if len(o.got) != 0 {
		t.Errorf("opened after g = %v, want nothing", o.got)
	}
	m = press(m, "o")
	if got, want := footerOf(m), "✗ open: no browser"; !strings.HasPrefix(got, want) {
		t.Errorf("footer after o = %q, want it to start with %q", got, want)
	}
}

func TestLShowsTheFullLogOfTheRunFullScreenAndEscClosesIt(t *testing.T) {
	t.Parallel()
	var asked []string
	var log []string
	for i := range 60 {
		log = append(log, "▸ step "+strconv.Itoa(i))
	}
	runLog := func(run string) ([]string, error) {
		asked = append(asked, run)
		return log, nil
	}
	m := press(actionsModel(t, busyRun(), tui.Options{RunLog: runLog}), "l")
	if !slices.Equal(asked, []string{"r_5e1"}) {
		t.Fatalf("RunLog was asked for %v, want [r_5e1]", asked)
	}
	view := strings.Join(lines(m), "\n")
	for _, want := range []string{"Log r_5e1", "▸ step 0 ", "▸ step 1 "} {
		if !strings.Contains(view, want) {
			t.Errorf("the view after l has no %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Agents ─") {
		t.Errorf("the view after l still shows the Agents panel:\n%s", view)
	}
	scrolled := strings.Join(lines(press(m, "j")), "\n")
	if strings.Contains(scrolled, "▸ step 0 ") || !strings.Contains(scrolled, "▸ step 1 ") {
		t.Errorf("the view after j does not start at step 1:\n%s", scrolled)
	}
	if closed := strings.Join(lines(press(m, "esc")), "\n"); !strings.Contains(closed, "Agents ─") {
		t.Errorf("the view after esc has no Agents panel:\n%s", closed)
	}
}

func TestAFailedRunLogShowsInTheFooter(t *testing.T) {
	t.Parallel()
	runLog := func(string) ([]string, error) { return nil, errors.New("not_found: run r_5e1") }
	m := press(actionsModel(t, busyRun(), tui.Options{RunLog: runLog}), "l")
	if got, want := footerOf(m), "✗ not_found: run r_5e1"; !strings.HasPrefix(got, want) {
		t.Errorf("footer = %q, want it to start with %q", got, want)
	}
}

func TestEscAfterSStopsNothing(t *testing.T) {
	t.Parallel()
	d := &decided{}
	m := press(actionsModel(t, busyRun(), tui.Options{Decide: d.decide}), "s", "esc", "y")
	if len(d.got) != 0 {
		t.Errorf("decisions = %+v, want none", d.got)
	}
	if got, want := footerOf(m), " ⏎  ticket"; !strings.HasPrefix(got, want) {
		t.Errorf("footer = %q, want the key hints %q", got, want)
	}
}
