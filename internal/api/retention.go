package api

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// EventRetentionPassed records one retention pass (spec sections 8 and 12).
const EventRetentionPassed = "retention.passed"

// keptEvents are the type prefixes of the events that the delete of
// retention.events keeps at any age (spec section 12, [retention]): code
// reads them from the start of a ticket's log as state, and an open ticket
// can be older than after.
//
//   - journal.: the journal (tickets/journal Read, Stored).
//   - ticket.plan_created: a repeat of a keyed plan (planAgain).
//   - gate.approved: the merge gate approval (gateApproval).
//   - ticket.round_granted: a repeat of a keyed grant (lastGrant).
//   - ticket.transitioned: the split of a ticket (runner Workspaces.split).
//   - ticket.hold_set, ticket.hold_cleared: a repeat that must not undo a
//     later hold (holdChangedSince).
//   - merge.auto_: the last auto-merge decision (waitingForApproval, pipeline).
//   - vcs.closed: the closed pull request of a ticket (vcs Watch).
var keptEvents = []string{
	journal.EventPrefix,
	EventPlanCreated,
	EventGateApproved,
	core.EventTicketRoundGranted,
	core.EventTicketTransitioned,
	core.EventTicketHoldSet,
	core.EventTicketHoldCleared,
	"merge.auto_",
	vcs.EventClosed,
}

// retentionTable is one table of a retention.passed payload: its mode and
// the number of items the pass removed.
type retentionTable struct {
	Table   string `json:"table"`
	Mode    string `json:"mode"`
	Removed int    `json:"removed"`
}

// retentionPass returns the retention pass of the scheduler. It removes the
// old data of each table with mode delete that has its removal, then records
// one retention.passed event with each table of r. The events, the
// transcripts, the daemon_log (the rotated log files of daemonLog), the
// workspaces (the worktrees of finished tickets), the repos (the unused
// clones of repositories that no project names) and the branches of repos
// tables have their removal.
func (s *Server) retentionPass(r config.Retention, repos []string, daemonLog *DaemonLog) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		now := s.clock()
		// The server sets s.runs after it makes this pass, so the pass reads
		// the removals when it runs.
		removals := map[string]func(ctx context.Context, before time.Time) (int, error){
			"events": func(ctx context.Context, before time.Time) (int, error) {
				return s.store.DeleteEvents(ctx, before, keptEvents)
			},
			"transcripts": s.runs.RemoveTranscripts,
			"branches": func(ctx context.Context, before time.Time) (int, error) {
				return s.removeBranches(ctx, repos, before)
			},
		}
		// A failed removal of a rotated log file, a worktree or a clone does
		// not stop the pass: the event still records the items that were
		// removed.
		files := map[string]func(ctx context.Context, before time.Time) (int, error){
			"daemon_log": func(_ context.Context, before time.Time) (int, error) {
				if daemonLog == nil {
					return 0, nil
				}
				return daemonLog.removeRotatedBefore(before)
			},
			"workspaces": func(ctx context.Context, _ time.Time) (int, error) {
				return s.removeFinishedWorktrees(ctx)
			},
			"repos": func(ctx context.Context, _ time.Time) (int, error) {
				if s.spaces == nil {
					return 0, nil
				}
				return s.spaces.RemoveUnusedClones(ctx, repos, r.Repos.Age())
			},
		}
		rules := r.Tables()
		tables := make([]retentionTable, len(rules))
		var removeErrs []error
		for i, table := range rules {
			tables[i] = retentionTable{Table: table.Name, Mode: table.Rule.Mode}
			if table.Rule.Mode != config.RetentionDelete {
				continue
			}
			before := now.Add(-table.Rule.Age())
			if remove, ok := files[table.Name]; ok {
				removed, err := remove(ctx, before)
				tables[i].Removed = removed
				removeErrs = append(removeErrs, err)
				continue
			}
			remove, ok := removals[table.Name]
			if !ok {
				continue
			}
			removed, err := remove(ctx, before)
			if err != nil {
				return err
			}
			tables[i].Removed = removed
		}
		payload, err := json.Marshal(map[string]any{"tables": tables})
		if err != nil {
			return err
		}
		_, err = s.store.Append(ctx, store.Event{Type: EventRetentionPassed, At: now, Actor: "system", Payload: payload})
		return errors.Join(append(removeErrs, err)...)
	}
}

