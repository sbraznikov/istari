package tui_test

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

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
		{Kind: tui.WaitingPullRequest, Ticket: "gh:acme/service#190", Title: "Retry webhook delivery", Gate: "s_0123456789_r1_approve", PR: "https://github.com/acme/service/pull/482", Refusal: "the change touches migrations/", Age: 6 * time.Hour},
		{Kind: tui.WaitingPullRequest, Ticket: "gh:acme/core#55", Title: "Drop legacy codec", Gate: "s_1123456789_r1_approve", PR: "https://github.com/acme/core/pull/91", Refusal: "size L is above auto_merge_max_size M", Age: 2 * time.Hour},
		{Kind: tui.WaitingPullRequest, Ticket: "gh:acme/service#187", Title: "Paginate invoices", Gate: "s_2123456789_r1_approve", PR: "https://github.com/acme/service/pull/479", Refusal: "risk high", Age: time.Hour},
		{Kind: tui.WaitingHold, Ticket: "gh:acme/service#177", Title: "Export to CSV", Hold: "budget_exceeded", Age: 9 * time.Hour},
	}
}

// decisionsScreen is the TUI on the Decisions tab with items as the items
// of the project billing, 160 columns wide and 30 lines high.
func decisionsScreen(t *testing.T, items []tui.WaitingItem, o tui.Options) tui.Model {
	t.Helper()
	st := billing()
	st.Waiting = items
	seen := map[string]bool{}
	for _, item := range items {
		if seen[item.Ticket] {
			continue
		}
		seen[item.Ticket] = true
		row := tui.TicketRow{Ref: item.Ticket, Title: item.Title, URL: item.URL, State: "planning", Hold: item.Hold}
		row.WorkState.PR = item.PR
		st.Tickets = append(st.Tickets, row)
	}
	o.Profile, o.Projects, o.Height = tui.ProfileNoColor, []tui.Status{st}, 30
	return newModel(t, o)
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

func TestTheBoardShowsDecisionTicketsWithCountsAndAges(t *testing.T) {
	t.Parallel()
	m := decisionsScreen(t, waitingItems(), tui.Options{})
	if header := lines(m)[0]; !strings.Contains(header, "Needs you 6") {
		t.Errorf("header = %q, want six tickets that need the operator", header)
	}
	for i, item := range waitingItems() {
		view := plain(press(m, "/", item.Ticket, "enter").View())
		for _, want := range []string{item.Title, []string{"5h", "3h", "6h", "2h", "1h", "9h"}[i]} {
			if !strings.Contains(view, want) {
				t.Errorf("decision card omits %q:\n%s", want, view)
			}
		}
	}
}

func TestTheNeedsYouCountIncludesQuestionsAndApprovals(t *testing.T) {
	t.Parallel()
	items := waitingItems()[1:4] // a question and two pull requests
	m := decisionsScreen(t, items, tui.Options{})
	if header := lines(m)[0]; !strings.Contains(header, "Needs you 3") {
		t.Errorf("header = %q, want three tickets that need the operator", header)
	}
}

// right is the text of the right panel: the part of each body line after
// column 56, without the borders.
func right(m tui.Model) string {
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 50})
	m = press(next.(tui.Model), "enter")
	var out []string
	for _, l := range lines(m)[1:] {
		r := []rune(l)
		if len(r) < 111 {
			continue
		}
		out = append(out, strings.Trim(string(r[9:111]), " │╭╮╰╯─"))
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
			"service#205", "Merge through the queue", "PENDING · 5h",
			"SPEC CHANGE", "spec approval: docs/design.md", "- 7.4: the merge waits for the checks of the merge queue.",
		}},
		{"a question shows its text", 1, []string{
			"service#209", "Rate limits", "PENDING · 3h",
			"QUESTION", "Rate limit key: tenant or API key?",
		}},
		{"a pull request shows the summary and the auto-merge reason", 2, []string{
			"service#190", "Retry webhook delivery", "PENDING · 6h",
			"PULL REQUEST", "https://github.com/acme/service/pull/482",
			"AUTO-MERGE", "the change touches migrations/",
		}},
		{"a hold shows its reason", 5, []string{
			"service#177", "Export to CSV", "PENDING · 9h",
			"HOLD", "budget_exceeded", "the ticket budget is used up",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := decisionsScreen(t, []tui.WaitingItem{waitingItems()[c.down]}, tui.Options{})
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
	m := decisionsScreen(t, []tui.WaitingItem{waitingItems()[1]}, tui.Options{Decide: d.decide})
	m = press(m, "a", "API", " ", "key")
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

func TestRaisingTheSizeNeedsTextAndConfirmation(t *testing.T) {
	t.Parallel()
	d := &decided{}
	m := decisionsScreen(t, []tui.WaitingItem{budgetHold}, tui.Options{Decide: d.decide})
	m = press(m, "b", "M")
	if got := footerOf(m); !strings.HasPrefix(got, "new size of service#177: M") {
		t.Fatalf("footer = %q, want the new size input", got)
	}
	m = press(m, "enter")
	if got := footerOf(m); !strings.HasPrefix(got, "raise the size of service#177 to M?") {
		t.Fatalf("footer = %q, want the size confirmation", got)
	}
	if len(d.got) != 0 {
		t.Fatalf("decisions before y = %v, want none", d.got)
	}
	press(m, "y")
	if len(d.got) != 1 || d.got[0] != (tui.Decision{Action: tui.DecisionRaiseSize, Text: "M", Item: budgetHold}) {
		t.Fatalf("decisions = %v, want size M for the budget hold", d.got)
	}
}

// The items of one kind each, as the actions use them.
var (
	specItem     = waitingItems()[0]
	questionItem = waitingItems()[1]
	prItem       = waitingItems()[2]
	budgetHold   = waitingItems()[5]
	attemptsHold = tui.WaitingItem{Kind: tui.WaitingHold, Ticket: "gh:acme/service#178", Title: "Import from CSV", Hold: "attempts_exhausted", Age: time.Hour}
	pausedHold   = tui.WaitingItem{Kind: tui.WaitingHold, Ticket: "gh:acme/service#179", Title: "Export to XLSX", Hold: "paused", Age: time.Hour}
)

func TestEachKeyGivesTheDecisionOfItsItemKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		item tui.WaitingItem
		keys []string
		want tui.Decision
	}{
		{"a approves a spec change", specItem, []string{"a", "y"}, tui.Decision{Action: tui.DecisionApprove, Item: specItem}},
		{"r rejects a spec change with a reason", specItem, []string{"r", "too wide", "enter", "y"}, tui.Decision{Action: tui.DecisionReject, Item: specItem, Text: "too wide"}},
		{"a approves a pull request", prItem, []string{"a", "y"}, tui.Decision{Action: tui.DecisionApprove, Item: prItem}},
		{"r rejects a pull request with a reason", prItem, []string{"r", "flaky", "enter", "y"}, tui.Decision{Action: tui.DecisionReject, Item: prItem, Text: "flaky"}},
		{"u lifts a hold", budgetHold, []string{"u", "y"}, tui.Decision{Action: tui.DecisionUnhold, Item: budgetHold}},
		{"U lifts a budget hold with the budget spent", budgetHold, []string{"U", "y"}, tui.Decision{Action: tui.DecisionUnholdAnyway, Item: budgetHold}},
		{"t retries attempts_exhausted", attemptsHold, []string{"t", "y"}, tui.Decision{Action: tui.DecisionRetry, Item: attemptsHold}},
		{"r resumes paused", pausedHold, []string{"r", "y"}, tui.Decision{Action: tui.DecisionResume, Item: pausedHold}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			press(decisionsScreen(t, []tui.WaitingItem{c.item}, tui.Options{Decide: d.decide}), c.keys...)
			if len(d.got) != 1 || d.got[0] != c.want {
				t.Errorf("decisions = %+v, want %+v", d.got, c.want)
			}
		})
	}
}

