package api

import (
	"context"
	"encoding/json"
	"errors"
	"time"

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
// old data of each table with mode delete that has its removal, then records
// one retention.passed event with each table of r. The events, the
// transcripts and the daemon_log tables (the rotated log files of daemonLog)
// have their removal yet (the other child tickets of #318 add theirs); the
// other tables remove 0 items, also with mode delete.
func (s *Server) retentionPass(r config.Retention, daemonLog *DaemonLog) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		now := s.clock()
		// The server sets s.runs after it makes this pass, so the pass reads
		// the removals when it runs.
		removals := map[string]func(ctx context.Context, before time.Time) (int, error){
			"events":      s.store.DeleteEvents,
			"transcripts": s.runs.RemoveTranscripts,
		}
		rules := r.Tables()
		tables := make([]retentionTable, len(rules))
		// A failed removal of a rotated log file does not stop the pass: the
		// event still records the items that were removed.
		var removeErr error
		for i, table := range rules {
			tables[i] = retentionTable{Table: table.Name, Mode: table.Rule.Mode}
			if table.Rule.Mode != config.RetentionDelete {
				continue
			}
			before := now.Add(-table.Rule.Age())
			if table.Name == "daemon_log" {
				if daemonLog != nil {
					tables[i].Removed, removeErr = daemonLog.removeRotatedBefore(before)
				}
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
		return errors.Join(removeErr, err)
	}
}
