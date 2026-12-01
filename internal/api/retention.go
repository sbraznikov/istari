package api

import (
	"context"
	"encoding/json"
	"errors"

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

// retentionPass returns the retention pass of the scheduler. It records one
// retention.passed event with each table of r. With mode delete, the
// daemon_log table removes the rotated log files of daemonLog older than
// its after. The other kinds of data have no removal yet (the child tickets
// of #318 add them), so their tables remove 0 items, also with mode delete.
func (s *Server) retentionPass(r config.Retention, daemonLog *DaemonLog) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		now := s.clock()
		rules := r.Tables()
		tables := make([]retentionTable, len(rules))
		// A failed removal does not stop the pass: the event still records
		// the items that were removed.
		var removeErr error
		for i, table := range rules {
			tables[i] = retentionTable{Table: table.Name, Mode: table.Rule.Mode}
			if table.Name == "daemon_log" && table.Rule.Mode == config.RetentionDelete && daemonLog != nil {
				tables[i].Removed, removeErr = daemonLog.removeRotatedBefore(now.Add(-table.Rule.Age()))
			}
		}
		payload, err := json.Marshal(map[string]any{"tables": tables})
		if err != nil {
			return err
		}
		_, err = s.store.Append(ctx, store.Event{Type: EventRetentionPassed, At: now, Actor: "system", Payload: payload})
		return errors.Join(removeErr, err)
	}
}