func TestAReasonIsNeededBeforeTheConfirmation(t *testing.T) {
	t.Parallel()
	m := press(decisionsScreen(t, []tui.WaitingItem{prItem}, tui.Options{}), "r", " ", "enter")
	if got, want := footerOf(m), "reason to return service#190 for rework:"; !strings.HasPrefix(got, want) {
		t.Errorf("footer after enter without a reason = %q, want the text input %q", got, want)
	}
}

func TestAKeyThatDoesNotFitTheItemKindDoesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		item tui.WaitingItem
		key  string
	}{
		{"r on a question", questionItem, "r"},
		{"u on a pull request", prItem, "u"},
		{"t on a budget hold", budgetHold, "t"},
		{"b on a paused hold", pausedHold, "b"},
		{"b on an attempts hold", attemptsHold, "b"},
		{"U on a paused hold", pausedHold, "U"},
		{"r on attempts_exhausted", attemptsHold, "r"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			m := press(decisionsScreen(t, []tui.WaitingItem{c.item}, tui.Options{Decide: d.decide}), c.key)
			if got, want := footerOf(m), " ⏎  ticket"; !strings.HasPrefix(got, want) {
				t.Errorf("footer = %q, want the key hints %q", got, want)
			}
			press(m, "y")
			if len(d.got) != 0 {
				t.Errorf("decisions = %+v, want none", d.got)
			}
		})
	}
}

