package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

func TestAnOpenSoftNeedReachesTheImplementerWithItsFetchedTicketBranch(t *testing.T) {
	t.Parallel()
	server := gitServer(t)
	seed := filepath.Join(server, "seed")
	component := filepath.Join(server, "acme", "component.git")
	git(t, server, "init", "-q", "--bare", "-b", "main", component)
	git(t, seed, "push", "-q", component, "main")
	// The title changed since the branch was created. Do not derive its slug.
	branch := "istari/2/original-component-title"
	git(t, seed, "switch", "-q", "-c", branch)
	git(t, seed, "commit", "-q", "--allow-empty", "-m", "component change")
	git(t, seed, "push", "-q", component, branch)
	cmd := exec.Command("git", "-C", seed, "rev-parse", "HEAD")
	head, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	gh := githubtest.New(t, githubtest.Siblings("acme/component"))
	gh.Seed("Use component", "Use the component", "alex")
	gh.SeedIn("acme/component", "New component title", "Component", "alex")
	dataDir := newDataDir(t)
	s, err := store.Open(filepath.Join(dataDir, api.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tickets := core.NewTickets(s, core.TicketOptions{})
	for _, tk := range []core.NewTicket{
		{Ref: "gh:acme/web#1", Project: "web", Title: "Use component"},
		{Ref: "gh:acme/component#2", Project: "web", Title: "New component title"},
	} {
		if _, err := tickets.CreateWith(ctx, "human:alex", tk); err != nil {
			t.Fatal(err)
		}
	}
	for _, trigger := range []string{"accept", "start", "plan_accepted"} {
		if _, err := tickets.Fire(ctx, "system", "gh:acme/web#1", trigger); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tickets.SetNeeds(ctx, "system", "gh:acme/web#1", []string{"gh:acme/component#2"}, []string{"gh:acme/component#2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(briefLogger, binary, log))
	config := writeDaemonConfig(t, dataDir, `[[project]]
name = "web"
[[project.repos]]
repo = "acme/web"
primary = true
[[project.repos]]
repo = "acme/component"
link = "package"
done_when = "released"`)
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+server,
		"PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.call(t, "task.create", map[string]any{"actor": "system", "id": "soft_implement", "ticket": "gh:acme/web#1", "project": "web", "role": "implementer"}, nil)
	endedRuns(t, d, log, "implementer", 1)
	out, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Soft needs", "acme/component", "link package", "branch " + branch, "commit " + strings.TrimSpace(string(head))} {
		if !strings.Contains(string(out), want) {
			t.Errorf("implementer brief lacks %q:\n%s", want, out)
		}
	}
}

type daemon struct {
	dataDir string
	socket  string
	config  string
	cmd     *exec.Cmd
	stderr  *syncBuffer
	client  *http.Client
	waiter  sync.WaitGroup // runs the goroutine that calls exec.Cmd.Wait
	exited  chan struct{}  // closed when the daemon process has ended
	exitErr error          // what exec.Cmd.Wait returned; read it after exited is closed
}

// syncBuffer is a buffer the daemon's stderr is copied into while a test
// reads it.
type syncBuffer struct {
	mu sync.Mutex // serializes the daemon's writes and the test's reads of b
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// logged returns what the daemon logged: its stderr, then its daemon.log in
// the data dir.
func (d *daemon) logged() string {
	file, _ := os.ReadFile(filepath.Join(d.dataDir, "daemon.log")) // no daemon.log: the daemon logged only to stderr
	return d.stderr.String() + string(file)
}

// newDataDir returns a short directory under /tmp: unix socket paths are
// limited to about 104 bytes on macOS, and t.TempDir() is longer.
func newDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ist")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) }) //nolint:errcheck // a git process of the killed daemon may still write into dir; what is left in /tmp harms no test
	return dir
}

// writeDaemonConfig writes an installation config with dataDir and returns
// its path. configLines follow the [daemon] table: keys of that table, or
// lines that open other tables, such as [roles.<role>] or [[project]].
func writeDaemonConfig(t *testing.T, dataDir string, configLines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	body := fmt.Sprintf("[daemon]\ndata_dir = %q\n%s\n", dataDir, strings.Join(configLines, "\n"))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func socketClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
}

// startDaemon starts `istari daemon` on dataDir and waits until it answers.
// configLines follow the [daemon] table of its config, as in
// writeDaemonConfig.
func startDaemon(t *testing.T, dataDir string, configLines ...string) *daemon {
	t.Helper()
	return startDaemonWithConfig(t, dataDir, writeDaemonConfig(t, dataDir, configLines...)) //nolint:forbidigo // forwards: the caller of startDaemon is checked
}

// startDaemonWithConfig starts `istari daemon` with a config file whose
// data_dir is dataDir; env are extra environment variables of the daemon.
func startDaemonWithConfig(t *testing.T, dataDir, config string, env ...string) *daemon {
	t.Helper()
	return startDaemonWithArgs(t, dataDir, config, nil, env...) //nolint:forbidigo // forwards: the caller of startDaemonWithConfig is checked
}

// startDaemonWithArgs is startDaemonWithConfig with extra arguments of
// `istari daemon`, such as --paused.
func startDaemonWithArgs(t *testing.T, dataDir, config string, args []string, env ...string) *daemon {
	t.Helper()
	d, err := launchDaemon(t, dataDir, config, args, env...) //nolint:forbidigo // forwards: the caller of startDaemonWithArgs is checked
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// launchDaemon starts `istari daemon` and waits until it answers
// /v1/health. It returns an error with the exit status and the stderr of
// the daemon at once when the daemon exits before it answers. The only
// time limit is the deadline of the test: it stops a daemon that hangs.
func launchDaemon(t *testing.T, dataDir, config string, args []string, env ...string) (*daemon, error) {
	t.Helper()
	d := &daemon{dataDir: dataDir, socket: filepath.Join(dataDir, "istari.sock"), config: config, stderr: &syncBuffer{}, exited: make(chan struct{})}
	d.cmd = exec.Command(binary, append([]string{"daemon", "--config", d.config}, args...)...)
	d.cmd.Env = append(os.Environ(), env...)
	d.cmd.Stderr = d.stderr
	if err := d.cmd.Start(); err != nil {
		return nil, err
	}
	d.waiter.Go(func() {
		d.exitErr = d.cmd.Wait()
		close(d.exited)
	})
	t.Cleanup(func() {
		d.cmd.Process.Kill() //nolint:errcheck // teardown: the daemon may have exited already
		d.wait()             //nolint:errcheck // teardown: wait reports the kill
	})
	d.client = socketClient(d.socket)
	var hang <-chan time.Time
	if deadline, ok := t.Deadline(); ok {
		hang = time.After(time.Until(deadline) - 5*time.Second) // the margin leaves time to report the hang
	}
	for {
		resp, err := d.client.Get("http://istari/v1/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return d, nil
			}
		}
		select {
		case <-d.exited:
			return nil, fmt.Errorf("daemon exited before it answered: %v\nstderr: %s", d.exitErr, d.stderr)
		case <-hang:
			return nil, fmt.Errorf("daemon did not answer before the test deadline: %v\nstderr: %s", err, d.stderr)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// wait waits until the daemon process ends and returns what exec.Cmd.Wait
// returned for it.
func (d *daemon) wait() error {
	d.waiter.Wait()
	return d.exitErr
}

// call posts a JSON request to an operation and decodes the JSON answer.
func (d *daemon) call(t *testing.T, op string, req, resp any) {
	t.Helper()
	body, _ := json.Marshal(req)
	r, err := d.client.Post("http://istari/v1/"+op, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	defer r.Body.Close()
	data, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s %s", op, r.Status, data)
	}
	if resp != nil {
		if err := json.Unmarshal(data, resp); err != nil {
			t.Fatalf("%s: %v in %s", op, err, data)
		}
	}
}

func TestDaemonSocketIsPrivate(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // the test is of the daemon process: the mode of its socket
	info, err := os.Stat(d.socket)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("socket mode = %o, want 600", mode)
	}
}

func TestASecondDaemonOnTheSameDataDirRefusesToStart(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // the test is of the daemon process: the lock on its data dir
	_, stderr, code := run(t, "daemon", "--config", d.config)
	if code != 1 {
		t.Fatalf("second daemon exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "already running") {
		t.Fatalf("stderr = %q, want it to say a daemon is already running", stderr)
	}
	// The first daemon still answers.
	d.call(t, "ticket.list", map[string]any{}, nil)
}

func TestADaemonStartedPausedHandsOutNoTaskUntilResume(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	d := startDaemonWithArgs(t, dataDir, writeDaemonConfig(t, dataDir), []string{"--paused"}) //nolint:forbidigo // no project: the paused hand-out refuses the claim, no loop pass decides it
	d.createTask(t, "t_1", "implementer")
	if _, stderr, code := d.cli(t, "task", "claim", "--ready", "--actor", "agent:a"); code != 1 || !strings.Contains(stderr, "paused") {
		t.Fatalf("claim on a daemon started paused: exit %d %q, want paused", code, stderr)
	}
	d.mustCLI(t, nil, "resume", "--all")
	d.mustCLI(t, nil, "task", "claim", "--ready", "--actor", "agent:a")
}

func TestTheStartPauseShowsInTailLikePauseAll(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	d := startDaemonWithArgs(t, dataDir, writeDaemonConfig(t, dataDir), []string{"--paused", "--actor", "human:ops"}) //nolint:forbidigo // no project: the start and the CLI write the dispatch.paused events, no loop pass
	d.mustCLI(t, nil, "resume", "--all", "--actor", "human:ops")
	d.mustCLI(t, nil, "pause", "--all", "--actor", "human:ops")
	type event struct {
		Type, Actor, Project string
		Payload              json.RawMessage
	}
	var paused []event
	d.mustCLI(t, &paused, "tail", "--type", "dispatch.paused")
	if len(paused) != 2 {
		t.Fatalf("tail --type dispatch.paused = %+v, want the start pause and the pause --all", paused)
	}
	start, byCommand := paused[0], paused[1]
	if start.Actor != "human:ops" || start.Project != "" || !bytes.Equal(start.Payload, byCommand.Payload) {
		t.Fatalf("start pause = %+v %s, want it like pause --all: %+v %s", start, start.Payload, byCommand, byCommand.Payload)
	}
}

func TestADaemonRestartedPausedOnAPausedHandOutStarts(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir)
	first := startDaemonWithArgs(t, dataDir, config, []string{"--paused"}) //nolint:forbidigo // the test is of the daemon process: the pause it keeps across a restart
	if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := first.wait(); err != nil {
		t.Fatalf("the first daemon did not stop cleanly: %v", err)
	}
	d := startDaemonWithArgs(t, dataDir, config, []string{"--paused"}) //nolint:forbidigo // no project: the paused hand-out refuses the claim, no loop pass decides it
	d.createTask(t, "t_1", "implementer")
	if _, stderr, code := d.cli(t, "task", "claim", "--ready", "--actor", "agent:a"); code != 1 || !strings.Contains(stderr, "paused") {
		t.Fatalf("claim after a paused restart: exit %d %q, want paused", code, stderr)
	}
}

func TestADaemonThatExitsAtStartIsReportedAtOnce(t *testing.T) {
	t.Parallel()
	file := filepath.Join(newDataDir(t), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The data dir is under a regular file: the daemon cannot make it.
	dataDir := filepath.Join(file, "data")
	_, err := launchDaemon(t, dataDir, writeDaemonConfig(t, dataDir), nil) //nolint:forbidigo // the daemon exits at start: no loop pass runs
	if err == nil {
		t.Fatal("launchDaemon of a daemon that cannot make its data dir: no error")
	}
	if msg := err.Error(); !strings.Contains(msg, "exit status") || !strings.Contains(msg, "not a directory") {
		t.Fatalf("launchDaemon error = %q, want the exit status and the stderr of the daemon", msg)
	}
}

func TestADaemonStartedPausedWithoutAnActorRefusesToStart(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	_, stderr, code := run(t, "daemon", "--config", writeDaemonConfig(t, dataDir), "--paused", "--actor", "")
	if code != 2 || !strings.Contains(stderr, "--actor") {
		t.Fatalf("daemon --paused --actor '': exit %d %q, want 2 naming --actor", code, stderr)
	}
}

type sseEvent struct {
	ID, Type string
	Data     json.RawMessage
}

// openSSE connects to an SSE stream; next reads its events one by one.
type sseStream struct {
	resp   *http.Response
	sc     *bufio.Scanner
	cancel context.CancelFunc
}

func openSSE(client *http.Client, url, lastEventID string) (*sseStream, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("stream answered %s %s", resp.Status, resp.Header.Get("Content-Type"))
	}
	return &sseStream{resp: resp, sc: bufio.NewScanner(resp.Body), cancel: cancel}, nil
}

func (s *sseStream) close() { s.resp.Body.Close(); s.cancel() }

func (s *sseStream) next(n int) ([]sseEvent, error) {
	var events []sseEvent
	var cur sseEvent
	for len(events) < n && s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.ID = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			cur.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.Data = json.RawMessage(strings.TrimPrefix(line, "data: "))
		case line == "" && cur.ID != "":
			events = append(events, cur)
			cur = sseEvent{}
		}
	}
	if len(events) < n {
		return events, fmt.Errorf("stream ended after %d of %d events: %v", len(events), n, s.sc.Err())
	}
	return events, nil
}

// readSSE reads n events from a new connection to url.
func readSSE(t *testing.T, client *http.Client, url, lastEventID string, n int) []sseEvent {
	t.Helper()
	stream, err := openSSE(client, url, lastEventID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.close()
	events, err := stream.next(n)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func createTicket(t *testing.T, d *daemon, ref string) {
	t.Helper()
	d.call(t, "ticket.create", map[string]any{"actor": "human:alex", "ref": ref, "project": "web"}, nil)
}

func TestSSEDeliversEveryLaterEventInOrderAcrossAReconnect(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	createTicket(t, d, "gh:acme/web#1")
	first := readSSE(t, d.client, "http://istari/v1/events/stream", "", 1)
	cursor := first[0].ID

	// Events appended after the client connected arrive on the open stream.
	stream, err := openSSE(d.client, "http://istari/v1/events/stream?after="+cursor, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.close()
	createTicket(t, d, "gh:acme/web#2")
	createTicket(t, d, "gh:acme/web#3")
	live, err := stream.next(2)
	if err != nil {
		t.Fatal(err)
	}
	if live[0].ID <= cursor || live[1].ID <= live[0].ID {
		t.Fatalf("live cursors %s, %s do not follow %s in order", live[0].ID, live[1].ID, cursor)
	}

	// After a disconnect, Last-Event-ID resumes exactly after the last event seen.
	createTicket(t, d, "gh:acme/web#4")
	resumed := readSSE(t, d.client, "http://istari/v1/events/stream", live[0].ID, 2)
	if resumed[0].ID != live[1].ID {
		t.Fatalf("resumed at %s, want %s", resumed[0].ID, live[1].ID)
	}
	var e struct{ Ticket string }
	if err := json.Unmarshal(resumed[1].Data, &e); err != nil {
		t.Fatal(err)
	}
	if e.Ticket != "gh:acme/web#4" || resumed[1].Type != "ticket.transitioned" {
		t.Fatalf("resumed event = %s %s, want the event of #4", resumed[1].Type, resumed[1].Data)
	}

	// Filters apply to the stream.
	filtered := readSSE(t, d.client, "http://istari/v1/events/stream?ticket="+strings.ReplaceAll("gh:acme/web#3", "#", "%23"), "", 1)
	if err := json.Unmarshal(filtered[0].Data, &e); err != nil {
		t.Fatal(err)
	}
	if e.Ticket != "gh:acme/web#3" {
		t.Fatalf("filtered stream gave %s", filtered[0].Data)
	}
}

func TestSIGTERMCompletesInFlightRequestsAndExitsZero(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // the test is of the daemon process: its shutdown on SIGTERM
	// One connection: a first request proves the daemon accepted it, then a
	// second request is still sending its body when SIGTERM arrives.
	conn, err := net.Dial("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck // teardown: the daemon closes its side when it exits
	reader := bufio.NewReader(conn)
	fmt.Fprint(conn, "GET /v1/health HTTP/1.1\r\nHost: istari\r\n\r\n")
	if resp, err := http.ReadResponse(reader, nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: %v", err)
	} else {
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatalf("first response: %v", err)
		}
		resp.Body.Close()
	}
	body := `{"actor":"human:alex","ref":"gh:acme/web#1","project":"web"}`
	fmt.Fprintf(conn, "POST /v1/ticket.create HTTP/1.1\r\nHost: istari\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:20])
	time.Sleep(200 * time.Millisecond) // let the daemon start reading the body
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	fmt.Fprint(conn, body[20:])
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("in-flight request: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("in-flight request: %s %s", resp.Status, data)
	}
	if err := d.wait(); err != nil {
		t.Fatalf("daemon exit: %v\nstderr: %s", err, d.stderr)
	}

	// The request's effect is durable.
	again := startDaemon(t, d.dataDir) //nolint:forbidigo // the test is of the daemon process: what survives its restart
	var tickets []struct{ Ref string }
	again.call(t, "ticket.list", map[string]any{}, &tickets)
	if len(tickets) != 1 || tickets[0].Ref != "gh:acme/web#1" {
		t.Fatalf("tickets after restart = %v", tickets)
	}
}

// sleepingAgent is a harness binary whose run lives until it is killed.
const sleepingAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
echo '{"type":"system","subtype":"init","session_id":"s1","model":"m","cwd":"/w","tools":[]}'
exec sleep 30
`

func TestARunLeftRunningByADaemonRestartEndsOnStart(t *testing.T) {
	t.Parallel()
	d := startAgentDaemon(t, sleepingAgent)
	type listed struct{ ID, State, Reason string }
	var runs []listed
	for deadline := time.Now().Add(20 * time.Second); len(runs) == 0 || runs[0].State != "running"; time.Sleep(50 * time.Millisecond) {
		d.mustCLI(t, &runs, "run", "list")
		if time.Now().After(deadline) {
			t.Fatalf("no run started: %+v\nstderr: %s", runs, d.stderr)
		}
	}
	left := runs[0].ID
	if err := d.cmd.Process.Kill(); err != nil { // the daemon dies with its run still recorded running
		t.Fatal(err)
	}
	d.wait() //nolint:errcheck // wait reports the kill

	again := startSteppedDaemon(t, d.dataDir, d.config, d.env...) // the start ends the run; no loop pass reacts to it
	again.mustCLI(t, &runs, "run", "list")
	if len(runs) != 1 || runs[0].ID != left || runs[0].State != "ended" || runs[0].Reason != "the daemon restarted" {
		t.Fatalf("runs after the restart = %+v, want %s ended because the daemon restarted", runs, left)
	}
	_, stderr, code := again.cli(t, "run", "stop", left)
	if code == 0 || !strings.Contains(stderr, "run "+left+" has ended: the daemon restarted") {
		t.Fatalf("run stop = exit %d, %q; want that the run has ended", code, stderr)
	}
}

func TestDaemonInstallWritesTheUnitAndOnlyPrintsHowToEnableIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ kind, path, enable, contains string }{
		{"launchd", "Library/LaunchAgents/dev.istari.daemon.plist", "launchctl", "<string>daemon</string>"},
		{"systemd", ".config/systemd/user/istari.service", "systemctl --user enable", "ExecStart="},
	} {
		home := filepath.Join(t.TempDir(), "my home")
		cfg := filepath.Join(home, "100% $config.toml")
		cmd := exec.Command(binary, "daemon", "install", "--kind", tc.kind, "--config", cfg)
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", tc.kind, err, out)
		}
		unit, err := os.ReadFile(filepath.Join(home, tc.path))
		if err != nil {
			t.Fatalf("%s: unit not written: %v", tc.kind, err)
		}
		if !strings.Contains(string(unit), tc.contains) {
			t.Errorf("%s unit lacks %q:\n%s", tc.kind, tc.contains, unit)
		}
		if !strings.Contains(string(out), tc.enable) {
			t.Errorf("%s output does not say how to enable it:\n%s", tc.kind, out)
		}
	}
}

func TestTheAPIAnswersCoreRefusalsWithTheirCodes(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	post := func(op, body string) (int, string) {
		resp, err := d.client.Post("http://istari/v1/"+op, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 400 {
			return resp.StatusCode, "" // a success carries the result, not an error code
		}
		var e struct{ Code string }
		if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return resp.StatusCode, e.Code
	}
	d.call(t, "task.create", map[string]any{"actor": "system", "id": "t_1", "ticket": "gh:acme/web#1", "role": "implementer"}, nil)
	d.call(t, "task.claim", map[string]any{"actor": "agent:a", "id": "t_1"}, nil)
	for _, tc := range []struct {
		op, body string
		status   int
		code     string
	}{
		{"task.claim", `{"actor":"agent:b","id":"t_1"}`, 409, "task_claimed"},
		{"task.show", `{"id":"t_404"}`, 404, "not_found"},
		{"task.claim", `{"actor":"agent:b","id":"t_1","colour":"red"}`, 400, "bad_request"},
		{"task.cancel", `{"id":"t_1"}`, 400, "bad_request"}, // no actor
		{"task.list", ``, 200, ""},                          // an empty body is an empty request
	} {
		if status, code := post(tc.op, tc.body); status != tc.status || code != tc.code {
			t.Errorf("%s %s = %d %s, want %d %s", tc.op, tc.body, status, code, tc.status, tc.code)
		}
	}
}

func TestABadCursorIsABadRequest(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	for _, url := range []string{"http://istari/v1/events?after=garbage", "http://istari/v1/events/stream?after=garbage"} {
		resp, err := d.client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %s, want 400", url, resp.Status)
		}
	}
}

func TestWithoutAConfigFileTheDaemonUsesTheDefaultDataDir(t *testing.T) {
	t.Parallel()
	home := newDataDir(t)
	cmd := exec.Command(binary, "daemon")
	cmd.Env = append(os.Environ(), "HOME="+home)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Signal(syscall.SIGTERM); cmd.Wait() }() //nolint:errcheck // teardown: the daemon may have exited already
	socket := filepath.Join(home, ".local", "share", "istari", "istari.sock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no socket at %s", socket)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTheSystemdUnitEscapesSpecifiersAndVariables(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "home")
	cmd := exec.Command(binary, "daemon", "install", "--kind", "systemd", "--config", "/etc/100% $X.toml")
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	unit, _ := os.ReadFile(filepath.Join(home, ".config/systemd/user/istari.service"))
	if !strings.Contains(string(unit), `"/etc/100%% $$X.toml"`) {
		t.Fatalf("ExecStart does not escape %% and $:\n%s", unit)
	}
}

func TestTicketFireDoesNotAdmitATicket(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	resp, err := d.client.Post("http://istari/v1/ticket.fire", "application/json",
		strings.NewReader(`{"actor":"human:alex","ref":"gh:acme/web#1","trigger":"accept"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e struct{ Code, Message string }
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("ticket.fire accept: %s, body is not an error: %v", resp.Status, err)
	}
	if resp.StatusCode != http.StatusConflict || e.Code != "invalid_transition" || !strings.Contains(e.Message, "istari ticket ready") {
		t.Fatalf("ticket.fire accept = %d %+v, want 409 invalid_transition naming istari ticket ready", resp.StatusCode, e)
	}
	var tk struct{ State string }
	d.call(t, "ticket.show", map[string]any{"ref": ref}, &tk)
	if tk.State != "new" {
		t.Fatalf("after a refused accept the ticket is %s, want new", tk.State)
	}
}

func TestTheUnitCarriesThePathOfTheShellThatInstalledIt(t *testing.T) {
	t.Parallel()
	path := "/opt/my tools/bin:/usr/bin:/bin" // where gh and claude are found
	for _, tc := range []struct{ kind, file, want string }{
		{"launchd", "Library/LaunchAgents/dev.istari.daemon.plist", "<key>PATH</key>\n      <string>" + path + "</string>"},
		{"systemd", ".config/systemd/user/istari.service", `Environment="PATH=` + path + `"`},
	} {
		home := t.TempDir()
		cmd := exec.Command(binary, "daemon", "install", "--kind", tc.kind)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+path+string(os.PathListSeparator)+filepath.Dir(binary))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", tc.kind, err, out)
		}
		unit, _ := os.ReadFile(filepath.Join(home, tc.file))
		want := strings.Replace(tc.want, path, path+string(os.PathListSeparator)+filepath.Dir(binary), 1)
		if !strings.Contains(string(unit), want) {
			t.Errorf("%s unit lacks %q:\n%s", tc.kind, want, unit)
		}
		if !strings.Contains(string(out), "PATH") {
			t.Errorf("%s output does not say the PATH was written:\n%s", tc.kind, out)
		}
	}
}
