package api

import (
	"context"
	"errors"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/github/ratelimit"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// TicketContent is the tracker description for one full ticket reference.
type TicketContent struct {
	Ref  string `json:"ref"`
	Body string `json:"body"`
}

// CodeTrackerUnavailable reports that content could not be read from the tracker.
const CodeTrackerUnavailable = "tracker_unavailable"

func contentUnavailable() error {
	return &core.Error{Code: CodeTrackerUnavailable, Message: "ticket.content: tracker is unavailable; retry the read later"}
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
		return nil, contentUnavailable()
	}
	ticket, err := s.tracker.Get(ctx, ref)
	if err != nil {
		if errors.Is(err, tickets.ErrNotFound) {
			return nil, &core.Error{Code: core.CodeNotFound, Message: "ticket.content: ticket is absent from the tracker"}
		}
		if errors.Is(err, ratelimit.ErrRateLimited) {
			return nil, &core.Error{Code: CodeRateLimited, Message: "ticket.content: tracker rate limit; retry the read later"}
		}
		return nil, contentUnavailable()
	}
	return TicketContent{Ref: r.Ref, Body: journal.StripWorkState(ticket.Body)}, nil
}