func TestAPullRequestWithoutAGateIsNotDecidedAndTheFooterSaysItWaitsForTheMerge(t *testing.T) {
	t.Parallel()
	approved := prItem
	approved.Gate = ""
	cases := map[string][]string{
		"a": {"a", "y"},
		"r": {"r", "flaky", "enter", "y"},
	}
	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			m := press(decisionsScreen(t, []tui.WaitingItem{approved}, tui.Options{Decide: d.decide}), keys[0])
			if got, want := footerOf(m), "✗ the pull request is approved already; it waits for the merge"; !strings.HasPrefix(got, want) {
				t.Errorf("footer after %s = %q, want it to start with %q", name, got, want)
			}
			press(m, keys[1:]...)
			if len(d.got) != 0 {
				t.Errorf("decisions = %+v, want none", d.got)
			}
		})
	}
}

func TestARefusedDecisionShowsTheReasonInTheFooterAndChangesNothing(t *testing.T) {
	t.Parallel()
	reason := errors.New("invalid_state: ticket gh:acme/service#177 is held for budget_exceeded: raise its size first, or use --anyway")
	d := &decided{err: reason}
	m := press(decisionsScreen(t, waitingItems(), tui.Options{Decide: d.decide}), "/", "#177", "enter")
	body := func(m tui.Model) []string { ls := lines(m); return ls[1 : len(ls)-1] }
	before := body(m)
	m = press(m, "u", "y")
	if got, want := footerOf(m), "✗ "+reason.Error(); !strings.HasPrefix(got, want) {
		t.Errorf("footer = %q, want it to start with %q", got, want)
	}
	if got := body(m); !slices.Equal(got, before) {
		t.Errorf("the items after the refusal =\n%s\nwant them unchanged\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
	}
	if got, want := footerOf(press(m, "j")), "/ #177"; !strings.HasPrefix(got, want) {
		t.Errorf("footer after the next key = %q, want the key hints %q", got, want)
	}
}

func TestADecisionShowsTheItemsOfTheDaemonAfterIt(t *testing.T) {
	t.Parallel()
	after := billing()
	after.Waiting = waitingItems()[:5] // the hold is lifted
	d := &decided{statuses: []tui.Status{after}}
	m := press(decisionsScreen(t, waitingItems(), tui.Options{Decide: d.decide}), "/", "#177", "enter", "u", "y")
	if header := lines(m)[0]; !strings.Contains(header, "Needs you 5") {
		t.Errorf("header = %q, want five tickets that need the operator", header)
	}
}

func TestThePanelScrollsSoThatTheSelectedItemStaysInIt(t *testing.T) {
	t.Parallel()
	var items []tui.WaitingItem
	keys := []string{}
	for i := range 20 {
		items = append(items, tui.WaitingItem{Kind: tui.WaitingHold, Ticket: "gh:acme/service#" + strconv.Itoa(300+i), Hold: "paused", Age: time.Hour})
		keys = append(keys, "j")
	}
	m := press(decisionsScreen(t, items, tui.Options{}), keys...)
	if got := strings.Join(left(m), "\n"); !strings.Contains(got, "service#319 ") {
		t.Errorf("the panel does not show the selected last item service#319:\n%s", got)
	}
}

func TestGOpensThePullRequestInTheBrowser(t *testing.T) {
	t.Parallel()
	var opened []string
	open := func(url string) error {
		opened = append(opened, url)
		return nil
	}
	press(decisionsScreen(t, []tui.WaitingItem{prItem}, tui.Options{OpenURL: open}), "g")
	if want := []string{prItem.PR}; !slices.Equal(opened, want) {
		t.Errorf("opened = %v, want %v", opened, want)
	}
}

func TestOOpensTheTicketOfTheItemInTheTracker(t *testing.T) {
	t.Parallel()
	item := pausedHold
	item.URL = "https://github.com/acme/service/issues/179"
	var opened []string
	open := func(url string) error {
		opened = append(opened, url)
		return nil
	}
	press(decisionsScreen(t, []tui.WaitingItem{item}, tui.Options{OpenURL: open}), "o")
	if want := []string{item.URL}; !slices.Equal(opened, want) {
		t.Errorf("opened = %v, want %v", opened, want)
	}
}

func TestEscInTheTextOrInTheConfirmationChangesNothing(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"in the text":              {"/", "#209", "enter", "a", "API key", "esc"},
		"in the confirmation":      {"/", "#209", "enter", "a", "API key", "enter", "esc"},
		"in the size":              {"/", "#177", "enter", "b", "M", "esc"},
		"in the size confirmation": {"/", "#177", "enter", "b", "M", "enter", "esc"},
	}
	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			m := press(decisionsScreen(t, waitingItems(), tui.Options{Decide: d.decide}), keys...)
			if got, want := footerOf(m), "/ #"; !strings.HasPrefix(got, want) {
				t.Errorf("footer after esc = %q, want the board search %q", got, want)
			}
			press(m, "y")
			if len(d.got) != 0 {
				t.Errorf("decisions = %+v, want none", d.got)
			}
		})
	}
}

