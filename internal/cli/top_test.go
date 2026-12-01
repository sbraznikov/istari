package cli_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// serveRun serves the istari API on a socket of its own, as serveDaemon
// does, with the project billing: a ticket on hold, a ticket with a
// claimed implementer task and its running run, and a ticket with a ready
// planner task. The run started at the time serveRun returns; its
// transcript has a message of the old format (no time), then a Read 1m
// and a message 3m after the start.
func serveRun(t *testing.T) time.Time {
	t.Helper()
	ctx := context.Background()
	// A short directory: a socket path has a limit of about 100 bytes.
	dir, err := os.MkdirTemp("", "itop")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s, err := store.Open(filepath.Join(dir, "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	k := core.NewTickets(s, core.TicketOptions{})
	for _, ref := range []string{"gh:acme/service#2", "gh:acme/service#211", "gh:acme/service#214", "gh:acme/service#215"} {
		if _, err := k.Create(ctx, "human:alex", ref, "billing"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := k.SetHold(ctx, "system", "gh:acme/service#2", "needs_input"); err != nil {
		t.Fatal(err)
	}
	tasks := core.NewTasks(s, core.TaskOptions{})
	impl, err := tasks.Create(ctx, "system", core.NewTask{ID: "s_0000000211_r1_implement", Ticket: "gh:acme/service#211", Project: "billing", Role: "implementer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Claim(ctx, "agent:implementer-1", impl.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "s_0000000214_r1_plan", Ticket: "gh:acme/service#214", Project: "billing", Role: "planner"}); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-12*time.Minute - 30*time.Second).Truncate(time.Second)
	at := func(d time.Duration) string { return started.Add(d).Format(time.RFC3339) }
	transcript := filepath.Join(t.TempDir(), "r_1.jsonl")
	lines := `{"kind":"message","text":"Reading the report format."}` + "\n" +
		`{"kind":"tool_call","tool":"Read","tool_input":{"file_path":"src/report/format.go"},"at":"` + at(time.Minute) + `"}` + "\n" +
		`{"kind":"usage","usage":{"input_tokens":10,"output_tokens":5,"cache_read_tokens":0,"cache_write_tokens":0,"cost_usd":0.01},"at":"` + at(time.Minute+10*time.Second) + `"}` + "\n" +
		`{"kind":"message","text":"Writing the format test.","at":"` + at(3*time.Minute) + `"}` + "\n"
	if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	// The reviewer of service#215 works in its second round, a conflict
	// round (the task ID has the marker "c").
	review, err := tasks.Create(ctx, "system", core.NewTask{ID: "s_0000000215_r2c_review", Ticket: "gh:acme/service#215", Project: "billing", Role: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Claim(ctx, "agent:reviewer-1", review.ID); err != nil {
		t.Fatal(err)
	}
	for _, run := range []runner.Run{
		{ID: "r_1", Task: impl.ID, Ticket: "gh:acme/service#211", Project: "billing", Role: "implementer",
			Profile: "implementer-1", Transcript: transcript, State: runner.RunRunning, Started: started},
		{ID: "r_2", Task: review.ID, Ticket: "gh:acme/service#215", Project: "billing", Role: "reviewer",
			Profile: "reviewer-1", Transcript: filepath.Join(t.TempDir(), "r_2.jsonl"), State: runner.RunRunning, Started: started},
	} {
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		// The run as runner.Runs records it at its start (run.started).
		if _, err := s.Append(ctx, store.Event{Type: runner.EventRunStarted, Actor: run.Agent(), Ticket: run.Ticket, Run: run.ID},
			store.Change{Kind: "run", ID: run.ID, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	// A checkpoint of an earlier run of service#211, then, between the Read
	// and the last message, a checkpoint and a lease renewal of this run.
	for _, e := range []store.Event{
		{Type: journal.EventPrefix + string(journal.Checkpoint), At: started.Add(-time.Hour), Ticket: "gh:acme/service#211",
			Payload: json.RawMessage(`{"checkpoint":{"done":"slice of an earlier run","commit":"0123456789ab","checks":{"unit":"green"}}}`)},
		{Type: journal.EventPrefix + string(journal.Checkpoint), At: started.Add(2 * time.Minute), Ticket: "gh:acme/service#211",
			Payload: json.RawMessage(`{"checkpoint":{"done":"slice 1 green","commit":"a41c9e2f0000","checks":{"unit":"green"}}}`)},
		{Type: "task.renewed", At: started.Add(2*time.Minute + 30*time.Second), Ticket: "gh:acme/service#211", Task: impl.ID},
	} {
		if _, err := s.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	srv := api.NewServer(s, api.ServerOptions{})
	t.Cleanup(srv.Close)
	socket := filepath.Join(dir, api.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv}
	var wg sync.WaitGroup
	wg.Go(func() { _ = hs.Serve(l) })
	t.Cleanup(func() { _ = hs.Close(); wg.Wait() })
	t.Setenv("ISTARI_SOCKET", socket)
	t.Setenv("ISTARI_TOKEN", "")
	return started
}

func TestTopShowsTheAgentsScreenWithTheRunItsQueueAndItsActivity(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveRun(t)
	t.Setenv("NO_COLOR", "1")
	frame := sgrRe.ReplaceAllString(top(t, "--config", themeInstall(t, billingConfig, nil)), "")
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`╭─ Agents ─+ 2 of \d+ busy ─╮`),
		regexp.MustCompile(`│ ⣾ implementer-1 +service#211  12m │`),
		// Two checkpoints of service#211: the implementer works on slice 3.
		regexp.MustCompile(`│   implement · slice 3 +lease ━{8} │`),
		// max_review_rounds is 3 by default.
		regexp.MustCompile(`│   review · round 2 of 3 +lease ━{8} │`),
		regexp.MustCompile(`│ ○ planner-1 +idle │`),
		regexp.MustCompile(`╭─ Queue ─+ 1 ready · 1 on hold ─╮`),
		regexp.MustCompile(`│ · service#214 +plan │`),
		regexp.MustCompile(`│ ◐ service#2 +decision  \d+s │`),
		regexp.MustCompile(`╭─ service#211 ─+ P2 · size — · attempt 1 of \d+ ─╮`),
		regexp.MustCompile(`│ ✓ refine ── ✓ plan ── ● implement ── ○ review`),
	} {
		if !want.MatchString(frame) {
			t.Errorf("the frame has no line that matches %q:\n%s", want, frame)
		}
	}
}

func TestTopShowsTheTimeOfEachTranscriptLineOfARunningRun(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	started := serveRun(t)
	t.Setenv("NO_COLOR", "1")
	frame := sgrRe.ReplaceAllString(top(t, "--config", themeInstall(t, billingConfig, nil)), "")
	inOrder(t, frame,
		`╭─ Activity `,
		`│ {10}say   Reading the report format\. +│`,
		`│ `+started.Add(time.Minute).Format("15:04:05")+` Read  src/report/format\.go +│`,
		`│ `+started.Add(3*time.Minute).Format("15:04:05")+` say   Writing the format test\. ▍ +│`,
	)
}

func TestTopPutsACheckpointAndALeaseRenewalBeforeTheFirstPollInTimeOrder(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	started := serveRun(t)
	t.Setenv("NO_COLOR", "1")
	frame := sgrRe.ReplaceAllString(top(t, "--config", themeInstall(t, billingConfig, nil)), "")
	inOrder(t, frame,
		`╭─ Activity `,
		`│ `+started.Add(time.Minute).Format("15:04:05")+` Read  src/report/format\.go +│`,
		`│ {10}✓ +green unit +│`,
		`│ ─+ checkpoint · slice 1 green · a41c9e2 ─+ │`,
		`│ `+started.Add(2*time.Minute+30*time.Second).Format("15:04:05")+` lease renewed \+\S+ +│`,
		`│ `+started.Add(3*time.Minute).Format("15:04:05")+` say   Writing the format test\. ▍ +│`,
	)
	if strings.Contains(frame, "slice of an earlier run") {
		t.Errorf("the activity has the checkpoint of an earlier run:\n%s", frame)
	}
}

// inOrder fails the test unless the frame has a line that matches each of
// the patterns, one line after the other.
func inOrder(t *testing.T, frame string, patterns ...string) {
	t.Helper()
	ls := strings.Split(frame, "\n")
	i := 0
	for _, p := range patterns {
		re := regexp.MustCompile(p)
		for i < len(ls) && !re.MatchString(ls[i]) {
			i++
		}
		if i == len(ls) {
			t.Fatalf("after the lines before it, the frame has no line that matches %q:\n%s", p, frame)
		}
		i++
	}
}

func TestTopShowsTheSpendOfTheDayAgainstTheDailyBudgetInTheHeader(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	now := time.Now()
	serveDaemonWith(t, api.ServerOptions{DailyBudgetUSD: 50, Clock: func() time.Time { return now }},
		runner.Run{ID: "r1", Project: "billing", State: runner.RunRunning, Started: now, Usage: harness.Usage{CostUSD: 18.40}})
	t.Setenv("NO_COLOR", "1")
	header := strings.Split(sgrRe.ReplaceAllString(top(t, "--config", themeInstall(t, billingConfig, nil)), ""), "\n")[0]
	// docs/tui/agents.png: 18.40 of 50 is 37%, 4 of 10 meter cells.
	if want := "$18.40 / $50 ━━━━──────"; !strings.HasSuffix(header, want) {
		t.Errorf("header = %q, want it to end with %q", header, want)
	}
}
