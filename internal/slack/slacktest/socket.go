package slacktest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

// socketPath is the path of the Socket Mode address that apps.connections.open gives.
const socketPath = "/link/"

// Envelope is a Socket Mode message that Slack pushes and the app acknowledges.
type Envelope struct {
	ID      string // envelope_id
	Type    string // for example events_api, interactive, slash_commands
	Payload string // JSON
}

// Socket is one Socket Mode connection of the app to the fake.
type Socket struct {
	conn *websocket.Conn
	acks chan string   // envelope ids, in the order the app acknowledged them
	done chan struct{} // closed when the connection ends
}

// connectionURL makes a new single-use Socket Mode address, as
// apps.connections.open does. It is ws://, not wss://, because the fake has no TLS.
func (s *Server) connectionURL() string {
	s.tickets++
	ticket := fmt.Sprintf("ticket-%d", s.tickets)
	s.unused[ticket] = true
	return "ws" + strings.TrimPrefix(s.URL, "http") + socketPath + "?ticket=" + ticket
}

// socket accepts a Socket Mode connection on an address that
// apps.connections.open gave and that was not used before, says hello and
// reads the acks until the connection ends.
func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	ticket := r.URL.Query().Get("ticket")
	s.mu.Lock()
	ok := s.unused[ticket]
	delete(s.unused, ticket)
	refuse := s.refuseSocket
	s.refuseSocket = false
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown or used ticket", http.StatusUnauthorized)
		return
	}
	if refuse {
		// End the TCP connection without an answer, as a lost network does.
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close() // Safe to drop: the app sees the connection end either way.
		}
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has answered the request already.
	}
	sock := &Socket{conn: conn, acks: make(chan string, 64), done: make(chan struct{})}
	defer close(sock.done)
	defer conn.CloseNow() //nolint:errcheck // the connection ends here; a close error changes nothing for the test
	ctx := r.Context()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","num_connections":1}`)); err != nil {
		return
	}
	select {
	case s.sockets <- sock:
	case <-ctx.Done():
		return
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var ack struct {
			EnvelopeID string `json:"envelope_id"`
		}
		if json.Unmarshal(data, &ack) == nil && ack.EnvelopeID != "" {
			sock.acks <- ack.EnvelopeID
		}
	}
}

// RefuseNextSocket makes the next Socket Mode handshake fail: the fake ends
// the TCP connection, although apps.connections.open gave the address.
func (s *Server) RefuseNextSocket() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseSocket = true
}

// ConnectionsOpened gives the number of Socket Mode addresses that
// apps.connections.open gave to the app.
func (s *Server) ConnectionsOpened() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tickets
}

// NextSocket waits for the next Socket Mode connection of the app.
func (s *Server) NextSocket(ctx context.Context) (*Socket, error) {
	select {
	case sock := <-s.sockets:
		return sock, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("slacktest: no Socket Mode connection: %w", ctx.Err())
	}
}

// Push sends e to the app.
func (k *Socket) Push(ctx context.Context, e Envelope) error {
	msg, err := json.Marshal(map[string]any{"envelope_id": e.ID, "type": e.Type, "payload": json.RawMessage(e.Payload), "accept_response_payload": false})
	if err != nil {
		return fmt.Errorf("slacktest: push: %v", err)
	}
	return k.conn.Write(ctx, websocket.MessageText, msg)
}

// Drop ends the connection without a close handshake, as a lost network does.
func (k *Socket) Drop() {
	_ = k.conn.CloseNow() // Safe to drop: the connection is gone either way.
}

// Disconnect sends a disconnect message, as Slack does before it ends a
// connection, for example with the reason refresh_requested. The connection
// stays open.
func (k *Socket) Disconnect(ctx context.Context, reason string) error {
	msg, err := json.Marshal(map[string]any{"type": "disconnect", "reason": reason})
	if err != nil {
		return fmt.Errorf("slacktest: disconnect: %v", err)
	}
	return k.conn.Write(ctx, websocket.MessageText, msg)
}

// Ack waits for the next envelope id that the app acknowledges.
func (k *Socket) Ack(ctx context.Context) (string, error) {
	select {
	case id := <-k.acks:
		return id, nil
	case <-k.done:
		select {
		case id := <-k.acks:
			return id, nil
		default:
			return "", errors.New("slacktest: the connection ended without an ack")
		}
	case <-ctx.Done():
		return "", fmt.Errorf("slacktest: no ack: %w", ctx.Err())
	}
}