// fillTheme is signalTheme with a surface of its own color, so that a
// filled column is told from a column on the screen background.
func fillTheme() tui.Theme {
	th := signalTheme()
	th.Colors[tui.RoleSurface] = "#808080"
	return th
}

// The backgrounds of fillTheme in ProfileTrueColor.
const (
	bgOfSurface = "48;2;128;128;128"
)

// sgrOrRuneRe matches an SGR sequence or a rune.
var sgrOrRuneRe = regexp.MustCompile("\x1b\\[([0-9;]*)m|.")

// bgAt returns the true color background of the rune at column col of a
// rendered line, as "48;2;r;g;b", or "" without a background.
func bgAt(line string, col int) string {
	bg, at := "", 0
	for _, m := range sgrOrRuneRe.FindAllStringSubmatch(line, -1) {
		if !strings.HasPrefix(m[0], "\x1b") {
			if at == col {
				return bg
			}
			at++
			continue
		}
		ps := strings.Split(m[1], ";")
		for i := 0; i < len(ps); i++ {
			switch {
			case ps[i] == "" || ps[i] == "0" || ps[i] == "49":
				bg = ""
			case ps[i] == "48" && i+4 < len(ps) && ps[i+1] == "2":
				bg = strings.Join(ps[i:i+5], ";")
				i += 4
			case ps[i] == "38" && i+4 < len(ps) && ps[i+1] == "2":
				i += 4
			}
		}
	}
	return ""
}

