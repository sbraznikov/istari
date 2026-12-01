package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
)

// stepClock is the controlled clock of a stepped server.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// retentionFixture is a stepped server with a controlled clock over a store
// of runs whose transcripts are in dir.
type retentionFixture struct {
	srv   *api.Server
	store store.Store
	clock *stepClock
	dir   string
}

func newRetentionFixture(t *testing.T, transcripts config.RetentionRule) *retentionFixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	retention := config.DefaultRetention()
	retention.Transcripts = transcripts
	c := &stepClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now, Stepped: true, Retention: &retention})
	t.Cleanup(srv.Close)
	return &retentionFixture{srv: srv, store: s, clock: c, dir: t.TempDir()}
}

// run puts a run in the store, as the runner records it, with a transcript
// of the given number of parts. A zero ended is a running run.
func (f *retentionFixture) run(t *testing.T, id string, started, ended time.Time, parts int) runner.Run {
	t.Helper()
	run := runner.Run{ID: id, Task: "t_" + id, Ticket: "gh:acme/web#1", Role: "implementer", Profile: "implementer-1",
		Transcript: filepath.Join(f.dir, id+".jsonl"), State: runner.RunRunning, Started: started}
	if !ended.IsZero() {
		run.State, run.Ended = runner.RunEnded, ended
	}
	for _, p := range f.parts(run, parts) {
		if err := os.WriteFile(p, []byte(`{"kind":"text","text":"working"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(context.Background(), store.Event{Type: runner.EventRunStarted, At: started, Actor: run.Agent()},
		store.Change{Kind: "run", ID: id, Data: data}); err != nil {
		t.Fatal(err)
	}
	return run
}

// parts returns the paths of the first n parts of the run's transcript:
// <run>.jsonl, <run>.1.jsonl, <run>.2.jsonl…
func (f *retentionFixture) parts(run runner.Run, n int) []string {
	paths := []string{run.Transcript}
	for i := 1; i < n; i++ {
		paths = append(paths, filepath.Join(f.dir, run.ID+"."+strconv.Itoa(i)+".jsonl"))
	}
	return paths[:n]
}

func (f *retentionFixture) step(t *testing.T) {
	t.Helper()
	if err := f.srv.Step(context.Background(), api.LoopScheduler); err != nil {
		t.Fatal(err)
	}
}

func (f *retentionFixture) show(t *testing.T, id string) runner.Run {
	t.Helper()
	code, body := post(t, f.srv, "run.show", `{"id":"`+id+`"}`)
	if code != http.StatusOK {
		t.Fatalf("run.show %s = %d %s", id, code, body)
	}
	var run runner.Run
	if err := json.Unmarshal([]byte(body), &run); err != nil {
		t.Fatal(err)
	}
	return run
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestWithTranscriptsKeptTheRetentionPassRemovesNoTranscript(t *testing.T) {
	t.Parallel()
	f := newRetentionFixture(t, config.DefaultRetention().Transcripts)
	now := f.clock.Now()
	old := f.run(t, "r_old", now.Add(-60*24*time.Hour), now.Add(-59*24*time.Hour), 2)
	f.step(t)
	for _, p := range f.parts(old, 2) {
		if !exists(p) {
			t.Errorf("%s of a run that ended 59 days ago is removed with mode keep", p)
		}
	}
	if got := f.show(t, old.ID).TranscriptRemoved; !got.IsZero() {
		t.Errorf("transcript_removed = %v, want none", got)
	}
}

func TestTheRetentionPassRemovesOnlyTheTranscriptsOfRunsThatEndedBeforeAfter(t *testing.T) {
	t.Parallel()
	f := newRetentionFixture(t, config.RetentionRule{Mode: "delete", After: "1h"})
	now := f.clock.Now()
	old := f.run(t, "r_old", now.Add(-3*time.Hour), now.Add(-2*time.Hour), 2)
	young := f.run(t, "r_young", now.Add(-time.Hour), now.Add(-30*time.Minute), 1)
	running := f.run(t, "r_running", now.Add(-3*time.Hour), time.Time{}, 1)

	f.step(t)
	for _, p := range f.parts(old, 2) {
		if exists(p) {
			t.Errorf("after the first step: %s of a run that ended 2h ago is still there", p)
		}
	}
	if got := f.show(t, old.ID).TranscriptRemoved; !got.Equal(now) {
		t.Errorf("transcript_removed of %s = %v, want the time of the pass %v", old.ID, got, now)
	}
	if !exists(young.Transcript) || !exists(running.Transcript) {
		t.Errorf("after the first step: the transcript of the run that ended 30m ago or of the running run is removed")
	}

	f.clock.Advance(time.Hour)
	f.step(t)
	if exists(young.Transcript) {
		t.Errorf("after the second step: the transcript of the run that ended 1h30m ago is still there")
	}
	if !exists(running.Transcript) {
		t.Errorf("after the second step: the transcript of the running run is removed")
	}
	if got := f.show(t, running.ID).TranscriptRemoved; !got.IsZero() {
		t.Errorf("transcript_removed of the running run = %v, want none", got)
	}
	events, err := f.store.Read(context.Background(), "", store.Filter{TypePrefix: api.EventRetentionPassed}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("retention.passed events = %d, want 2", len(events))
	}
	if !strings.Contains(string(events[1].Payload), `{"table":"transcripts","mode":"delete","removed":1}`) {
		t.Errorf("the second retention.passed = %s, want 1 removed transcript", events[1].Payload)
	}
}
