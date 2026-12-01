package api

import (
	"context"
	"encoding/json"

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
// data of each table with mode delete that has its removal, and records one
// retention.passed event with each table of r. Only transcripts have their
// removal yet (the other child tickets of #318 add theirs); the other tables
// remove 0 items, also with mode delete.
func (s *Server) retentionPass(r config.Retention) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		rules := r.Tables()
		tables := make([]retentionTable, len(rules))
		for i, table := range rules {
			tables[i] = retentionTable{Table: table.Name, Mode: table.Rule.Mode}
			if table.Name != "transcripts" || table.Rule.Mode != config.RetentionDelete {
				continue
			}
			removed, err := s.runs.RemoveTranscripts(ctx, s.clock().Add(-table.Rule.Age()))
			if err != nil {
				return err
			}
			tables[i].Removed = removed
		}
		payload, err := json.Marshal(map[string]any{"tables": tables})
		if err != nil {
			return err
		}
		_, err = s.store.Append(ctx, store.Event{Type: EventRetentionPassed, At: s.clock(), Actor: "system", Payload: payload})
		return err
	}
}
