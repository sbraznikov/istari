// Package slacktest is an in-memory Slack Web API for the methods the slack
// client uses, for tests, with Socket Mode over a WebSocket without TLS. It
// knows one bot token and one app token; every other token is invalid_auth.
package slacktest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sbraznikov/istari/internal/slack"
)

// Server is the fake.
type Server struct {
	URL      string // the API base URL to give the client
	BotToken string // the valid bot token
	AppToken string // the valid app-level token

	mu       sync.Mutex // serializes the requests and the test's calls
	channels []Channel
	messages []Message
	users    []User
	requests int             // Web API requests served
	pageSize int             // channels per conversations.list and users per users.list page
	scopes   []string        // the bot scopes Slack granted, in X-OAuth-Scopes
	tickets  int             // Socket Mode addresses given
	unused   map[string]bool // Socket Mode tickets given and not used yet
	down     bool            // Slack is unavailable

	identities map[string]string // client message id to timestamp

	// failPosts is the number of the next chat.postMessage calls that get HTTP 503.
	failPosts int
	// refuseSocket makes the next Socket Mode handshake fail.
	refuseSocket bool

	sockets chan *Socket // Socket Mode connections that the test has not taken yet
}

// New starts the fake and stops it when the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		BotToken:   "xoxb-test-bot-token",
		AppToken:   "xapp-test-app-token",
		pageSize:   100,
		scopes:     slack.BotScopes(),
		unused:     map[string]bool{},
		identities: map[string]string{},
		sockets:    make(chan *Socket, 16),
	}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if !s.isAvailable() {
		http.Error(w, "Slack is unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == socketPath {
		s.socket(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	method := strings.TrimPrefix(r.URL.Path, "/")
	if r.Method != http.MethodPost {
		reply(w, map[string]any{"ok": false, "error": "method_not_allowed"})
		return
	}
	if err := r.ParseForm(); err != nil {
		reply(w, map[string]any{"ok": false, "error": "invalid_form_data"})
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	// Slack names the scopes of a bot token on each Web API answer to it.
	if token == s.BotToken {
		w.Header().Set("X-OAuth-Scopes", strings.Join(s.scopes, ","))
	}
	switch method {
	case "auth.test":
		if token != s.BotToken && token != s.AppToken {
			reply(w, map[string]any{"ok": false, "error": "invalid_auth"})
			return
		}
		reply(w, map[string]any{"ok": true, "url": "https://acme.slack.com/", "team": "Acme", "team_id": "T0001", "user": "istari", "user_id": "U0001", "bot_id": "B0001"})
	case "apps.connections.open":
		s.withToken(w, token, s.AppToken, func() { reply(w, map[string]any{"ok": true, "url": s.connectionURL()}) })
	case "chat.postMessage":
		if s.failPosts > 0 {
			s.failPosts--
			http.Error(w, "Slack is unavailable", http.StatusServiceUnavailable)
			return
		}
		s.withToken(w, token, s.BotToken, func() { s.postMessage(w, r) })
	case "chat.update":
		s.withToken(w, token, s.BotToken, func() { s.updateMessage(w, r) })
	case "chat.getPermalink":
		s.withToken(w, token, s.BotToken, func() { s.permalink(w, r) })
	case "conversations.history":
		s.withToken(w, token, s.BotToken, func() {
			if _, ok := s.memberOf(w, r.PostForm.Get("channel")); !ok {
				return
			}
			var messages []map[string]string
			for _, m := range s.messages {
				if m.Channel != r.PostForm.Get("channel") || m.ThreadTS != r.PostForm.Get("ts") {
					continue
				}
				for id, ts := range s.identities {
					if ts == m.TS {
						messages = append(messages, map[string]string{"ts": ts, "client_msg_id": id})
					}
				}
			}
			reply(w, map[string]any{"ok": true, "messages": messages})
		})
	case "conversations.create", "conversations.list", "conversations.join", "conversations.setPurpose", "conversations.invite":
		s.withToken(w, token, s.BotToken, func() { s.conversations(w, r, method) })
	case "users.list":
		s.withToken(w, token, s.BotToken, func() { s.usersList(w, r) })
	default:
		reply(w, map[string]any{"ok": false, "error": "unknown_method"})
	}
}

// withToken runs serve when token is want, the token the method needs. The
// other known token is not_allowed_token_type; every other token is invalid_auth.
func (s *Server) withToken(w http.ResponseWriter, token, want string, serve func()) {
	switch token {
	case want:
		serve()
	case s.BotToken, s.AppToken:
		reply(w, map[string]any{"ok": false, "error": "not_allowed_token_type"})
	default:
		reply(w, map[string]any{"ok": false, "error": "invalid_auth"})
	}
}

// conversations serves the channel methods as Slack does for a bot: a private
// channel is visible only to its members, and a bot cannot join one.
func (s *Server) conversations(w http.ResponseWriter, r *http.Request, method string) {
	switch method {
	case "conversations.create":
		name := r.PostForm.Get("name")
		if slices.ContainsFunc(s.channels, func(c Channel) bool { return c.Name == name }) {
			reply(w, map[string]any{"ok": false, "error": "name_taken"})
			return
		}
		c := s.add(Channel{Name: name, Private: r.PostForm.Get("is_private") == "true", Member: true})
		reply(w, map[string]any{"ok": true, "channel": c.json()})
	case "conversations.list":
		var visible []Channel
		for _, c := range s.channels {
			if !c.Private || c.Member {
				visible = append(visible, c)
			}
		}
		start, err := strconv.Atoi(cmp.Or(r.PostForm.Get("cursor"), "0"))
		if err != nil || start > len(visible) {
			reply(w, map[string]any{"ok": false, "error": "invalid_cursor"})
			return
		}
		end := min(start+s.pageSize, len(visible))
		page := []map[string]any{}
		for _, c := range visible[start:end] {
			page = append(page, c.json())
		}
		next := ""
		if end < len(visible) {
			next = strconv.Itoa(end)
		}
		reply(w, map[string]any{"ok": true, "channels": page, "response_metadata": map[string]any{"next_cursor": next}})
	case "conversations.join":
		i := slices.IndexFunc(s.channels, func(c Channel) bool { return c.ID == r.PostForm.Get("channel") })
		switch {
		case i < 0 || (s.channels[i].Private && !s.channels[i].Member):
			reply(w, map[string]any{"ok": false, "error": "channel_not_found"})
		case s.channels[i].Private:
			reply(w, map[string]any{"ok": false, "error": "method_not_supported_for_channel_type"})
		default:
			s.channels[i].Member = true
			reply(w, map[string]any{"ok": true, "channel": s.channels[i].json()})
		}
	case "conversations.setPurpose":
		i, ok := s.memberOf(w, r.PostForm.Get("channel"))
		if !ok {
			return
		}
		s.channels[i].Purpose = r.PostForm.Get("purpose")
		reply(w, map[string]any{"ok": true, "purpose": s.channels[i].Purpose})
	case "conversations.invite":
		i, ok := s.memberOf(w, r.PostForm.Get("channel"))
		if !ok {
			return
		}
		for id := range strings.SplitSeq(r.PostForm.Get("users"), ",") {
			if !slices.ContainsFunc(s.users, func(u User) bool { return u.ID == id }) {
				reply(w, map[string]any{"ok": false, "error": "user_not_found"})
				return
			}
			if slices.Contains(s.channels[i].Invited, id) {
				reply(w, map[string]any{"ok": false, "error": "already_in_channel"})
				return
			}
			s.channels[i].Invited = append(s.channels[i].Invited, id)
		}
		reply(w, map[string]any{"ok": true, "channel": s.channels[i].json()})
	}
}

// memberOf returns the index of the channel id when the app is a member of
// it; else it answers with Slack's error and ok is false.
func (s *Server) memberOf(w http.ResponseWriter, id string) (i int, ok bool) {
	i = slices.IndexFunc(s.channels, func(c Channel) bool { return c.ID == id })
	switch {
	case i < 0 || (s.channels[i].Private && !s.channels[i].Member):
		reply(w, map[string]any{"ok": false, "error": "channel_not_found"})
	case !s.channels[i].Member:
		reply(w, map[string]any{"ok": false, "error": "not_in_channel"})
	default:
		return i, true
	}
	return -1, false
}

// User is a user of the Slack workspace.
type User struct {
	ID          string // set by AddUser
	Name        string // the user name, without "@"
	DisplayName string // the display name of the profile
}

// AddUser adds a user to the Slack workspace and returns it with its id.
func (s *Server) AddUser(u User) User {
	s.mu.Lock()
	defer s.mu.Unlock()
	u.ID = fmt.Sprintf("U%04d", len(s.users)+100)
	s.users = append(s.users, u)
	return u
}

// usersList serves users.list, page by page as conversations.list.
func (s *Server) usersList(w http.ResponseWriter, r *http.Request) {
	start, err := strconv.Atoi(cmp.Or(r.PostForm.Get("cursor"), "0"))
	if err != nil || start > len(s.users) {
		reply(w, map[string]any{"ok": false, "error": "invalid_cursor"})
		return
	}
	end := min(start+s.pageSize, len(s.users))
	page := []map[string]any{}
	for _, u := range s.users[start:end] {
		page = append(page, map[string]any{"id": u.ID, "name": u.Name, "profile": map[string]any{"display_name": u.DisplayName}})
	}
	next := ""
	if end < len(s.users) {
		next = strconv.Itoa(end)
	}
	reply(w, map[string]any{"ok": true, "members": page, "response_metadata": map[string]any{"next_cursor": next}})
}

// Message is a message that the app posted, with its text after the last edit.
type Message struct {
	Channel  string // channel id
	TS       string // the ts Slack gave the message
	ThreadTS string // the root of its thread; "": a top-level message
	Username string // the author name the app gave; "": the app's name
	Text     string
	Edits    int // the chat.update calls on the message
}

// postMessage serves chat.postMessage: the app can post only to a channel it
// is a member of, and a reply only under a message of that channel.
func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	m := Message{
		Channel:  r.PostForm.Get("channel"),
		ThreadTS: r.PostForm.Get("thread_ts"),
		Username: r.PostForm.Get("username"),
		Text:     r.PostForm.Get("text"),
	}
	i := slices.IndexFunc(s.channels, func(c Channel) bool { return c.ID == m.Channel })
	switch {
	case i < 0 || (s.channels[i].Private && !s.channels[i].Member):
		reply(w, map[string]any{"ok": false, "error": "channel_not_found"})
	case !s.channels[i].Member:
		reply(w, map[string]any{"ok": false, "error": "not_in_channel"})
	case m.ThreadTS != "" && s.message(m.Channel, m.ThreadTS) < 0:
		reply(w, map[string]any{"ok": false, "error": "thread_not_found"})
	default:
		if ts := s.identities[r.PostForm.Get("client_msg_id")]; ts != "" {
			reply(w, map[string]any{"ok": false, "error": "duplicate_message"})
			return
		}
		m.TS = fmt.Sprintf("1700000000.%06d", len(s.messages)+1)
		s.messages = append(s.messages, m)
		if id := r.PostForm.Get("client_msg_id"); id != "" {
			s.identities[id] = m.TS
		}
		reply(w, map[string]any{"ok": true, "channel": m.Channel, "ts": m.TS})
	}
}

// updateMessage serves chat.update: it replaces the text of a message the app posted.
func (s *Server) updateMessage(w http.ResponseWriter, r *http.Request) {
	channel, ts := r.PostForm.Get("channel"), r.PostForm.Get("ts")
	i := s.message(channel, ts)
	if i < 0 {
		reply(w, map[string]any{"ok": false, "error": "message_not_found"})
		return
	}
	s.messages[i].Text = r.PostForm.Get("text")
	s.messages[i].Edits++
	reply(w, map[string]any{"ok": true, "channel": channel, "ts": ts})
}

// permalink serves chat.getPermalink for a message the app posted.
func (s *Server) permalink(w http.ResponseWriter, r *http.Request) {
	channel, ts := r.PostForm.Get("channel"), r.PostForm.Get("message_ts")
	if s.message(channel, ts) < 0 {
		reply(w, map[string]any{"ok": false, "error": "message_not_found"})
		return
	}
	reply(w, map[string]any{"ok": true, "channel": channel, "permalink": "https://acme.slack.com/archives/" + channel + "/p" + strings.ReplaceAll(ts, ".", "")})
}

// message returns the index of the message ts in channel, or -1.
func (s *Server) message(channel, ts string) int {
	return slices.IndexFunc(s.messages, func(m Message) bool { return m.Channel == channel && m.TS == ts })
}

// Messages returns the messages that the app posted, in the order Slack got them.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

// Requests returns the number of Web API requests the fake got while Slack
// was available.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// Channel is a channel of the Slack workspace.
type Channel struct {
	ID      string // set by AddChannel
	Name    string // without "#"
	Private bool
	Member  bool     // whether the app is a member
	Purpose string   // the description, from conversations.setPurpose
	Invited []string // the ids of the users the app invited
}

func (c Channel) json() map[string]any {
	return map[string]any{"id": c.ID, "name": c.Name, "is_private": c.Private, "is_member": c.Member}
}

// AddChannel adds a channel that a human made and returns it with its id.
func (s *Server) AddChannel(c Channel) Channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.add(c)
}

func (s *Server) add(c Channel) Channel {
	c.ID = fmt.Sprintf("C%04d", len(s.channels)+1)
	s.channels = append(s.channels, c)
	return c
}

// Channels returns the channels of the Slack workspace in the order they were made.
func (s *Server) Channels() []Channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.channels)
}

// SetAvailable makes Slack available or unavailable: while it is unavailable,
// every request gets HTTP 503 and no Socket Mode connection opens.
func (s *Server) SetAvailable(available bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = !available
}

// FailNextPosts makes the next n chat.postMessage calls get HTTP 503, while
// the other methods and Socket Mode stay available.
func (s *Server) FailNextPosts(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failPosts = n
}

func (s *Server) isAvailable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.down
}

// SetPageSize sets how many channels one conversations.list page holds.
func (s *Server) SetPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageSize = n
}

// SetScopes sets the scopes Slack granted to the bot token; by default they
// are the bot scopes of the manifest.
func (s *Server) SetScopes(scopes ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scopes = scopes
}

func reply(w http.ResponseWriter, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	// Safe to drop: the client sees a cut answer as a decode error.
	_ = json.NewEncoder(w).Encode(body)
}
