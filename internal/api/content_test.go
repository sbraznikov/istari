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

func TestContentKeepsMissingSectionsAndExcludesWorkStateAndComments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, want string }{
		{"empty", "", ""},
		{"missing sections", "Only a description.\n", "Only a description.\n"},
		{"work state", "Before.\n\n<!-- istari:work-state:start -->\n### Work state\nGenerated\n<!-- istari:work-state:end -->\n\nAfter.\n", "Before.\n\n\nAfter.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh := githubtest.New(t)
			gh.Seed("Content", tc.body, "alex")
			gh.HumanComment(1, "alex", "Istari journal entry stays separate")
			srv := api.NewServer(heldOnNeed(t, true), api.ServerOptions{Tracker: github.New(github.Options{BaseURL: gh.URL, Token: gh.Token}), Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
			t.Cleanup(srv.Close)
			code, raw := post(t, srv, "ticket.content", `{"ref":"gh:acme/web#1"}`)
			var got struct{ Ref, Body string }
			if code != 200 {
				t.Fatalf("content status = %d: %s, want 200", code, raw)
			}
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			if got.Body != tc.want {
				t.Fatalf("body = %q, want %q", got.Body, tc.want)
			}
		})
	}
}
