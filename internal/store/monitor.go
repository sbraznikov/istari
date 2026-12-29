package store

import (
	"context"
	"fmt"
	"time"
)

// Monitoring contains projection replacements and events from one transaction.
// An empty input cursor selects all records, including records from old schemas.
type Monitoring struct {
	Cursor  Cursor
	Records []Record
	Events  []Event
}

// Monitor reads selected projection kinds and events through one high-water mark.
// Retained event cursors remain valid after event deletion, as in Read.
func (s *SQLite) Monitor(ctx context.Context, after Cursor, kinds []string) (Monitoring, error) {
	from, err := seqOf(after)
	if err != nil {
		return Monitoring{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Monitoring{}, fmt.Errorf("store: monitor: %w", err)
	}
	defer tx.Rollback() // a read has no changes to retain
	var high int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)`).Scan(&high); err != nil {
		return Monitoring{}, fmt.Errorf("store: monitor cursor: %w", err)
	}
	if from > high {
		return Monitoring{}, fmt.Errorf("store: monitor: %w", ErrInvalidCursor)
	}
	out := Monitoring{Cursor: cursorOf(high)}
	for _, kind := range kinds {
		query := `SELECT id, data, version FROM records WHERE kind = ? AND last_seq > ? AND last_seq <= ? ORDER BY id`
		lower := from
		if after == "" {
			lower = -1
		}
		rows, err := tx.QueryContext(ctx, query, kind, lower, high)
		if err != nil {
			return Monitoring{}, fmt.Errorf("store: monitor records: %w", err)
		}
		for rows.Next() {
			r := Record{Kind: kind}
			var data []byte
			if err := rows.Scan(&r.ID, &data, &r.Version); err != nil {
				rows.Close()
				return Monitoring{}, fmt.Errorf("store: monitor record: %w", err)
			}
			r.Data = data
			out.Records = append(out.Records, r)
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return Monitoring{}, fmt.Errorf("store: monitor records: %w", err)
		}
		if closeErr != nil {
			return Monitoring{}, fmt.Errorf("store: monitor records: %w", closeErr)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, type, at, actor, project, ticket, task, run, payload FROM events WHERE seq > ? AND seq <= ? ORDER BY seq`, from, high)
	if err != nil {
		return Monitoring{}, fmt.Errorf("store: monitor events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		var seq, at int64
		var payload []byte
		if err := rows.Scan(&seq, &e.Type, &at, &e.Actor, &e.Project, &e.Ticket, &e.Task, &e.Run, &payload); err != nil {
			return Monitoring{}, fmt.Errorf("store: monitor event: %w", err)
		}
		e.Cursor, e.At = cursorOf(seq), time.Unix(0, at).UTC()
		e.Payload = payload
		out.Events = append(out.Events, e)
	}
	if err := rows.Err(); err != nil {
		return Monitoring{}, fmt.Errorf("store: monitor events: %w", err)
	}
	return out, nil
}
