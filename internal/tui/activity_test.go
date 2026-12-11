package tui_test

import (
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/tui"
)

// utc is a time of the activity of docs/tui/agents.png.
func utc(h, m, s int) time.Time { return time.Date(2026, 12, 1, h, m, s, 0, time.UTC) }

// transcript returns the activity of transcript lines.
func transcript(t *testing.T, lines ...string) []tui.Activity {
	t.Helper()
	var out []tui.Activity
	for _, line := range lines {
		a, ok := tui.ParseActivity([]byte(line))
		if !ok {
			t.Fatalf("the line %s is not an activity", line)
		}
		out = append(out, a)
	}
	return out
}

// exportV2 is the activity of the selected run in docs/tui/agents.png.
func exportV2(t *testing.T) []tui.Activity {
	t.Helper()
	acts := transcript(t,
		`{"kind":"tool_call","tool":"Read","tool_input":{"file_path":"src/report/export.go"},"at":"2026-12-01T23:12:11Z"}`,
		`{"kind":"tool_call","tool":"Edit","tool_input":{"file_path":"src/report/export_test.go","old_string":"","new_string":"a\nb\nc"},"at":"2026-12-01T23:12:14Z"}`,
		`{"kind":"tool_call","tool":"Bash","tool_input":{"command":"go test ./report -run TestExportV2"},"at":"2026-12-01T23:12:31Z"}`,
		`{"kind":"tool_call","tool":"Edit","tool_input":{"file_path":"src/report/export.go","old_string":"x\ny","new_string":"x\nz\nw"},"at":"2026-12-01T23:13:20Z"}`,
		`{"kind":"message","text":"Slice 3 is green. Writing the checkpoint.","at":"2026-12-01T23:13:55Z"}`,
	)
	return append(acts,
		tui.Activity{At: utc(23, 14, 0), Kind: tui.ActivityTest, Text: "unit, vet", Red: true},
		tui.Activity{At: utc(23, 14, 1), Kind: tui.ActivityCheckpoint, Text: "slice 2 green · a41c9e2"},
		tui.Activity{At: utc(23, 14, 2), Kind: tui.ActivityLease, Renewed: 5 * time.Minute},
	)
}

func TestTheActivityPanelShowsOneLinePerEventOfTheSelectedRun(t *testing.T) {
	t.Parallel()
	data := oneBusyOneFree()
	data.Slots[0].Run.Activity = exportV2(t)
	ls := lines(agentsModel(t, tui.ProfileNoColor, data))
	i := lineWith(ls, "╭─ Activity ")
	if i < 0 {
		t.Fatalf("the view has no Activity panel:\n%s", strings.Join(ls, "\n"))
	}
	want := []string{
		`╭─ Activity ─+ ● live ─╮  $`,
		`│ 23:12:11 Read  src/report/export\.go +│  $`,
		`│ 23:12:14 Edit  src/report/export_test\.go \+3 +│  $`,
		`│ 23:12:31 Bash  go test \./report -run TestExportV2 +│  $`,
		`│ 23:13:20 Edit  src/report/export\.go \+3 −2 +│  $`,
		`│ 23:13:55 say   Slice 3 is green\. Writing the checkpoint\. +│  $`,
		`│          ✗     red unit, vet +│  $`,
		`│ ─+ checkpoint · slice 2 green · a41c9e2 ─+ │  $`,
		`│ 23:14:02 lease renewed \+5m ▍ +│  $`,
	}
	for k, w := range want {
		if got := ls[i+k]; !regexp.MustCompile(w).MatchString(got) {
			t.Errorf("activity line %d = %q, want it to match %q", k, got, w)
		}
	}
}

func TestAnActivityLineHasTheTimeOfItsTranscriptLineAndAnOldLineABlankTime(t *testing.T) {
	t.Parallel()
	timed, ok := tui.ParseActivity([]byte(`{"kind":"tool_call","tool":"Read","tool_input":{"file_path":"src/report/export.go"},"at":"2026-12-01T23:12:11Z"}`))
	if !ok || !timed.At.Equal(utc(23, 12, 11)) {
		t.Fatalf("the timed line gives %+v, %v, want an activity at 23:12:11", timed, ok)
	}
	old, ok := tui.ParseActivity([]byte(`{"kind":"message","text":"A line of the old format."}`))
	if !ok || !old.At.IsZero() {
		t.Fatalf("the old line gives %+v, %v, want an activity with no time", old, ok)
	}
	data := oneBusyOneFree()
	data.Slots[0].Run.Activity = []tui.Activity{timed, old}
	ls := lines(agentsModel(t, tui.ProfileNoColor, data))
	i := lineWith(ls, "╭─ Activity ")
	if i < 0 {
		t.Fatalf("the view has no Activity panel:\n%s", strings.Join(ls, "\n"))
	}
	want := []string{
		`│ 23:12:11 Read  src/report/export\.go +│  $`,
		`│          say   A line of the old format\. ▍ +│  $`,
	}
	for k, w := range want {
		if got := ls[i+1+k]; !regexp.MustCompile(w).MatchString(got) {
			t.Errorf("activity line %d = %q, want it to match %q", k, got, w)
		}
	}
}

