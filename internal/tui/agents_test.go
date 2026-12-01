package tui_test

import (
	"regexp"
	"slices"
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
			ID: "r_1", Ticket: "service#211", Stage: "implement", Detail: "slice 3",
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
