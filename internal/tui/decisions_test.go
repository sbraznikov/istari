package tui_test

import (
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tui"
)

// specChange is the text of the spec approval of the new
// docs/tui/decisions.png.
const specChange = "spec approval: docs/design.md\n- 7.4: the merge waits for the checks of the merge queue."

// waitingItems are the items of the new docs/tui/decisions.png: a spec
// approval and a question, three pull requests and a hold.
func waitingItems() []tui.WaitingItem {
	return []tui.WaitingItem{
		{Kind: tui.WaitingQuestion, Ticket: "gh:acme/service#205", Title: "Merge through the queue", Question: "q1", Spec: true, Text: specChange, Age: 5 * time.Hour},
		{Kind: tui.WaitingQuestion, Ticket: "gh:acme/service#209", Title: "Rate limits", Question: "q2", Text: "Rate limit key: tenant or API key?", Age: 3 * time.Hour},
		{Kind: tui.WaitingPullRequest, Ticket: "gh:acme/service#190", Title: "Retry webhook delivery", PR: "https://github.com/acme/service/pull/482", Refusal: "the change touches migrations/", Age: 6 * time.Hour},
		{Kind: tui.WaitingPullRequest, Ticket: "gh:acme/core#55", Title: "Drop legacy codec", PR: "https://github.com/acme/core/pull/91", Refusal: "size L is above auto_merge_max_size M", Age: 2 * time.Hour},
		{Kind: tui.WaitingPullRequest, Ticket: "gh:acme/service#187", Title: "Paginate invoices", PR: "https://github.com/acme/service/pull/479", Refusal: "risk high", Age: time.Hour},
		{Kind: tui.WaitingHold, Ticket: "gh:acme/service#177", Title: "Export to CSV", Hold: "budget_exceeded", Age: 9 * time.Hour},
	}
}

// decisionsScreen is the TUI on the Decisions tab with items as the items
// of the project billing, 160 columns wide and 30 lines high.
func decisionsScreen(t *testing.T, items []tui.WaitingItem, o tui.Options) tui.Model {
	t.Helper()
	st := billing()
	st.Waiting = items
	o.Profile, o.Projects, o.Height = tui.ProfileNoColor, []tui.Status{st}, 30
	return press(newModel(t, o), "3")
}

// left is the part of each line of the view in the left panel: before
// column 54.
func left(m tui.Model) []string {
	var out []string
	for _, l := range lines(m)[1:] {
		r := []rune(l)
		out = append(out, strings.TrimRight(string(r[:min(len(r), 54)]), " "))
	}
	return out
}

func TestTheDecisionsScreenShowsTheGroupsWithCountsAndAges(t *testing.T) {
	t.Parallel()
	m := decisionsScreen(t, waitingItems(), tui.Options{})
	want := []string{
		"  ╭─ Waiting for you ────────────────────── 6 items ─╮",
		"  │ ◆ QUESTIONS                                    2 │",
		"  │ service#205 spec                              5h │",
		"  │ Merge through the queue                          │",
		"  │ service#209                                   3h │",
		"  │ Rate limit key: tenant or API key?               │",
		"  │                                                  │",
		"  │ ◆ PULL REQUESTS                                3 │",
		"  │ service#190 PR #482                           6h │",
		"  │ Retry webhook delivery                           │",
		"  │ core#55 PR #91                                2h │",
		"  │ Drop legacy codec                                │",
		"  │ service#187 PR #479                           1h │",
		"  │ Paginate invoices                                │",
		"  │                                                  │",
		"  │ ◆ HOLDS                                        1 │",
		"  │ service#177                                   9h │",
		"  │ budget_exceeded                                  │",
	}
	got := left(m)
	for i, w := range want {
		if got[i] != w {
			t.Errorf("left line %d =\n%q, want\n%q", i, got[i], w)
		}
	}
	if header := lines(m)[0]; !strings.Contains(header, " 3 Decisions 6 ") {
		t.Errorf("header = %q, want the Decisions tab with the number 6", header)
	}
}

func TestTheDecisionsTabNumberIsTheSumOfTheGroups(t *testing.T) {
	t.Parallel()
	items := waitingItems()[1:4] // a question and two pull requests
	m := decisionsScreen(t, items, tui.Options{})
	if header := lines(m)[0]; !strings.Contains(header, " 3 Decisions 3 ") {
		t.Errorf("header = %q, want the Decisions tab with the number 3", header)
	}
	if got := left(m)[0]; !strings.Contains(got, " 3 items ") {
		t.Errorf("panel title = %q, want 3 items", got)
	}
}

