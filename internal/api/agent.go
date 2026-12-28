package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// CodeTokenForbidden refuses an operation that a run token may not perform.
const CodeTokenForbidden = "token_forbidden"

// agentOps are the operations a run token may perform. The agent commands of
// spec section 7.4 join them with their tickets.
var agentOps = []string{"delivery.submit", "whoami", "run.complete", "vcs.push", "checkpoint", "cycle.red", "cycle.green", "ticket.plan", "refine.submit", "plan.submit", "review.submit", "review.reply", "ask", "assume", "pr.open", "run.show", "run.logs", "ticket.show", "task.show"}

type runKey struct{}

// runOf returns the run of an agent's request.
func runOf(ctx context.Context) (runner.Run, bool) {
	run, ok := ctx.Value(runKey{}).(runner.Run)
	return run, ok
}

// asAgent checks a request made with a run token and returns it with the
// run's agent as its actor: the token must be valid, the operation one an
// agent may perform, and every ticket, task or run it names its run's own.
func (s *Server) asAgent(ctx context.Context, op string, raw json.RawMessage, token string) (runner.Run, json.RawMessage, error) {
	run, err := s.runs.ByToken(ctx, token)
	if err != nil {
		return runner.Run{}, nil, err
	}
	if !slices.Contains(agentOps, op) {
		return runner.Run{}, nil, &core.Error{Code: CodeTokenForbidden, Message: "a run token may not perform " + op}
	}
	if run.Role == "implementer" && run.Completed != "" && (op == "checkpoint" || op == "pr.open" || op == "vcs.push" || strings.HasPrefix(op, "cycle.")) {
		return runner.Run{}, nil, &core.Error{Code: core.CodeInvalidState, Message: "implementation is already complete. End this run without changing the candidate"}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return runner.Run{}, nil, errBadRequest{err}
	}
	scope := func(what, name string) error {
		return &core.Error{Code: runner.CodeTokenScope, Message: "the run token of " + run.Ticket + " may not act on " + what + " " + name}
	}
	for _, key := range []string{"ref", "ticket"} {
		var v string
		if json.Unmarshal(fields[key], &v) == nil && v != "" && v != run.Ticket {
			return runner.Run{}, nil, scope("ticket", v)
		}
	}
	var id string
	if json.Unmarshal(fields["id"], &id) == nil && id != "" {
		switch {
		case strings.HasPrefix(op, "task."):
			task, err := s.tasks.Get(ctx, id)
			if err != nil {
				return runner.Run{}, nil, err
			}
			if task.Ticket != run.Ticket {
				return runner.Run{}, nil, scope("task", id)
			}
		case strings.HasPrefix(op, "run.") && id != run.ID:
			return runner.Run{}, nil, scope("run", id)
		}
	}
	if _, ok := fields["actor"]; ok {
		fields["actor"], _ = json.Marshal(run.Agent())
		raw, _ = json.Marshal(fields)
	}
	return run, raw, nil
}

// yieldOnQuestion ends the run when istari ask or istari assume wrote a
// question: the ticket is held needs_input. It is not the agent's failure:
// its task waits for the answer without spending an attempt.
func (s *Server) yieldOnQuestion(ctx context.Context, run runner.Run, e journal.Entry, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if e.Kind == journal.Question {
		if _, err := s.runs.Yield(ctx, run.ID, "asked "+e.ID+": the ticket is held needs_input"); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// push pushes the worktree of an agent's run to its ticket branch, with a
// token the agent never sees.
func (s *Server) push(ctx context.Context, r PushRequest) error {
	run, isAgent := runOf(ctx)
	switch {
	case !isAgent:
		return &core.Error{Code: runner.CodeTokenInvalid, Message: "a push is an agent's: it needs the run token in ISTARI_TOKEN"}
	case run.Role != "implementer":
		return &core.Error{Code: CodeTokenForbidden, Message: "only the implementer pushes, not the " + run.Role}
	case s.vcs == nil || s.spaces == nil:
		return &core.Error{Code: core.CodeInvalidState, Message: "pushing is off: istari has no GitHub access"}
	}
	ws, err := s.spaces.Get(ctx, run.Ticket)
	if err != nil {
		return err
	}
	if ws.Branch == "" || ws.Dir != run.Dir {
		return &core.Error{Code: core.CodeInvalidState, Message: run.Ticket + " has no worktree of this run"}
	}
	target := r.Branch
	if target == "" {
		target = ws.Branch
	}
	token, err := s.vcs.Tokens().Token(ctx, ws.Repo)
	if err != nil {
		return err
	}
	url, private := s.spaces.PushTarget(ws.Repo)
	return vcs.Push(ctx, vcs.PushSpec{Worktree: ws.Dir, URL: url, Private: private, Own: ws.Branch, Target: target, Force: r.Force, Token: token})
}