// paddingBgs returns the backgrounds of the column after the first
// border "│" of line and of the column before the second.
func paddingBgs(t *testing.T, line string) [2]string {
	t.Helper()
	r := []rune(plain(line))
	if len(r) > 1 && (r[0] == '╭' || r[0] == '╰') {
		return [2]string{bgAt(line, 1), bgAt(line, len(r)-2)}
	}
	first := slices.Index(r, '│')
	if first < 0 {
		return [2]string{bgAt(line, 0), bgAt(line, len(r)-1)}
	}
	if first < 0 || slices.Index(r[first+1:], '│') < 0 {
		t.Fatalf("the line %q has no two borders", plain(line))
	}
	second := first + 1 + slices.Index(r[first+1:], '│')
	return [2]string{bgAt(line, first+1), bgAt(line, second-1)}
}

// leftPanelLine returns the index of the first body line of the left panel
// in ls that holds text, or -1.
func leftPanelLine(ls []string, text string) int {
	return slices.IndexFunc(ls, func(l string) bool {
		return strings.Contains(plain(l), text)
	})
}

func TestTheFillOfTheSelectedItemCoversTheInnerWidthOfThePanel(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Waiting = waitingItems()
	st.Tickets = []tui.TicketRow{{Ref: "gh:acme/service#205", State: "planning"}, {Ref: "gh:acme/service#209", State: "planning"}}
	m := press(newModel(t, tui.Options{Width: 100, Theme: fillTheme(), Profile: tui.ProfileTrueColor, Projects: []tui.Status{st}, Height: 30}), "3", "j")
	ls := strings.Split(m.View(), "\n")
	for ticket, want := range map[string]string{"service#209": bgOfSurface, "service#205": bgOfSurface} {
		i := leftPanelLine(ls, ticket)
		if i < 0 {
			t.Fatalf("the view has no item %s", ticket)
		}
		for _, l := range ls[i : i+2] {
			if got := paddingBgs(t, l); got != [2]string{want, want} {
				t.Errorf("the padding of the line %q has the backgrounds %q, want %q", plain(l), got, want)
			}
		}
	}
}

// markdownTheme gives the roles of the Markdown highlighting each a color
// of its own (spec sections 10.3, 10.5).
func markdownTheme() tui.Theme {
	th := signalTheme()
	th.Colors[tui.RoleTextDim] = "#808080"
	th.Colors[tui.RoleInfo] = "#0000ff"
	th.Colors[tui.RoleAccent] = "#ff8000"
	return th
}

// markdownRoles names the foreground colors of markdownTheme.
var markdownRoles = map[string]string{
	"38;2;255;255;255": "text", "38;2;128;128;128": "text_dim", "38;2;0;0;255": "info", "38;2;0;255;255": "border",
}

// markup writes a rendered line as its text with the style before each
// change of it: "{text}", "{info}" or, for bold, "{text+b}".
func markup(line string) string {
	var b strings.Builder
	fg, bold, last := "", false, ""
	for _, m := range sgrOrRuneRe.FindAllStringSubmatch(line, -1) {
		if !strings.HasPrefix(m[0], "\x1b") {
			style := "{" + cmp.Or(markdownRoles[fg], fg) + "}"
			if bold {
				style = strings.TrimSuffix(style, "}") + "+b}"
			}
			if style != last {
				b.WriteString(style)
				last = style
			}
			b.WriteString(m[0])
			continue
		}
		ps := strings.Split(m[1], ";")
		for i := 0; i < len(ps); i++ {
			switch {
			case ps[i] == "" || ps[i] == "0":
				fg, bold = "", false
			case ps[i] == "1":
				bold = true
			case ps[i] == "22":
				bold = false
			case ps[i] == "39":
				fg = ""
			case (ps[i] == "38" || ps[i] == "48") && i+4 < len(ps) && ps[i+1] == "2":
				if ps[i] == "38" {
					fg = strings.Join(ps[i:i+5], ";")
				}
				i += 4
			}
		}
	}
	return b.String()
}