// right is the text of the right panel: the part of each body line after
// column 56, without the borders.
func right(m tui.Model) string {
	var out []string
	for _, l := range lines(m)[1:] {
		r := []rune(l)
		if len(r) <= 56 {
			continue
		}
		out = append(out, strings.Trim(string(r[56:]), " │╭╮╰╯─"))
	}
	return strings.Join(out, "\n")
}

// inOrder checks that text has each of want, in this order.
func inOrder(t *testing.T, text string, want ...string) {
	t.Helper()
	rest := text
	for _, w := range want {
		i := strings.Index(rest, w)
		if i < 0 {
			t.Errorf("the panel has no %q after the text before it:\n%s", w, text)
			return
		}
		rest = rest[i+len(w):]
	}
}

func TestThePreviewShowsTheSelectedItem(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		down int
		want []string
	}{
		{"a spec approval shows the spec change", 0, []string{
			"Spec approval", "service#205", "Merge through the queue", "waiting 5h",
			"SPEC CHANGE", "spec approval: docs/design.md", "- 7.4: the merge waits for the checks of the merge queue.",
		}},
		{"a question shows its text", 1, []string{
			"Question", "service#209", "Rate limits", "waiting 3h",
			"QUESTION", "Rate limit key: tenant or API key?",
		}},
		{"a pull request shows the summary and the auto-merge reason", 2, []string{
			"Pull request", "service#190", "Retry webhook delivery", "waiting 6h",
			"PULL REQUEST", "https://github.com/acme/service/pull/482",
			"AUTO-MERGE", "the change touches migrations/",
		}},
		{"a hold shows its reason and the command that lifts it", 5, []string{
			"Hold", "service#177", "Export to CSV", "waiting 9h",
			"HOLD", "budget_exceeded", "the ticket budget is used up",
			"LIFT WITH", "istari ticket unhold gh:acme/service#177",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := decisionsScreen(t, waitingItems(), tui.Options{})
			for range c.down {
				m = press(m, "j")
			}
			inOrder(t, right(m), c.want...)
		})
	}
}

// decided records the decisions that the TUI gives to Options.Decide, and
// answers each with statuses and err.
type decided struct {
	got      []tui.Decision
	statuses []tui.Status
	err      error
}

func (d *decided) decide(dec tui.Decision) ([]tui.Status, error) {
	d.got = append(d.got, dec)
	return d.statuses, d.err
}

func TestAnAnswerIsALineInTheFooterThatYConfirms(t *testing.T) {
	t.Parallel()
	d := &decided{}
	m := decisionsScreen(t, waitingItems(), tui.Options{Decide: d.decide})
	m = press(m, "j", "a", "API", " ", "key")
	if got, want := footerOf(m), "answer service#209: API key"; !strings.HasPrefix(got, want) {
		t.Fatalf("footer while typing = %q, want it to start with %q", got, want)
	}
	m = press(m, "enter")
	if got, want := footerOf(m), `answer service#209 with "API key"?`; !strings.HasPrefix(got, want) {
		t.Fatalf("footer after enter = %q, want it to start with %q", got, want)
	}
	if len(d.got) != 0 {
		t.Fatalf("decisions before y = %+v, want none", d.got)
	}
	press(m, "y")
	want := tui.Decision{Action: tui.DecisionAnswer, Item: waitingItems()[1], Text: "API key"}
	if len(d.got) != 1 || d.got[0] != want {
		t.Fatalf("decisions after y = %+v, want %+v", d.got, want)
	}
}

func TestEscInTheTextOrInTheConfirmationChangesNothing(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"in the text":         {"j", "a", "API key", "esc"},
		"in the confirmation": {"j", "a", "API key", "enter", "esc"},
	}
	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			m := press(decisionsScreen(t, waitingItems(), tui.Options{Decide: d.decide}), keys...)
			if got, want := footerOf(m), " a  approve"; !strings.HasPrefix(got, want) {
				t.Errorf("footer after esc = %q, want the key hints %q", got, want)
			}
			press(m, "y")
			if len(d.got) != 0 {
				t.Errorf("decisions = %+v, want none", d.got)
			}
		})
	}
}
