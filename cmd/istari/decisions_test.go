package main_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tui"
)

// askedTicket returns a stepped daemon whose ticket, refined by
// askingRefiner, is held needs_input with two open questions.
func askedTicket(t *testing.T) (*daemon, string) {
	t.Helper()
	gh := githubtest.New(t)
	n := gh.Seed("Quotas", "We should add quotas.\n", "alex") // a trusted author's raw ticket: it is refined
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(askingRefiner, binary, log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+gitServer(t), "PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the raw ticket
	d.step(t, "pipeline") // its refine task and run
	endedRuns(t, d, log, "refiner", 1)
	d.waitForEvents(t, ref, "task.completed", 1)
	return d, ref
}

// budgetHeld returns a daemon whose ticket gh:acme/web#1 of the project web
// is held budget_exceeded, its task t_1 blocked.
func budgetHeld(t *testing.T) (*daemon, string) {
	t.Helper()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	d.createTask(t, "t_1", "implementer")
	var l lease
	d.mustCLI(t, &l, "task", "claim", "t_1", "--actor", "agent:a")
	d.mustCLI(t, nil, "task", "block", "t_1", "--actor", "agent:a", "--token", l.Token, "--kind", "budget_exceeded")
	d.call(t, "ticket.hold", map[string]any{"actor": "system", "ref": ref, "reason": "budget_exceeded"}, nil)
	return d, ref
}

// approveGateOf is the open approve gate of ref that gate list shows.
func approveGateOf(t *testing.T, d *daemon, ref string) string {
	t.Helper()
	var gates []gate
	d.mustCLI(t, &gates, "gate", "list")
	for _, g := range gates {
		if g.Ticket == ref && g.Role == "github_review" {
			return g.ID
		}
	}
	t.Fatalf("gate list = %+v, want the approve gate of %s", gates, ref)
	return ""
}

// ticketEvents are the events of ticket ref as "type by actor".
func ticketEvents(t *testing.T, d *daemon, ref string) []string {
	t.Helper()
	var events []struct{ Type, Actor string }
	d.mustCLI(t, &events, "tail", "--ticket", ref)
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Type + " by " + e.Actor
	}
	return out
}

// operatorTop is istari top on the Decisions tab of the daemon d, as the
// operator, with the item of ref selected: the first item of its project
// web. It reads d through a config of its own that names the project.
func operatorTop(t *testing.T, d *daemon, operator, ref string) tui.Model {
	t.Helper()
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", d.dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := cli.TopModel(context.Background(), &cli.Options{Config: config, Actor: operator}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 36})
	m = pressKeys(next.(tui.Model), "3")
	short := ref[strings.LastIndex(ref, "/")+1:]
	if top := strings.Split(view(m), "\n")[1]; !strings.Contains(top, " "+short+" ") {
		t.Fatalf("the selected item is not the one of %s:\n%s", ref, view(m))
	}
	return m
}

// sgr matches a Select Graphic Rendition sequence: NO_COLOR keeps bold
// and underline.
var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

// view is the view of m without its SGR sequences.
func view(m tui.Model) string { return sgr.ReplaceAllString(m.View(), "") }

// pressKeys sends keys to m: "enter" is that key, any other string its
// runes.
func pressKeys(m tui.Model, keys ...string) tui.Model {
	for _, k := range keys {
		msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		if k == "enter" {
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		}
		m = updateTop(m, msg)
	}
	return m
}

// updateTop executes one request command and delivers its result, as Bubble Tea does.
func updateTop(m tui.Model, msg tea.Msg) tui.Model {
	next, cmd := m.Update(msg)
	if cmd != nil {
		next, _ = next.Update(cmd())
	}
	return next.(tui.Model)
}

