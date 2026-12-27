package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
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

func TestContentRefreshesOnlyTheSelectedRepository(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	bodies := map[string]string{"/repos/acme/web/issues/1": "Web", "/repos/acme/api/issues/1": "API"}
	var paths []string
	conditional := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		body, ok := bodies[r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			w.WriteHeader(404)
			return
		}
		etag := `"` + body + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			conditional++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"number": 1, "body": body}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	srv := api.NewServer(heldOnNeed(t, true), api.ServerOptions{Tracker: github.New(github.Options{BaseURL: upstream.URL, Token: "secret"}), Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}, {Repo: "acme/api", Project: "api"}}})
	t.Cleanup(srv.Close)
	if code, raw := post(t, srv, "ticket.create", `{"actor":"human:alex","ref":"gh:acme/api#1","project":"api"}`); code != 200 {
		t.Fatalf("create = %d: %s", code, raw)
	}
	for i, tc := range []struct{ ref, body string }{
		{dependent, "Web"}, {"gh:acme/api#1", "API"}, {dependent, "Web edited"}, {"gh:acme/api#1", "API"},
	} {
		if i == 2 {
			mu.Lock()
			bodies["/repos/acme/web/issues/1"] = "Web edited"
			mu.Unlock()
		}
		code, raw := post(t, srv, "ticket.content", `{"ref":"`+tc.ref+`"}`)
		var got api.TicketContent
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		if code != 200 || got.Ref != tc.ref || got.Body != tc.body {
			t.Fatalf("content = %d %+v, want %s %q", code, got, tc.ref, tc.body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 4 || conditional != 1 {
		t.Fatalf("requests = %v, conditional = %d, want four selected reads and one unchanged read", paths, conditional)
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
