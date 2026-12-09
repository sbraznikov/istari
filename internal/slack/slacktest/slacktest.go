// Package slacktest is an in-memory Slack Web API for the methods the slack
// client uses, for tests. It knows one bot token and one app token; every other
// token is invalid_auth.
package slacktest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Server is the fake.
type Server struct {
	URL      string // the API base URL to give the client
	BotToken string // the valid bot token
	AppToken string // the valid app-level token

	mu    sync.Mutex // serializes the requests and the test's calls
	calls []string   // the methods called, in order
}

// New starts the fake and stops it when the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{BotToken: "xoxb-test-bot-token", AppToken: "xapp-test-app-token"}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Calls returns the Web API methods called so far, in order.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	method := strings.TrimPrefix(r.URL.Path, "/")
	s.calls = append(s.calls, method)
	if r.Method != http.MethodPost {
		reply(w, map[string]any{"ok": false, "error": "method_not_allowed"})
		return
	}
	if err := r.ParseForm(); err != nil {
		reply(w, map[string]any{"ok": false, "error": "invalid_form_data"})
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch method {
	case "auth.test":
		if token != s.BotToken && token != s.AppToken {
			reply(w, map[string]any{"ok": false, "error": "invalid_auth"})
			return
		}
		reply(w, map[string]any{"ok": true, "url": "https://acme.slack.com/", "team": "Acme", "team_id": "T0001", "user": "istari", "user_id": "U0001", "bot_id": "B0001"})
	case "apps.connections.open":
		switch token {
		case s.AppToken:
			reply(w, map[string]any{"ok": true, "url": "wss://wss.slack.test/link/?ticket=1"})
		case s.BotToken:
			reply(w, map[string]any{"ok": false, "error": "not_allowed_token_type"})
		default:
			reply(w, map[string]any{"ok": false, "error": "invalid_auth"})
		}
	default:
		reply(w, map[string]any{"ok": false, "error": "unknown_method"})
	}
}

func reply(w http.ResponseWriter, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	// Safe to drop: the client sees a cut answer as a decode error.
	_ = json.NewEncoder(w).Encode(body)
}