// removeFinishedWorktrees removes the worktrees of the finished tickets whose
// retention.workspaces time is over. It returns how many it removed. Without
// workspaces it removes none.
func (s *Server) removeFinishedWorktrees(ctx context.Context) (int, error) {
	if s.spaces == nil {
		return 0, nil
	}
	all, err := s.tickets.List(ctx)
	if err != nil {
		return 0, err
	}
	return s.spaces.RemoveFinished(ctx, s.configured(all))
}

// removeBranches removes, on the code host, the ticket branches of repos
// whose tickets finished before before (spec section 12). It returns how many
// it removed. Without workspaces istari does not reach the code host with
// git, and removes none.
func (s *Server) removeBranches(ctx context.Context, repos []string, before time.Time) (int, error) {
	if s.spaces == nil {
		return 0, nil
	}
	removed := 0
	for _, repo := range repos {
		url, private := s.spaces.PushTarget(repo)
		remote := vcs.Remote{URL: url, Private: private}
		if s.vcs != nil {
			token, err := s.vcs.Tokens().Token(ctx, repo)
			if err != nil {
				return removed, err
			}
			remote.Token = token
		}
		branches, defaultBranch, err := vcs.RemoteBranches(ctx, remote)
		if err != nil {
			return removed, err
		}
		var gone []string
		for _, branch := range branches {
			if branch == defaultBranch {
				continue
			}
			expired, err := s.branchExpired(ctx, repo, branch, before)
			if err != nil {
				return removed, err
			}
			if !expired {
				continue
			}
			if err := vcs.DeleteBranch(ctx, remote, branch); err != nil {
				return removed, err
			}
			gone = append(gone, branch)
		}
		removed += len(gone)
		if err := s.spaces.ForgetRemoteBranches(ctx, repo, gone); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// branchExpired tells whether branch of repo is the branch of a ticket that
// finished before before, whose pull request is merged or closed or that has
// none. A branch without the istari/ prefix or without a ticket in istari is
// not.
func (s *Server) branchExpired(ctx context.Context, repo, branch string, before time.Time) (bool, error) {
	rest, ok := strings.CutPrefix(branch, runner.BranchPrefix)
	if !ok {
		return false, nil
	}
	key, _, _ := strings.Cut(rest, "/")
	if _, err := strconv.Atoi(key); err != nil {
		return false, nil
	}
	ref := "gh:" + repo + "#" + key
	tk, err := s.tickets.Get(ctx, ref)
	var ce *core.Error
	if errors.As(err, &ce) && ce.Code == core.CodeNotFound {
		return false, nil
	}
	if err != nil || !tk.State.Finished() {
		return false, err
	}
	finished, err := s.finishedAt(ctx, tk)
	// Without a recorded finish the age is unknown: the branch stays.
	if err != nil || finished.IsZero() || !finished.Before(before) {
		return false, err
	}
	// Removing the branch would close an open pull request.
	pr, ok, err := s.pullRequestOf(ctx, tk)
	return err == nil && (!ok || pr.Done), err
}

// finishedAt returns when the finished ticket last moved into its state. When
// the events removal removed the ticket.transitioned event of that move, it
// returns the last change of the ticket: that change is not earlier than the
// finish, so the branch is never removed too early.
func (s *Server) finishedAt(ctx context.Context, tk core.Ticket) (time.Time, error) {
	events, err := s.store.Read(ctx, "", store.Filter{Ticket: tk.Ref, TypePrefix: core.EventTicketTransitioned}, 0)
	if err != nil {
		return time.Time{}, err
	}
	at := tk.Updated
	for _, e := range events {
		var p struct {
			To core.TicketState `json:"to"`
		}
		if json.Unmarshal(e.Payload, &p) == nil && p.To == tk.State {
			at = e.At
		}
	}
	return at, nil
}