// The TUI is in this process: its client must not reach the daemon of the
// run that started the test (S7.8).
func TestADecisionOnTheDecisionsScreenGivesTheEventsOfItsCLICommand(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET, ISTARI_TOKEN and NO_COLOR for the subtests.
	t.Setenv("ISTARI_SOCKET", "")
	t.Setenv("ISTARI_TOKEN", "")
	t.Setenv("NO_COLOR", "1")
	specHeld := func(t *testing.T) (*daemon, string) {
		d, _, n, _, _ := specApprovalHeld(t)
		return d, fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	}
	approvalWait := func(t *testing.T) (*daemon, string) {
		w := newApprovalWait(t)
		w.gh.SetPermission("bob", "write")
		return w.d, w.ref.String()
	}
	pullRequest := func(t *testing.T) (*daemon, string) {
		h := recoveredWithPullRequest(t, "awaiting_approval")
		h.gh.SetPermission("bob", "write")
		return h.d, h.ref
	}
	paused := func(t *testing.T) (*daemon, string) {
		n := newNeededTicket(t)
		return n.d, n.needRef
	}
	sizedHold := func(t *testing.T) (*daemon, string) {
		d, _, _, ref := sizedDaemon(t)
		d.call(t, "ticket.hold", map[string]any{"actor": "system", "ref": ref, "reason": "budget_exceeded"}, nil)
		return d, ref
	}
	cases := []struct {
		name     string
		operator string
		// start makes a daemon with the item of ref waiting.
		start func(t *testing.T) (d *daemon, ref string)
		// command is the CLI command of the decision.
		command func(t *testing.T, d *daemon, ref string) []string
		keys    []string
	}{
		{"a size raise", "human:alex", sizedHold,
			func(_ *testing.T, _ *daemon, ref string) []string { return []string{"ticket", "size", ref, "M"} },
			[]string{"b", "M", "enter", "y"}},
		{"an answer", "human:alex", askedTicket,
			func(_ *testing.T, _ *daemon, ref string) []string { return []string{"ticket", "answer", ref, "tenant"} },
			[]string{"a", "tenant", "enter", "y"}},
		{"a spec approval", "human:alex", specHeld,
			func(_ *testing.T, _ *daemon, ref string) []string {
				return []string{"ticket", "answer", ref, "Approved on the Decisions screen of istari top."}
			},
			[]string{"a", "y"}},
		{"a spec rejection", "human:alex", specHeld,
			func(_ *testing.T, _ *daemon, ref string) []string {
				return []string{"ticket", "answer", ref, "--reject", "wrong section"}
			},
			[]string{"r", "wrong section", "enter", "y"}},
		{"a gate approval", "human:bob", approvalWait,
			func(t *testing.T, d *daemon, ref string) []string {
				return []string{"gate", "approve", approveGateOf(t, d, ref)}
			},
			[]string{"a", "y"}},
		{"a gate rejection", "human:bob", pullRequest,
			func(t *testing.T, d *daemon, ref string) []string {
				return []string{"gate", "reject", approveGateOf(t, d, ref), "main does not build"}
			},
			[]string{"r", "main does not build", "enter", "y"}},
		{"an unhold", "human:alex", budgetHeld,
			func(_ *testing.T, _ *daemon, ref string) []string { return []string{"ticket", "unhold", ref} },
			[]string{"u", "y"}},
		{"a retry", "human:alex", exhausted,
			func(_ *testing.T, _ *daemon, ref string) []string { return []string{"ticket", "retry", ref} },
			[]string{"t", "y"}},
		{"a resume", "human:alex", paused,
			func(_ *testing.T, _ *daemon, ref string) []string { return []string{"ticket", "resume", ref} },
			[]string{"r", "y"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			viaCLI, ref := c.start(t)
			before := len(ticketEvents(t, viaCLI, ref))
			viaCLI.mustCLI(t, nil, append(c.command(t, viaCLI, ref), "--actor", c.operator)...)
			want := ticketEvents(t, viaCLI, ref)[before:]

			viaTUI, ref := c.start(t)
			m := operatorTop(t, viaTUI, c.operator, ref)
			before = len(ticketEvents(t, viaTUI, ref))
			m = pressKeys(m, c.keys...)
			got := ticketEvents(t, viaTUI, ref)[before:]
			if !slices.Equal(got, want) {
				t.Errorf("the events of the decision from the TUI =\n%v\nwant those of the CLI command\n%v\nfooter: %s", got, want, footerLine(m))
			}
			if len(got) == 0 || !strings.HasSuffix(got[0], " by "+c.operator) {
				t.Errorf("the events = %v, want the first by the operator %s", got, c.operator)
			}
		})
	}
}

// footerLine is the last line of the view of m.
func footerLine(m tui.Model) string {
	lines := strings.Split(view(m), "\n")
	return lines[len(lines)-1]
}

// istari ticket unhold refuses a paused hold and names istari ticket
// resume: the TUI shows that reason and changes nothing.
func TestARefusedDecisionOnTheDecisionsScreenShowsTheReasonAndChangesNothing(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET, ISTARI_TOKEN and NO_COLOR.
	t.Setenv("ISTARI_SOCKET", "")
	t.Setenv("ISTARI_TOKEN", "")
	t.Setenv("NO_COLOR", "1")
	n := newNeededTicket(t)
	m := operatorTop(t, n.d, "human:alex", n.needRef)
	before := ticketEvents(t, n.d, n.needRef)
	m = pressKeys(m, "u", "y")
	if footer := footerLine(m); !strings.HasPrefix(footer, "✗ ") || !strings.Contains(footer, "istari ticket resume") {
		t.Errorf("footer = %q, want the refusal naming istari ticket resume", footer)
	}
	if got := ticketEvents(t, n.d, n.needRef); !slices.Equal(got, before) {
		t.Errorf("the events after the refusal =\n%v\nwant them unchanged\n%v", got, before)
	}
	d, gh, issue, ref := sizedDaemon(t)
	d.call(t, "ticket.hold", map[string]any{"actor": "system", "ref": ref, "reason": "budget_exceeded"}, nil)
	m = operatorTop(t, d, "human:carol", ref)
	before = ticketEvents(t, d, ref)
	labels := gh.Issue(issue).Labels
	m = pressKeys(m, "b", "M", "enter", "y")
	if footer := footerLine(m); !strings.HasPrefix(footer, "✗ ") || !strings.Contains(footer, "not_trusted") {
		t.Errorf("footer = %q, want the trust refusal", footer)
	}
	if got := ticketEvents(t, d, ref); !slices.Equal(got, before) {
		t.Errorf("events after the refusal = %v, want %v", got, before)
	}
	if got := gh.Issue(issue).Labels; !slices.Equal(got, labels) {
		t.Errorf("labels after the refusal = %v, want %v", got, labels)
	}
}
