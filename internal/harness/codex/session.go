package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sbraznikov/istari/internal/harness"
)

type tokenUsage struct {
	Input   int64 `json:"input_tokens"`
	Cached  int64 `json:"cached_input_tokens"`
	Written int64 `json:"cache_write_input_tokens"`
	Output  int64 `json:"output_tokens"`
}

type session struct {
	cmd       *exec.Cmd
	out       *os.File
	events    chan harness.Event
	pending   chan harness.Event
	exited    chan struct{}
	done      chan struct{}
	usageRead chan struct{}
	started   chan struct{}
	mu        sync.Mutex // serializes the result and events from the usage hook
	result    harness.Result
	err       error
}

func startSession(ctx context.Context, binary string, args []string, spec harness.RunSpec, env []string, usagePath string, cleanup func()) (harness.Session, error) {
	r, w, err := os.Pipe()
	if err != nil {
		cleanup()
		return nil, err
	}
	cmd := exec.Command(binary, args...)
	cmd.Dir = spec.Workdir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(spec.Brief)
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		r.Close() //nolint:errcheck // the start error is returned
		w.Close() //nolint:errcheck // the start error is returned
		cleanup()
		return nil, fmt.Errorf("codex: start: %w", err)
	}
	w.Close() //nolint:errcheck // the child owns the other write handle
	s := &session{cmd: cmd, out: r, events: make(chan harness.Event), pending: make(chan harness.Event), exited: make(chan struct{}), done: make(chan struct{}), usageRead: make(chan struct{}), started: make(chan struct{})}
	var workers sync.WaitGroup
	workers.Go(s.deliver)
	workers.Go(func() {
		select {
		case <-ctx.Done():
			if err := s.Stop(10 * time.Second); err != nil {
				log.Printf("istari: codex: stop canceled run: %v", err)
			}
		case <-s.exited:
		}
	})
	workers.Go(func() { s.readUsage(usagePath, spec.Model) })
	read := make(chan struct{})
	workers.Go(func() { defer close(read); s.readOutput(spec.Model) })
	go func() {
		waitErr := cmd.Wait()
		close(s.exited)
		select {
		case <-read:
		case <-time.After(2 * time.Second):
			r.Close() //nolint:errcheck // closing releases the stream reader
			<-read
		}
		// Wait for usage before fixing the result and removing its temporary file.
		// deliver ends only when pending closes, so it is joined separately below.
		<-s.usageRead
		s.mu.Lock()
		var exit *exec.ExitError
		if errors.As(waitErr, &exit) {
			s.result.ExitCode = exit.ExitCode()
		} else if waitErr != nil {
			s.err = errors.Join(s.err, waitErr)
		}
		s.mu.Unlock()
		r.Close() //nolint:errcheck // all output has been read
		cleanup()
		close(s.pending)
		close(s.done)
		workers.Wait()
	}()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-s.started:
		return s, nil
	case <-s.done:
		if s.ID() != "" {
			return s, nil
		}
	case <-ctx.Done():
		if err := s.Stop(time.Second); err != nil {
			return nil, err
		}
	case <-timer.C:
		if err := s.Stop(time.Second); err != nil {
			return nil, err
		}
	}
	var diagnostic string
	for e := range s.Events() {
		if e.Kind == harness.EventMessage {
			diagnostic = e.Text
		}
	}
	result, err := s.Wait()
	if err != nil {
		return nil, fmt.Errorf("codex: session did not start: %w", err)
	}
	return nil, fmt.Errorf("codex: session did not start (exit %d): %s; check the Codex configuration and login", result.ExitCode, diagnostic)
}

func (s *session) ID() string                   { s.mu.Lock(); defer s.mu.Unlock(); return s.result.SessionID }
func (s *session) Events() <-chan harness.Event { return s.events }
func (s *session) Send(string) error            { return harness.ErrSendNotSupported }
func (s *session) Wait() (harness.Result, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result, s.err
}

