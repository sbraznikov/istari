package api_test

import (
	"encoding/json"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

func TestContentReturnsTheTrackerMarkdown(t *testing.T) {
	t.Parallel()
	const body = "## Context\n\nОписание — Unicode ✓\n\n## Acceptance criteria\n\n- [x] Done\n- [ ] Next\n"
	gh := githubtest.New(t)
	gh.Seed("Content", body, "alex")
	srv := api.NewServer(heldOnNeed(t, true), api.ServerOptions{Tracker: github.New(github.Options{BaseURL: gh.URL, Token: gh.Token}), Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(srv.Close)
	code, raw := post(t, srv, "ticket.content", `{"ref":"gh:acme/web#1"}`)
	if code != 200 {
		t.Fatalf("content status = %d: %s, want 200", code, raw)
	}
	var got struct{ Ref, Body string }
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.Ref != dependent || got.Body != body {
		t.Fatalf("content = %+v, want ref %s and body %q", got, dependent, body)
	}
}
