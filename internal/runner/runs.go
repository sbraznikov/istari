package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// Event types of runs (spec section 8: run.*). The transcript itself is in a
// file; the log refers to it (spec section 10).
const (
	EventRunStarted   = "run.started"
	EventRunTool      = "run.tool"
	EventRunUsage     = "run.usage"
	EventRunCompleted = "run.completed" // the agent said istari complete
	EventRunExited    = "run.exited"
	EventRunRejected  = "run.rejected" // code refused what the agent submitted
	EventRunAccepted  = "run.accepted" // code accepted a submit after a refusal
)

// Event types of the checks that code runs for a run (spec section 8:
// check.*), and the moments they run at.
const (
	EventCheckStarted = "check.started"
	EventCheckEnded   = "check.ended"

	MomentCheckpoint = "checkpoint" // istari checkpoint
	MomentPR         = "pr"         // istari pr open
)

// CheckEvent is the payload of a check.* event. Result (green, red, skipped or canceled) and
// Took, the duration in seconds, are only in check.ended.
type CheckEvent struct {
	Retry        bool     `json:"retry,omitempty"`
	LimitSeconds float64  `json:"limit_seconds,omitempty"`
	Check        string   `json:"check"`
	Moment       string   `json:"moment"`
	Result       string   `json:"result,omitempty"`
	Took         *float64 `json:"took,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Reuse        string   `json:"reuse,omitempty"`
}

const (
	runKind      = "run"
	runTokenKind = "run_token"
)

// Run states.
const (
	RunRunning = "running"
	RunEnded   = "ended"
)

// Codes of run token refusals.
const (
	CodeTokenInvalid = "token_invalid" // unknown, or its run ended or its lease expired
	CodeTokenScope   = "token_scope"   // the request is about another ticket or task
)

// Run is one attempt to execute a task by one agent (spec section 2).
type Run struct {
	CompletionRefusal string                     `json:"completion_refusal,omitempty"`
	ReviewInput       *journal.CandidateIdentity `json:"review_input,omitempty"`

	ID         string        `json:"id"`
	Task       string        `json:"task"`
	Ticket     string        `json:"ticket"`
	Project    string        `json:"project,omitempty"`
	Role       string        `json:"role"`
	Profile    string        `json:"profile"`
	Harness    string        `json:"harness"`
	Dir        string        `json:"dir"`
	Transcript string        `json:"transcript"`
	State      string        `json:"state"`
	Started    time.Time     `json:"started"`
	Ended      time.Time     `json:"ended,omitzero"`
	Timeout    time.Duration `json:"timeout"`
	BudgetUSD  float64       `json:"budget_usd,omitempty"` // the run's cap: what was left of its ticket's budget; 0: none
	Usage      harness.Usage `json:"usage"`
	Completed  string        `json:"completed,omitempty"` // what the agent said with istari complete
	Rejected   string        `json:"rejected,omitempty"`  // why code rejected what the agent submitted: the run fails unless a later submit is accepted
	Yielded    string        `json:"yielded,omitempty"`   // why code refused a submission for the ticket's state: the run ends without a result
	ExitCode   int           `json:"exit_code"`
	Reason     string        `json:"reason,omitempty"` // how the run ended
	// TranscriptRemoved is when the retention pass removed the transcript
	// (spec sections 8 and 12); zero: the transcript is kept.
	TranscriptRemoved time.Time `json:"transcript_removed,omitzero"`
	// Estimate is the running total of the run's run.usage events. It is
	// not a budget figure (spec section 7.5); whoami reads it, because the
	// retention pass may remove the events.
	Estimate harness.Usage `json:"estimate,omitzero"`

	version int64
}

// Agent is the run's actor.
func (r Run) Agent() string { return "agent:" + r.Profile }

// Runs keeps the record of runs and resolves run tokens.
type Runs struct {
	store store.Store
	tasks *core.Tasks
	clock func() time.Time
}

// NewRuns returns the runs on top of a store; tasks tells whose lease is
// current.
func NewRuns(s store.Store, tasks *core.Tasks, clock func() time.Time) *Runs {
	if clock == nil {
		clock = time.Now
	}
	return &Runs{store: s, tasks: tasks, clock: clock}
}

// Get returns one run.
func (r *Runs) Get(ctx context.Context, id string) (Run, error) {
	rec, err := r.store.Get(ctx, runKind, id)
	if errors.Is(err, store.ErrNotFound) {
		return Run{}, &core.Error{Code: core.CodeNotFound, Message: "run " + id + " does not exist"}
	}
	if err != nil {
		return Run{}, err
	}
	return decodeRun(rec)
}

// List returns every run ordered by id.
func (r *Runs) List(ctx context.Context) ([]Run, error) {
	recs, err := r.store.List(ctx, runKind)
	if err != nil {
		return nil, err
	}
	out := make([]Run, 0, len(recs))
	for _, rec := range recs {
		run, err := decodeRun(rec)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, nil
}

// ByToken returns the run a token belongs to, while the token is valid: the
// run is running and its agent holds the task's lease (spec section 7.2: the
// token lives as long as the lease).
func (r *Runs) ByToken(ctx context.Context, token string) (Run, error) {
	invalid := &core.Error{Code: CodeTokenInvalid, Message: "the run token is unknown or no longer valid"}
	rec, err := r.store.Get(ctx, runTokenKind, tokenHash(token))
	if errors.Is(err, store.ErrNotFound) {
		return Run{}, invalid
	}
	if err != nil {
		return Run{}, err
	}
	var ref struct {
		Run string `json:"run"`
	}
	if err := json.Unmarshal(rec.Data, &ref); err != nil {
		return Run{}, err
	}
	run, err := r.Get(ctx, ref.Run)
	if err != nil {
		return Run{}, err
	}
	if run.State != RunRunning {
		return Run{}, invalid
	}
	task, err := r.tasks.Get(ctx, run.Task)
	if err != nil {
		return Run{}, err
	}
	if task.State != core.TaskClaimed || task.Owner != run.Agent() || !r.clock().Before(task.LeaseUntil) {
		return Run{}, invalid
	}
	return run, nil
}

// Complete records that the agent of a running run said its work is done
// (istari complete). The runner completes the task when the process exits.
func (r *Runs) Complete(ctx context.Context, id, message string) (Run, error) {
	if message == "" {
		message = "done"
	}
	run, err := r.Get(ctx, id)
	if err != nil {
		return Run{}, err
	}
	if run.State != RunRunning {
		return Run{}, &core.Error{Code: core.CodeInvalidState, Message: "run " + id + " has ended"}
	}
	return r.update(ctx, id, EventRunCompleted, map[string]any{"run": id, "message": message}, func(run *Run) { run.Completed = message })
}

// Reject records that code rejected what the run's agent submitted, e.g. a
// malformed result: the task fails when the run ends, whatever it says,
// unless Accept clears the refusal first.
func (r *Runs) Reject(ctx context.Context, id, reason string) (Run, error) {
	return r.update(ctx, id, EventRunRejected, map[string]any{"run": id, "reason": reason}, func(run *Run) { run.Rejected = reason })
}

// Accept records that code accepted what the run's agent submitted: a result
// corrected after a refusal clears the refusal, and the run ends as its istari
// complete says (spec section 7.7). The run.rejected event stays in the log.
func (r *Runs) Accept(ctx context.Context, id string) (Run, error) {
	run, err := r.Get(ctx, id)
	if err != nil || run.Rejected == "" {
		return run, err
	}
	return r.update(ctx, id, EventRunAccepted, map[string]any{"run": id, "cleared": run.Rejected}, func(run *Run) { run.Rejected = "" })
}

// Yield records that code refused what the run's agent submitted because of
// the ticket's state, not the submission: the run ends without a result and
// its task is released, without spending an attempt (spec section 4.2). A
// rejection still wins over it.
func (r *Runs) Yield(ctx context.Context, id, reason string) (Run, error) {
	return r.update(ctx, id, "run.yielded", map[string]any{"run": id, "reason": reason}, func(run *Run) { run.Yielded = reason })
}

// EndLeftRunning ends every run still recorded as running, with the reason,
// in one run.exited event each. The daemon calls it on start, before any slot
// starts a run: no process owns such a run any more (spec section 7.2).
func (r *Runs) EndLeftRunning(ctx context.Context, reason string) error {
	runs, err := r.List(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.State != RunRunning {
			continue
		}
		if _, err := r.end(ctx, run.ID, reason, nil); err != nil {
			return err
		}
	}
	return nil
}

// EventRunTranscriptRemoved records that the retention pass removed a run's
// transcript.
const EventRunTranscriptRemoved = "run.transcript_removed"

// RemoveTranscripts removes every part of the transcript of each run that
// ended before endedBefore, and records the time of the removal on the run.
// The transcript of a running run is never removed (spec sections 8 and 12).
// It returns the number of runs whose transcript it removed.
func (r *Runs) RemoveTranscripts(ctx context.Context, endedBefore time.Time) (int, error) {
	runs, err := r.List(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, run := range runs {
		if run.State != RunEnded || !run.Ended.Before(endedBefore) || !run.TranscriptRemoved.IsZero() || run.Transcript == "" {
			continue
		}
		if err := removeTranscript(run.Transcript); err != nil {
			return removed, fmt.Errorf("run %s: %w", run.ID, err)
		}
		now := r.clock().UTC()
		if _, err := r.updateAs(ctx, "system", run.ID, EventRunTranscriptRemoved, map[string]any{"run": run.ID}, func(run *Run) { run.TranscriptRemoved = now }); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// runExit is how a run's process exited.
type runExit struct {
	code  int
	usage harness.Usage
}

// end records that the run ended with the reason, in one run.exited event.
// exit is nil when no process of this daemon saw the run end.
func (r *Runs) end(ctx context.Context, id, reason string, exit *runExit) (Run, error) {
	payload := map[string]any{"run": id, "reason": reason}
	if exit != nil {
		payload["exit_code"], payload["usage"] = exit.code, exit.usage
	}
	return r.update(ctx, id, EventRunExited, payload, func(run *Run) {
		run.State, run.Ended, run.Reason = RunEnded, r.clock().UTC(), reason
		if exit != nil {
			run.ExitCode, run.Usage = exit.code, exit.usage
		}
	})
}

// create records a new run and its token, with more changes in the same
// commit (a budget waiver the run uses).
func (r *Runs) create(ctx context.Context, run *Run, more ...store.Change) (token string, err error) {
	token = randomHex(32)
	data, _ := json.Marshal(map[string]string{"run": run.ID})
	run.State, run.Started = RunRunning, r.clock().UTC()
	return token, r.commit(ctx, run, EventRunStarted, run.Agent(),
		map[string]any{"run": run.ID, "task": run.Task, "role": run.Role, "profile": run.Profile, "harness": run.Harness, "dir": run.Dir, "transcript": run.Transcript},
		append([]store.Change{{Kind: runTokenKind, ID: tokenHash(token), Data: data}}, more...)...)
}

// update reloads the run, applies change and records it with an event of the
// run's agent.
func (r *Runs) update(ctx context.Context, id, typ string, payload map[string]any, change func(*Run)) (Run, error) {
	return r.updateAs(ctx, "", id, typ, payload, change)
}

// updateAs is update with the event's actor; "" is the run's agent.
func (r *Runs) updateAs(ctx context.Context, actor, id, typ string, payload map[string]any, change func(*Run)) (Run, error) {
	for {
		run, err := r.Get(ctx, id)
		if err != nil {
			return Run{}, err
		}
		change(&run)
		by := actor
		if by == "" {
			by = run.Agent()
		}
		err = r.commit(ctx, &run, typ, by, payload)
		if !errors.Is(err, store.ErrConflict) {
			return run, err
		}
	}
}

func (r *Runs) commit(ctx context.Context, run *Run, typ, actor string, payload map[string]any, more ...store.Change) error {
	data, err := json.Marshal(run)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(payload)
	changes := append([]store.Change{{Kind: runKind, ID: run.ID, Data: data, IfVersion: run.version}}, more...)
	_, err = r.store.Append(ctx, store.Event{Type: typ, At: r.clock().UTC(), Actor: actor, Project: run.Project, Ticket: run.Ticket, Payload: raw}, changes...)
	if err == nil {
		run.version++
	}
	return err
}

func decodeRun(rec store.Record) (Run, error) {
	var run Run
	if err := json.Unmarshal(rec.Data, &run); err != nil {
		return Run{}, fmt.Errorf("run %s: %w", rec.ID, err)
	}
	run.version = rec.Version
	return run, nil
}

// tokenHash is what istari keeps of a token: the token itself is only in the
// agent's environment.
func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n/2)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// RefuseCompletion retains the most recent refusal without rejecting a later valid submission.
func (r *Runs) RefuseCompletion(ctx context.Context, id, reason string) error {
	_, err := r.update(ctx, id, "run.completion_refused", map[string]any{"run": id, "reason": reason}, func(run *Run) { run.CompletionRefusal = reason })
	return err
}
