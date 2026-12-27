package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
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

func TestContentReadsKeepStateAndJournalAndDenyAgentTokens(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/web/issues/1" {
			t.Errorf("tracker request = %s %s, want selected issue GET", r.Method, r.URL.Path)
		}
		if _, err := w.Write([]byte(`{"number":1,"body":"Description","labels":[{"name":"istari:ready"}]}`)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	s := heldOnNeed(t, true)
	srv := api.NewServer(s, api.ServerOptions{Tracker: github.New(github.Options{BaseURL: upstream.URL, Token: "secret"}), Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(srv.Close)
	snapshot := func() []string {
		t.Helper()
		var result []string
		for _, op := range []string{"ticket.list", "ticket.show", "ticket.journal"} {
			body := `{"ref":"gh:acme/web#1"}`
			if op == "ticket.list" {
				body = `{}`
			}
			code, raw := post(t, srv, op, body)
			if code != 200 {
				t.Fatalf("%s = %d: %s", op, code, raw)
			}
			result = append(result, raw)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/events", nil))
		result = append(result, rec.Body.String())
		return result
	}
	before := snapshot()
	if requests.Load() != 0 {
		t.Fatal("state reads fetched tracker bodies")
	}
	for _, key := range []string{"", "content-read"} {
		r := httptest.NewRequest(http.MethodPost, "/v1/ticket.content", strings.NewReader(`{"ref":"gh:acme/web#1"}`))
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("content = %d: %s", w.Code, w.Body)
		}
	}
	if after := snapshot(); !reflect.DeepEqual(after, before) || requests.Load() != 2 {
		t.Fatalf("snapshot changed = %v, requests = %d, want unchanged and two GETs", !reflect.DeepEqual(after, before), requests.Load())
	}
	const token = "agent-token"
	for _, req := range []struct{ op, body string }{
		{"task.create", `{"actor":"human:alex","id":"content-task","ticket":"gh:acme/web#2","role":"implementer"}`},
		{"task.claim", `{"actor":"agent:implementer-1","id":"content-task"}`},
	} {
		if code, raw := post(t, srv, req.op, req.body); code != 200 {
			t.Fatalf("%s = %d: %s", req.op, code, raw)
		}
	}
	run := runner.Run{ID: "content-run", Task: "content-task", Ticket: need, Profile: "implementer-1", Role: "implementer", State: runner.RunRunning}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(token))
	if _, err := s.Append(context.Background(), store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: data}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"content-run"}`)}); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{token, "invalid"} {
		r := httptest.NewRequest(http.MethodPost, "/v1/ticket.content", strings.NewReader(`{"ref":"gh:acme/web#2"}`))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		want := 403
		if tok == "invalid" {
			want = 401
		}
		if w.Code != want {
			t.Fatalf("token response = %d: %s, want %d", w.Code, w.Body, want)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("tracker requests after token denial = %d, want 2", requests.Load())
	}
}

func TestContentRefreshesOnlyTheSelectedRepository(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	bodies := map[string]string{"/repos/acme/web/issues/1": "Web", "/repos/acme/api/issues/1": "API"}
	var paths []string
	conditional := 0
	fail := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		if fail {
			w.WriteHeader(502)
			return
		}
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
	if len(paths) != 4 || conditional != 1 {
		t.Fatalf("requests = %v, conditional = %d, want four selected reads and one unchanged read", paths, conditional)
	}
	fail = true
	mu.Unlock()
	if code, raw := post(t, srv, "ticket.content", `{"ref":"gh:acme/web#1"}`); code != 503 {
		t.Fatalf("failed refresh = %d: %s, want 503 without stale content", code, raw)
	}
}

func TestContentErrorsKeepTrackerDetailsPrivate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, ref, code      string
		upstream, status     int
		noTracker, transport bool
	}{
		{name: "malformed", ref: "#1", status: 400, code: "bad_request"},
		{name: "unknown", ref: "gh:acme/web#99", status: 404, code: "not_found"},
		{name: "outside configuration", ref: dependent, status: 404, code: "not_found", upstream: -1},
		{name: "missing", ref: dependent, upstream: 404, status: 404, code: "not_found"},
		{name: "deleted", ref: dependent, upstream: 410, status: 404, code: "not_found"},
		{name: "no tracker", ref: dependent, noTracker: true, status: 503, code: "tracker_unavailable"},
		{name: "server error", ref: dependent, upstream: 502, status: 503, code: "tracker_unavailable"},
		{name: "rate limit", ref: dependent, upstream: 429, status: 409, code: "rate_limited"},
		{name: "transport", ref: dependent, transport: true, status: 503, code: "tracker_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.upstream)
				if _, err := w.Write([]byte(`{"message":"secret credential Authorization"}`)); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(upstream.Close)
			if tc.transport {
				upstream.Close()
			}
			opts := api.ServerOptions{Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}}
			if !tc.noTracker {
				opts.Tracker = github.New(github.Options{BaseURL: upstream.URL, Token: "secret"})
			}
			if tc.upstream == -1 {
				opts.Repos = nil
			}
			srv := api.NewServer(heldOnNeed(t, true), opts)
			t.Cleanup(srv.Close)
			status, raw := post(t, srv, "ticket.content", `{"ref":"`+tc.ref+`"}`)
			var got api.ErrorBody
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			if status != tc.status || got.Code != tc.code || strings.Contains(raw, "secret") || strings.Contains(raw, "Authorization") {
				t.Fatalf("error = %d %s, want %d %s without tracker details", status, raw, tc.status, tc.code)
			}
			if tc.upstream <= 0 && calls.Load() != 0 {
				t.Fatalf("tracker requests = %d, want none", calls.Load())
			}
		})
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
