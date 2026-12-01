package api

import (
	"context"
	"encoding/json"
	"time"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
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
// one retention.passed event with each table of r. Only the events and the
// transcripts tables have their removal yet (the other child tickets of #318
// add theirs); the other tables remove 0 items, also with mode delete.
func (s *Server) retentionPass(r config.Retention) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		// The server sets s.runs after it makes this pass, so the pass reads
		// the removals when it runs.
		removals := map[string]func(ctx context.Context, before time.Time) (int, error){
			"events": func(ctx context.Context, before time.Time) (int, error) {
				return s.store.DeleteEvents(ctx, before, keptEvents)
			},
			"transcripts": s.runs.RemoveTranscripts,
		}
		rules := r.Tables()
		tables := make([]retentionTable, len(rules))
		for i, table := range rules {
			tables[i] = retentionTable{Table: table.Name, Mode: table.Rule.Mode}
			remove, ok := removals[table.Name]
			if !ok || table.Rule.Mode != config.RetentionDelete {
				continue
			}
			removed, err := remove(ctx, s.clock().Add(-table.Rule.Age()))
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