// Stop terminates the whole process group, including shell commands.
func (s *session) Stop(grace time.Duration) error {
	select {
	case <-s.exited:
		return nil
	default:
	}
	if err := syscall.Kill(-s.cmd.Process.Pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	select {
	case <-s.exited:
		return nil
	case <-time.After(grace):
	}
	if err := syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	<-s.exited
	return nil
}

func (s *session) deliver() {
	defer close(s.events)
	var pending []harness.Event
	input := s.pending
	for input != nil || len(pending) > 0 {
		var output chan harness.Event
		var next harness.Event
		if len(pending) > 0 {
			output, next = s.events, pending[0]
		}
		select {
		case e, ok := <-input:
			if !ok {
				input = nil
			} else {
				pending = append(pending, e)
			}
		case output <- next:
			pending = pending[1:]
		}
	}
}

func (s *session) readOutput(model string) {
	sc := bufio.NewScanner(s.out)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		var line struct {
			Type    string `json:"type"`
			ID      string `json:"thread_id"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *tokenUsage `json:"usage"`
			Item  struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			s.pending <- harness.Event{Kind: harness.EventMessage, Text: sc.Text()}
			continue
		}
		switch line.Type {
		case "thread.started":
			s.mu.Lock()
			if s.result.SessionID == "" && line.ID != "" {
				close(s.started)
			}
			s.result.SessionID = line.ID
			s.mu.Unlock()
		case "item.completed":
			if line.Item.Type == "agent_message" {
				s.pending <- harness.Event{Kind: harness.EventMessage, Text: line.Item.Text}
			}
		case "item.started":
			if line.Item.Type != "agent_message" && line.Item.Type != "reasoning" {
				tool := line.Item.Type
				switch tool {
				case "command_execution":
					tool = "Bash"
				case "file_change":
					tool = "Edit"
				}
				s.pending <- harness.Event{Kind: harness.EventToolCall, Tool: tool, ToolInput: slices.Clone(json.RawMessage(sc.Bytes()))}
			}
		case "turn.completed":
			if line.Usage != nil {
				s.total(line.Usage.usage(model))
			}
		case "turn.failed", "error":
			msg := line.Error.Message
			if msg == "" {
				msg = line.Message
			}
			s.mu.Lock()
			s.result.Failed = true
			s.result.Reason = msg
			s.mu.Unlock()
			s.pending <- harness.Event{Kind: harness.EventMessage, Text: msg}
			lower := strings.ToLower(msg)
			if strings.Contains(lower, "usage limit") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "quota") {
				s.pending <- harness.Event{Kind: harness.EventUsageLimit, Text: msg}
			}
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		s.mu.Lock()
		s.err = fmt.Errorf("codex: read stream: %w", err)
		s.mu.Unlock()
		io.Copy(io.Discard, s.out) //nolint:errcheck // drain the pipe so the process can exit; the stream error is already recorded
	}
}

func (s *session) total(total harness.Usage) {
	s.mu.Lock()
	previous := s.result.Usage
	tokens := func(u harness.Usage) int64 {
		return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
	}
	if tokens(total) < tokens(previous) {
		s.mu.Unlock()
		return
	}
	delta := harness.Usage{InputTokens: max(0, total.InputTokens-previous.InputTokens), OutputTokens: max(0, total.OutputTokens-previous.OutputTokens), CacheReadTokens: max(0, total.CacheReadTokens-previous.CacheReadTokens), CacheWriteTokens: max(0, total.CacheWriteTokens-previous.CacheWriteTokens), CostUSD: max(0, total.CostUSD-previous.CostUSD)}
	s.result.Usage = total
	s.mu.Unlock()
	if delta != (harness.Usage{}) {
		s.pending <- harness.Event{Kind: harness.EventUsage, Usage: delta}
	}
}

func (s *session) readUsage(path, model string) {
	defer close(s.usageRead)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var offset int64
	var remainder string
	var total harness.Usage
	read := func() {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close() //nolint:errcheck // the next read can retry
			return
		}
		b, err := io.ReadAll(f)
		f.Close() //nolint:errcheck // read-only descriptor
		if err != nil {
			return
		}
		offset += int64(len(b))
		remainder += string(b)
		for {
			line, rest, ok := strings.Cut(remainder, "\n")
			if !ok {
				break
			}
			remainder = rest
			var record struct {
				Usage *tokenUsage `json:"token_usage"`
			}
			if json.Unmarshal([]byte(line), &record) == nil && record.Usage != nil {
				total = total.Add(record.Usage.usage(model))
				s.total(total)
			}
		}
	}
	for {
		select {
		case <-ticker.C:
			read()
		case <-s.exited:
			read()
			return
		}
	}
}