// markdownPanel is the markup of each line of the right panel of a
// Decisions screen with markdownTheme in ProfileTrueColor, where item is
// the selected item.
func markdownPanel(t *testing.T, item tui.WaitingItem) []string {
	t.Helper()
	st := billing()
	st.Waiting = []tui.WaitingItem{item}
	st.Tickets = []tui.TicketRow{{Ref: item.Ticket, Title: item.Title, State: "planning"}}
	m := press(newModel(t, tui.Options{Theme: markdownTheme(), Profile: tui.ProfileTrueColor, Projects: []tui.Status{st}, Width: 120, Height: 40}), "enter")
	var out []string
	for _, l := range strings.Split(m.View(), "\n")[1:] {
		out = append(out, markup(l))
	}
	return out
}

// hasLine checks that one of the lines has want.
func hasLine(t *testing.T, lines []string, want string) {
	t.Helper()
	for _, l := range lines {
		if strings.Contains(l, want) {
			return
		}
	}
	t.Errorf("the lines of the panel are:\n%s\nnone has\n%s", strings.Join(lines, "\n"), want)
}

func TestATermInBackticksOfASpecChangeIsInTheInfoColor(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "spec approval: docs/design.md\nA failed pull request goes back to `in_progress` and waits."
	hasLine(t, markdownPanel(t, item), "{border}│{text} A failed pull request goes back to {info}`in_progress`{text} and waits. ")
}

func TestABacktickSpanThatThePanelWrapsIsInTheInfoColorOnBothLines(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "The merge queue runs the checks and then the TUI shows `the pull request goes back to in_progress and waits for the next round` here."
	got := markdownPanel(t, item)
	hasLine(t, got, "{border}│{text} The merge queue runs the checks and then the TUI shows {info}`the pull request goes back to in_progress{text}  {border}│")
	hasLine(t, got, "{border}│{text} {info}and waits for the next round`{text} here. ")
}

func TestAHeadingLineIsBoldOnAllItsWrappedLines(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "## The merge waits for the checks of the merge queue and a pull request that fails them goes back to `in_progress`"
	got := markdownPanel(t, item)
	hasLine(t, got, "{border}│{text} {text+b}## The merge waits for the checks of the merge queue and a pull request that fails them goes back{text}  {border}│")
	hasLine(t, got, "{border}│{text} {text+b}to {info+b}`in_progress`{text} ")
}

func TestWithoutColorsAHeadingLineStaysBold(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "# Merge queue"
	st := billing()
	st.Waiting = []tui.WaitingItem{item}
	st.Tickets = []tui.TicketRow{{Ref: item.Ticket, Title: item.Title, State: "planning"}}
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Height: 30}), "enter")
	var got []string
	for _, l := range strings.Split(m.View(), "\n")[1:] {
		got = append(got, markup(l))
	}
	hasLine(t, got, "{+b}# Merge queue{}")
}

func TestAListSignAndAQuoteSignAreInTheTextDimColor(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "- 4.9: the merge waits\n* the daemon reads it\n12. first step\n>> a quote"
	got := markdownPanel(t, item)
	hasLine(t, got, "{border}│{text} {text_dim}-{text} 4.9: the merge waits ")
	hasLine(t, got, "{border}│{text} {text_dim}*{text} the daemon reads it ")
	hasLine(t, got, "{border}│{text} {text_dim}12.{text} first step ")
	hasLine(t, got, "{border}│{text} {text_dim}>>{text} a quote ")
}

func TestATableSeparatorIsInTheBorderColorOutsideBackticks(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "| key | value |\n| `a|b` | M |\nthe text a | b"
	got := markdownPanel(t, item)
	hasLine(t, got, "{border}│{text} {border}|{text} key {border}|{text} value {border}|{text} ")
	hasLine(t, got, "{border}│{text} {border}|{text} {info}`a|b`{text} {border}|{text} M {border}|{text} ")
	hasLine(t, got, "{border}│{text} the text a | b ")
}