func TestANewHarnessEventAppearsInTheActivityWithinOneSecond(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		data := oneBusyOneFree()
		polled := data
		m := newModel(t, tui.Options{
			Profile: tui.ProfileNoColor, Height: 40, Agents: data, Clock: clock,
			Poll: func() (tui.PollData, error) { return tui.PollData{Agents: polled}, nil },
		})
		polled = oneBusyOneFree()
		a, _ := tui.ParseActivity([]byte(`{"kind":"tool_call","tool":"Bash","tool_input":{"command":"istari checkpoint \"slice 3 export v2\""},"at":"2026-12-01T23:14:05Z"}`))
		polled.Slots[0].Run.Activity = []tui.Activity{a}

		// The fake clock of the bubble measures how long the tick waits.
		var next tea.Model = m
		cmd := m.Init()
		for range 2 {
			if cmd == nil {
				t.Fatal("the model sends itself no tick")
			}
			start := time.Now()
			msg := cmd()
			if waited := time.Since(start); waited > time.Second {
				t.Errorf("the tick came after %v, want at most 1s", waited)
			}
			next, cmd = next.Update(msg)
		}
		if view := strings.Join(lines(next.(tui.Model)), "\n"); !strings.Contains(view, `23:14:05 Bash  istari checkpoint "slice 3 export v2"`) {
			t.Errorf("after the tick the view has no new event:\n%s", view)
		}
	})
}

func TestACheckLineShowsTheTimeSinceItsStartAndAtItsEndTheResultAndTheTimeItTook(t *testing.T) {
	t.Parallel()
	data := oneBusyOneFree()
	// The clock is at 23:14:10.
	data.Slots[0].Run.Activity = []tui.Activity{
		{At: utc(23, 0, 0), Kind: tui.ActivityCheck, Text: "typecheck", Ended: true, Took: 4 * time.Second},
		{At: utc(23, 0, 4), Kind: tui.ActivityCheck, Text: "test", Ended: true, Red: true, Took: 7*time.Minute + 6*time.Second},
		{At: utc(23, 10, 58), Kind: tui.ActivityCheck, Text: "flaky"},
	}
	ls := lines(agentsModel(t, tui.ProfileNoColor, data))
	i := lineWith(ls, "╭─ Activity ")
	if i < 0 {
		t.Fatalf("the view has no Activity panel:\n%s", strings.Join(ls, "\n"))
	}
	want := []string{
		`│ 23:00:00 check typecheck green 4s +│  $`,
		`│ 23:00:04 check test red 7m6s +│  $`,
		`│ 23:10:58 check flaky running 3m12s ▍ +│  $`,
	}
	for k, w := range want {
		if got := ls[i+1+k]; !regexp.MustCompile(w).MatchString(got) {
			t.Errorf("activity line %d = %q, want it to match %q", k, got, w)
		}
	}
	view := agentsModel(t, tui.ProfileTrueColor, data).View()
	// istari-dark: err #f08a8a, ok #8fd694 (see TestToolsAreColoredByKindAndTestResultsByOutcome).
	for text, color := range map[string]string{"green": "38;2;14[34];214;14[78]", "red": "38;2;240;138;138"} {
		if !regexp.MustCompile("\x1b\\[[0-9;]*" + color + "[0-9;]*m" + text).MatchString(view) {
			t.Errorf("the check result %q is not in the color %s", text, color)
		}
	}
}

func TestToolsAreColoredByKindAndTestResultsByOutcome(t *testing.T) {
	t.Parallel()
	data := oneBusyOneFree()
	data.Slots[0].Run.Activity = append(exportV2(t), tui.Activity{Kind: tui.ActivityTest, Text: "unit"})
	view := agentsModel(t, tui.ProfileTrueColor, data).View()
	// istari-dark: info #7fd6d0, warn #e6c36a, review #c3a6ff, accent
	// #8ab4ff, err #f08a8a, ok #8fd694; termenv may show a channel 1
	// lower (see TestInTrueColorTheThemeColorsAreUsedAsTheyAre).
	cases := map[string]string{
		"Read":  "38;2;127;214;20[78]",
		"Edit":  "38;2;230;19[45];10[56]",
		"Bash":  "38;2;19[45];16[56];255",
		"say":   "38;2;13[78];179;255",
		"red":   "38;2;240;138;138",
		"green": "38;2;14[34];214;14[78]",
	}
	for text, color := range cases {
		re := regexp.MustCompile("\x1b\\[[0-9;]*" + color + "[0-9;]*m" + text)
		if !re.MatchString(view) {
			t.Errorf("%q is not in the color %s", text, color)
		}
	}
}

func TestActivityShowsTheCommandInsideAnEventEnvelope(t *testing.T) {
	t.Parallel()
	a, ok := tui.ParseActivity([]byte(`{"kind":"tool_call","tool":"command_execution","tool_input":{"type":"item.started","item":{"id":"item_8","type":"command_execution","command":"go test ./...\necho done"}}}`))
	if !ok || a.Text != "go test ./..." {
		t.Fatalf("activity = %+v, %v, want the first command line", a, ok)
	}
	data := oneBusyOneFree()
	data.Slots[0].Run.Activity = []tui.Activity{a}
	view := strings.Join(lines(agentsModel(t, tui.ProfileNoColor, data)), "\n")
	if !strings.Contains(view, "go test ./...") || strings.Contains(view, "item.started") || strings.Contains(view, "item_8") || strings.Contains(view, "command_execution") {
		t.Errorf("Activity contains event metadata or lacks its command:\n%s", view)
	}
}

func TestActivityShowsFilePathsAndKeepsUnknownInputOutOfThePanel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, input, want string }{
		{"file changes", `{"item":{"changes":[{"path":"internal/tui/activity.go","kind":"update"}]}}`, "internal/tui/activity.go"},
		{"unknown", `{"item":{"id":"item_9","payload":"large diagnostic dump"}}`, "see full log"},
		{"malformed arguments", `"not an argument object"`, "see full log"},
		{"path with whitespace", `{"file_path":"file\nname\t.go"}`, "file name .go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, ok := tui.ParseActivity([]byte(`{"kind":"tool_call","tool":"file_change","tool_input":` + tc.input + `}`))
			if !ok || a.Text != tc.want {
				t.Errorf("activity=%+v, %v, want text %q", a, ok, tc.want)
			}
		})
	}
}
