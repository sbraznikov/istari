package api

import (
	"context"
	"errors"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// TicketContent is the tracker description for one full ticket reference.
type TicketContent struct {
	Ref  string `json:"ref"`
	Body string `json:"body"`
}

func (s *Server) ticketContent(ctx context.Context, r TicketShowRequest) (any, error) {
	ref, err := tickets.ParseRef(r.Ref)
	if err != nil {
		return nil, errBadRequest{err}
	}
	if _, err := s.tickets.Get(ctx, r.Ref); err != nil {
		return nil, err
	}
	if !s.repos[strings.ToLower(ref.Repo)] {
		return nil, &core.Error{Code: core.CodeNotFound, Message: "ticket.content: repository is not configured"}
	}
	if s.tracker == nil {
		return nil, errors.New("ticket.content: no tracker")
	}
	ticket, err := s.tracker.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return TicketContent{Ref: r.Ref, Body: journal.StripWorkState(ticket.Body)}, nil
}
