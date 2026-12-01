package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/store"
)

// EventRetentionPassed records one retention pass (spec sections 8 and 12).
const EventRetentionPassed = "retention.passed"

// retentionTable is one table of a retention.passed payload: its mode and
// the number of items the pass removed.
type retentionTable struct {
	Table   string `json:"table"`
	Mode    string `json:"mode"`
	Removed int    `json:"removed"`
}

// retentionPass returns the retention pass of the scheduler. It removes the
// worktrees and the clones that their tables let it remove, and records one
// retention.passed event with each table of r and the number of items it
// removed. The other tables have no removal yet (the child tickets of #318
// add them), so they remove 0 items, also with mode delete. The event is
// recorded also when a removal fails.
func (s *Server) retentionPass(r config.Retention) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		removed := map[string]int{}
		var errs []error
		if s.spaces != nil {
			workspaces, repos, err := s.removeRetained(ctx, r)
			removed["workspaces"], removed["repos"] = workspaces, repos
			errs = append(errs, err)
		}
		rules := r.Tables()
		tables := make([]retentionTable, len(rules))
		for i, table := range rules {
			tables[i] = retentionTable{Table: table.Name, Mode: table.Rule.Mode, Removed: removed[table.Name]}
		}
		payload, err := json.Marshal(map[string]any{"tables": tables})
		if err != nil {
			return err
		}
		_, err = s.store.Append(ctx, store.Event{Type: EventRetentionPassed, At: s.clock(), Actor: "system", Payload: payload})
		return errors.Join(append(errs, err)...)
	}
}

// removeRetained removes the worktrees of finished tickets whose time is over
// and, with retention.repos mode delete, the unused clones of repositories
// that no project names. It returns the numbers it removed.
func (s *Server) removeRetained(ctx context.Context, r config.Retention) (workspaces, repos int, err error) {
	all, err := s.tickets.List(ctx)
	if err != nil {
		return 0, 0, err
	}
	workspaces, wsErr := s.spaces.RemoveFinished(ctx, s.configured(all))
	var reposErr error
	if r.Repos.Mode == config.RetentionDelete {
		repos, reposErr = s.spaces.RemoveUnusedClones(ctx, slices.Collect(maps.Keys(s.repos)), r.Repos.Age())
	}
	return workspaces, repos, errors.Join(wsErr, reposErr)
}