func TestAQuestionAndAPullRequestSummaryShowABacktickTermInTheInfoColor(t *testing.T) {
	t.Parallel()
	q := questionItem
	q.Text = "Rate limit key: `tenant` or API key?"
	hasLine(t, markdownPanel(t, q), "{border}│{text} Rate limit key: {info}`tenant`{text} or API key? ")
	pr := prItem
	pr.PR = "Retry the `webhook` delivery"
	pr.Refusal = "the change touches `migrations/`"
	got := markdownPanel(t, pr)
	hasLine(t, got, "{border}│{text} Retry the {info}`webhook`{text} delivery ")
	hasLine(t, got, "{border}│{text} the change touches `migrations/`{}")
}

func TestTheSectionsOfAHoldStayInTheTextColor(t *testing.T) {
	t.Parallel()
	hold := budgetHold
	hold.Hold = "`budget_exceeded`"
	got := markdownPanel(t, hold)
	hasLine(t, got, "{border}│{text} `budget_exceeded`{}")
	if strings.Contains(strings.Join(got, "\n"), "istari ticket unhold") {
		t.Error("hold contains a command")
	}
}

func TestWithoutColorsAMarkdownSpecChangeHasTheWrappedLinesOfItsText(t *testing.T) {
	t.Parallel()
	item := specItem
	item.Text = "# Merge queue\n" +
		"- 4.9: the merge waits for the checks of the merge queue; a pull request that fails them goes back to `in_progress` and waits.\n" +
		"* the daemon reads `merge_queue` from the config\n" +
		"1. first step\n" +
		"> a quote of the ticket\n" +
		"| key | value |\n" +
		"|---|---|\n" +
		"| `size` | M |"
	got := right(decisionsScreen(t, []tui.WaitingItem{item}, tui.Options{}))
	inOrder(t, got,
		"SPEC CHANGE\n"+
			"# Merge queue\n"+
			"- 4.9: the merge waits for the checks of the merge queue; a pull request that fails them goes back\n"+
			"to `in_progress` and waits.\n"+
			"* the daemon reads `merge_queue` from the config\n"+
			"1. first step\n"+
			"> a quote of the ticket\n"+
			"| key | value |\n"+
			"|---|---|\n"+
			"| `size` | M |\n")
}

func TestMultilineAnswerKeepsSourceAndDraftThroughResizeAndRefusal(t *testing.T) {
	t.Parallel()
	item := waitingItems()[1]
	item.Text = "Пример\ncode()\nЕщё?"
	d := &decided{err: errors.New("access denied")}
	m := decisionsScreen(t, []tui.WaitingItem{item}, tui.Options{Decide: d.decide})
	send := func(key tea.KeyType) { next, _ := m.Update(tea.KeyMsg{Type: key}); m = next.(tui.Model) }
	m = press(m, "e", "Ответ", "enter")
	send(tea.KeyTab)
	m = press(m, "down")
	send(tea.KeyEnd)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 42, Height: 16})
	m = next.(tui.Model)
	m = press(m, "c", "да")
	send(tea.KeyCtrlS)
	if len(d.got) != 0 || !strings.Contains(m.View(), "> Пример\n> code()") {
		t.Fatal(m.View())
	}
	m = press(m, "y")
	if len(d.got) != 1 || d.got[0].Text != "Ответ\n> Пример\n> code()\n\n**Comment** да" || d.got[0].Item != item || !strings.Contains(m.View(), "access denied") || !strings.Contains(m.View(), "Ответ") {
		t.Fatalf("%+v %s", d.got, m.View())
	}
	m = press(m, "esc", "esc", "e")
	send(tea.KeyCtrlS)
	press(m, "y", "esc")
	if len(d.got) != 1 {
		t.Fatal("empty draft sent")
	}
}
