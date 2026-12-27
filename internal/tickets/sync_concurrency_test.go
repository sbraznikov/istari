package tickets_test

import (
	"context"
	"errors"
	"strings"

	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/standard"
)

// heldList holds the first issue list response for acme/slow.
type heldList struct {
	http.RoundTripper
	once             sync.Once
	entered, release chan struct{}
}

func (h *heldList) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := h.RoundTripper.RoundTrip(r)
	if err == nil && r.URL.Path == "/repos/acme/slow/issues" {
		h.once.Do(func() {
			close(h.entered)
			select {
			case <-h.release:
			case <-r.Context().Done():
			}
		})
	}
	return res, err
}

func TestASlowRepositoryDoesNotBlockCreationAndAdmissionInAnother(t *testing.T) {
	t.Parallel()
	repos := []tickets.SyncRepo{{Repo: "acme/slow", Project: "slow", LabelOnly: true, Trusted: []string{"alex"}}, {Repo: githubtest.Repo, Project: "web", LabelOnly: true, Trusted: []string{"alex"}}}
	f := newSyncOf(t, repos)
	n := f.gh.SeedIn("acme/slow", "Slow ticket", strings.ReplaceAll(conforming, "acme/web", "acme/slow"), "alex")
	slow := tickets.Ref{Provider: "gh", Repo: "acme/slow", Number: n}
	base := http.DefaultTransport.(*http.Transport).Clone()
	defer base.CloseIdleConnections()
	h := &heldList{RoundTripper: base, entered: make(chan struct{}), release: make(chan struct{})}
	p := github.New(github.Options{BaseURL: f.gh.URL, Token: f.gh.Token, HTTPClient: &http.Client{Transport: h}})
	s := tickets.NewSyncer(p, f.tickets, f.store, repos, tickets.SyncOptions{Standards: standard.ForTracker{Tracker: p, DefaultPriority: "P2"}})
	run, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { s.Run(run, time.Hour) })
	release := sync.OnceFunc(func() { close(h.release) })
	defer func() { release(); stop(); wg.Wait() }()
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduled sync did not reach the slow repository")
	}
	issue, err := p.Create(ctx, tickets.Draft{Repo: githubtest.Repo, Title: "Limits", Body: conforming})
	if err != nil {
		t.Fatal(err)
	}
	ref := issue.Ref.String()
	done := make(chan error, 1)
	wg.Go(func() {
		if err := s.Created(run, "human:alex", []tickets.Ref{issue.Ref}, ""); err != nil {
			done <- err
			return
		}
		done <- s.Ready(run, "alex", ref)
	})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("creation or admission waited for the other repository")
	}
	check := func() {
		t.Helper()
		local, err := f.tickets.Get(ctx, ref)
		if err != nil || local.State != core.TicketReady {
			t.Fatalf("local state %s, error %v, want ready", local.State, err)
		}
		remote, err := p.Get(ctx, issue.Ref)
		if err != nil || remote.State.State != core.TicketReady || f.gh.IssueCount() != 2 {
			t.Fatalf("tracker state %s, error %v, want ready and no duplicates", remote.State.State, err)
		}
	}
	check()
	// The manual sync and a write to the slow ticket must wait. A
	// canceled waiter must leave before the tracker responds.
	manual := make(chan error, 1)
	wg.Go(func() { _, err := s.Sync(run); manual <- err })
	wait, cancel := context.WithTimeout(run, 100*time.Millisecond)
	defer cancel()
	wg.Go(func() { done <- s.Ready(wait, "alex", slow.String()) })
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("same repository write: %v, want deadline", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled write still waits for the tracker")
	}
	wg.Go(func() { done <- s.Ready(run, "alex", slow.String()) })
	release()
	for name, ch := range map[string]chan error{"manual sync": manual, "admission": done} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not finish after release", name)
		}
	}
	check()
	for _, candidate := range []tickets.Ref{issue.Ref, slow} {
		local, err := f.tickets.Get(ctx, candidate.String())
		if err != nil || local.State != core.TicketReady {
			t.Fatalf("%s: %s, %v, want ready", candidate, local.State, err)
		}
		remote, err := p.Get(ctx, candidate)
		if err != nil || remote.State.State != core.TicketReady {
			t.Fatalf("%s tracker: %s, %v, want ready", candidate, remote.State.State, err)
		}
	}
}
