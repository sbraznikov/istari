package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sbraznikov/istari/internal/store"
)

func TestMonitoringReadKeepsRecordsAndCursorTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	first, err := s.Append(ctx, store.Event{Type: "example.created"}, store.Change{Kind: "run", ID: "r1", Data: []byte(`{"cost":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		after   store.Cursor
		records int
	}{
		{"bootstrap", "", 1},
		{"unchanged", first.Cursor, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			view, err := s.Monitor(ctx, tc.after, []string{"run"})
			if err != nil {
				t.Fatal(err)
			}
			if view.Cursor != first.Cursor || len(view.Records) != tc.records {
				t.Fatalf("monitor = %v, want cursor %s and %d records", view, first.Cursor, tc.records)
			}
		})
	}
}

func TestMonitoringBootstrapsRecordsFromThePreviousSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE events (seq INTEGER PRIMARY KEY AUTOINCREMENT, type TEXT NOT NULL, at INTEGER NOT NULL, actor TEXT NOT NULL, project TEXT NOT NULL, ticket TEXT NOT NULL, task TEXT NOT NULL, run TEXT NOT NULL, payload BLOB);
	CREATE TABLE records (kind TEXT NOT NULL, id TEXT NOT NULL, data BLOB NOT NULL, version INTEGER NOT NULL, PRIMARY KEY(kind,id));
	INSERT INTO records VALUES ('run','old','{"cost":2}',1);
	PRAGMA user_version=2;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	view, err := s.Monitor(context.Background(), "", []string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Records) != 1 || string(view.Records[0].Data) != `{"cost":2}` {
		t.Fatalf("bootstrap = %+v, want old run", view)
	}
	idle, err := s.Monitor(context.Background(), view.Cursor, []string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if len(idle.Records) != 0 {
		t.Fatalf("idle records = %+v, want none", idle.Records)
	}
}

func TestMonitoringBoundsConcurrentReplacementsToItsEvents(t *testing.T) {
	t.Parallel()
	s, err := store.Open(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := context.Background()
	failure := make(chan error, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		for i := range 100 {
			data, err := json.Marshal(i)
			if err != nil {
				failure <- err
				return
			}
			if _, err := s.Append(ctx, store.Event{Type: "run.updated", Payload: data}, store.Change{Kind: "run", ID: "r1", IfVersion: int64(i), Data: data}); err != nil {
				failure <- err
				return
			}
		}
	})
	var cursor store.Cursor
	read := func() {
		t.Helper()
		view, err := s.Monitor(ctx, cursor, []string{"run"})
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Events) > 0 {
			last := view.Events[len(view.Events)-1]
			if view.Cursor != last.Cursor || len(view.Records) != 1 || string(view.Records[0].Data) != string(last.Payload) {
				t.Fatalf("atomic update = %+v, want record matching last event", view)
			}
		} else if len(view.Records) > 0 {
			t.Fatalf("records without events = %+v", view)
		}
		cursor = view.Cursor
	}
	for range 100 {
		read()
	}
	wg.Wait()
	select {
	case err := <-failure:
		t.Fatal(err)
	default:
	}
	read()
}

func TestMonitoringDeltaExcludesConflictingWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	first, err := s.Append(ctx, store.Event{Type: "example.created"}, store.Change{Kind: "run", ID: "r1", Data: []byte(`{"cost":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Append(ctx, store.Event{Type: "example.conflicted"}, store.Change{Kind: "run", ID: "r1", Data: []byte(`{"cost":9}`)})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("append error = %v, want conflict", err)
	}
	view, err := s.Monitor(ctx, first.Cursor, []string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if view.Cursor != first.Cursor || len(view.Records) != 0 || len(view.Events) != 0 {
		t.Fatalf("conflicting delta = %v, want unchanged", view)
	}
	next, err := s.Append(ctx, store.Event{Type: "example.corrected"}, store.Change{Kind: "run", ID: "r1", IfVersion: 1, Data: []byte(`{"cost":2}`)})
	if err != nil {
		t.Fatal(err)
	}
	view, err = s.Monitor(ctx, first.Cursor, []string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	if view.Cursor != next.Cursor || len(view.Records) != 1 || string(view.Records[0].Data) != `{"cost":2}` || len(view.Events) != 1 {
		t.Fatalf("next delta = %v, want corrected run and event", view)
	}
}
