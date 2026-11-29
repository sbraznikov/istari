package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// TicketView is a ticket as istari ticket list and istari ticket show give
// it: the ticket and what it waits for (spec section 9).
type TicketView struct {
	core.Ticket
	Waiting string `json:"waiting"`
}

// noWait is the value of a ticket that waits for nothing.
const noWait = "-"

// views gives each ticket what it waits for. It reads only what istari
// stored: no request goes to GitHub or to the tracker (spec section 9).
func (s *Server) views(ctx context.Context, all []core.Ticket) ([]TicketView, error) {
	out := make([]TicketView, len(all))
	for i, tk := range all {
		w, err := s.waiting(ctx, tk)
		if err != nil {
			return nil, err
		}
		out[i] = TicketView{Ticket: tk, Waiting: w}
	}
	return out, nil
}

// waiting gives the first row of the table in spec section 9 that applies
// to the ticket.
func (s *Server) waiting(ctx context.Context, tk core.Ticket) (string, error) {
	if tk.State == core.TicketDone || tk.State == core.TicketCanceled {
		return noWait, nil
	}
	switch tk.Hold {
	case "":
		return noWait, nil
	case "needs_input":
		return s.waitingForInput(ctx, tk)
	case "waiting_dependency":
		return s.waitingForNeeds(ctx, tk), nil
	default:
		return "hold: " + tk.Hold, nil
	}
}

// waitingForInput names the oldest open question of a needs_input hold.
func (s *Server) waitingForInput(ctx context.Context, tk core.Ticket) (string, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return "", err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return "", err
	}
	if open := journal.Summarize(entries).OpenQuestions; len(open) > 0 {
		// A table cell has one line: the first line of the question.
		first, _, _ := strings.Cut(strings.TrimSpace(open[0]), "\n")
		return fmt.Sprintf("hold: needs_input (%s)", strings.TrimSpace(first)), nil
	}
	return "hold: needs_input", nil
}

// waitingForNeeds names the needs of the ticket that are not done; a need
// in the ticket's own repository goes by its number alone.
func (s *Server) waitingForNeeds(ctx context.Context, tk core.Ticket) string {
	own, _ := tickets.ParseRef(tk.Ref)
	var open []string
	for _, need := range tk.Needs {
		if n, err := s.tickets.Get(ctx, need); err == nil && n.State == core.TicketDone {
			continue
		}
		name := need
		if r, err := tickets.ParseRef(need); err == nil && r.Provider == own.Provider && r.Repo != "" && r.Repo == own.Repo {
			name = fmt.Sprintf("#%d", r.Number)
		}
		open = append(open, name)
	}
	if len(open) == 0 {
		return "hold: waiting_dependency"
	}
	return fmt.Sprintf("hold: waiting_dependency (%s)", strings.Join(open, ", "))
}
