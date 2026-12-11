package tui

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/harness"
)

// ActivityKind is the kind of a line of the activity stream.
type ActivityKind int

// The kinds of activity (spec section 10.1).
const (
	// ActivityTool is a tool the agent called: Tool and its argument.
	ActivityTool ActivityKind = iota
	// ActivitySay is text the agent wrote.
	ActivitySay
	// ActivityTest is the result of the checks: green, or red when Red.
	ActivityTest
	// ActivityCheckpoint is a checkpoint, shown as a separator.
	ActivityCheckpoint
	// ActivityLease is a lease renewal; it is dimmed.
	ActivityLease
	// ActivityCheck is a check that code runs at a checkpoint or at istari
	// pr open: Text is the check name and At its start. It runs until
	// Ended; then Red tells the result and Took the time it took.
	ActivityCheck
)

// Activity is a line of the activity stream of a run.
type Activity struct {
	// At is when the line happened; zero: not known, the time is blank.
	At   time.Time
	Kind ActivityKind
	// Tool is the name of the tool of an ActivityTool.
	Tool string
	// Text is the argument of the tool, the text said, the checks or the
	// checkpoint.
	Text string
	// Renewed is the time an ActivityLease added to the lease.
	Renewed time.Duration
	// Detail is dimmed text after Text: the changed lines of an edit.
	Detail string
	// Red reports whether an ActivityTest or an ended ActivityCheck failed.
	Red bool
	// Ended reports whether an ActivityCheck ended.
	Ended bool
	// Took is the time an ended ActivityCheck took.
	Took time.Duration
}

// ParseActivity reads a line of a run's transcript: a harness event as
// JSON, with "at", the time at which the runner wrote it. A line of the old
// format has no "at": its activity has a zero At, a blank time. It reports
// false for a line that is no activity: usage, or a line it cannot read.
func ParseActivity(line []byte) (Activity, bool) {
	var e struct {
		harness.Event
		At time.Time `json:"at"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return Activity{}, false
	}
	at := e.At
	switch e.Kind {
	case harness.EventMessage:
		text, _, _ := strings.Cut(strings.TrimSpace(e.Text), "\n")
		return Activity{At: at, Kind: ActivitySay, Text: text}, text != ""
	case harness.EventToolCall:
		text, detail := toolArgument(e.Tool, e.ToolInput)
		return Activity{At: at, Kind: ActivityTool, Tool: e.Tool, Text: text, Detail: detail}, true
	}
	return Activity{}, false
}

// toolInput holds the fields of the tool inputs that the stream shows.
type toolInput struct {
	FilePath  string `json:"file_path"`
	Path      string `json:"path"`
	Command   string `json:"command"`
	Pattern   string `json:"pattern"`
	OldString string `json:"old_string"`
	NewString string `json:"new_string"`
	Content   string `json:"content"`
}

// toolArgument is what the stream shows of a tool's input: the file, the
// command or the pattern, and the changed lines of an edit ("+31 −4").
func toolArgument(tool string, raw json.RawMessage) (text, detail string) {
	in := activityInput(raw, 0)
	switch {
	case in.Command != "":
		text, _, _ = strings.Cut(strings.TrimSpace(in.Command), "\n")
	case in.FilePath != "":
		text = in.FilePath
	case in.Pattern != "":
		text = in.Pattern
	case in.Path != "":
		text = in.Path
	default:
		text = "see full log"
	}
	text = strings.Join(strings.Fields(text), " ")
	switch tool {
	case "Edit":
		detail = changed(lineCount(in.NewString), lineCount(in.OldString))
	case "Write":
		detail = changed(lineCount(in.Content), 0)
	}
	return text, detail
}

// activityInput finds useful arguments in an input or its nested objects.
// This also reads old transcripts that stored an event envelope as input.
func activityInput(raw json.RawMessage, depth int) toolInput {
	if depth > 8 {
		return toolInput{}
	}
	var in toolInput
	if json.Unmarshal(raw, &in) == nil && (in.Command != "" || in.FilePath != "" || in.Path != "" || in.Pattern != "") {
		return in
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil {
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if nested := activityInput(object[key], depth+1); nested != (toolInput{}) {
				return nested
			}
		}
		return toolInput{}
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) == nil {
		for _, item := range items {
			if nested := activityInput(item, depth+1); nested != (toolInput{}) {
				return nested
			}
		}
	}
	return toolInput{}
}

// lineCount is the number of lines of s: 0 for "".
func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// changed is the added and removed lines: "+31 −4", "+18".
func changed(added, removed int) string {
	var parts []string
	if added > 0 {
		parts = append(parts, fmt.Sprintf("+%d", added))
	}
	if removed > 0 {
		parts = append(parts, fmt.Sprintf("−%d", removed))
	}
	return strings.Join(parts, " ")
}

// toolRole is the color of a tool by its kind: reading cyan, writing
// yellow, the shell purple, others orange (docs/tui/agents.png).
func toolRole(tool string) Role {
	switch tool {
	case "Read", "Grep", "Glob", "LS", "WebFetch", "WebSearch":
		return RoleInfo
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return RoleWarn
	case "Bash":
		return RoleReview
	}
	return RoleNote
}

// activityPanel is the Activity panel in height lines: the last lines of
// the stream of the selected run, the newest at the bottom with the
// cursor.
func (m Model) activityPanel(width, height int) []string {
	s := m.st
	inner := width - 4
	var acts []Activity
	if r := m.selected(); r != nil {
		acts = r.Activity
	}
	if n := height - 2; len(acts) > n {
		acts = acts[len(acts)-max(n, 0):]
	}
	content := make([]string, 0, len(acts))
	for i, a := range acts {
		line := m.activityLine(a, inner)
		if i == len(acts)-1 && a.Kind != ActivityCheckpoint {
			line += s.space(1) + s.fg(RoleAccent).Render("▍")
		}
		content = append(content, line)
	}
	counter := s.fg(RoleOK).Render("●") + s.fg(RoleTextDim).Render(" live")
	return s.panel("Activity", counter, false, width, height, content, fillRange{})
}

// activityLine is one line of the stream: the time, the kind in its
// color and the text.
func (m Model) activityLine(a Activity, width int) string {
	s := m.st
	dim := s.fg(RoleTextDim)
	when := "        "
	if !a.At.IsZero() {
		when = a.At.Format("15:04:05")
	}
	head := dim.Render(when) + s.space(1)
	switch a.Kind {
	case ActivityTool:
		name := a.Tool
		if lipgloss.Width(name) > 8 {
			name = "tool"
		}
		line := head + s.fg(toolRole(a.Tool)).Render(fmt.Sprintf("%-5s", name)) + s.space(1) + s.fg(RoleText).Render(a.Text)
		if a.Detail != "" {
			line += s.space(1) + dim.Render(a.Detail)
		}
		return line
	case ActivitySay:
		return head + s.fg(RoleAccent).Render("say  ") + s.space(1) + s.fg(RoleText).Render(a.Text)
	case ActivityTest:
		sign, word, role := "✓", "green", RoleOK
		if a.Red {
			sign, word, role = "✗", "red", RoleErr
		}
		return dim.Render("        ") + s.space(1) + s.fg(role).Render(fmt.Sprintf("%-5s", sign)) + s.space(1) + s.fg(role).Render(word) + s.space(1) + dim.Render(a.Text)
	case ActivityCheck:
		line := head + s.fg(RoleInfo).Render("check") + s.space(1) + s.fg(RoleText).Render(a.Text) + s.space(1)
		if !a.Ended {
			return line + s.fg(RoleWarn).Render("running") + s.space(1) + dim.Render(m.now().Sub(a.At).Truncate(time.Second).String())
		}
		word, role := "green", RoleOK
		if a.Red {
			word, role = "red", RoleErr
		}
		return line + s.fg(role).Render(word) + s.space(1) + dim.Render(a.Took.Truncate(time.Second).String())
	case ActivityCheckpoint:
		label := dim.Render(" checkpoint · " + a.Text + " ")
		rest := max(width-lipgloss.Width(label), 0)
		rule := s.fg(RoleBorder)
		return rule.Render(strings.Repeat("─", rest/2)) + label + rule.Render(strings.Repeat("─", rest-rest/2))
	}
	return head + dim.Render("lease") + s.space(1) + dim.Render("renewed +"+age(a.Renewed))
}
