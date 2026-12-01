package pipeline

import (
	"context"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

const waitingZone = "waiting_zone"

// zoneOf returns the change zone of the ticket's latest plan in its journal,
// each path without the "(new)" mark; nil without a journal or a plan.
func (e *Engine) zoneOf(ctx context.Context, ref string) ([]string, error) {
	entries, err := e.entries(ctx, ref)
	if err != nil {
		return nil, err
	}
	var zone []string
	for _, en := range entries {
		if en.Kind == journal.Plan && en.Plan != nil {
			zone = en.Plan.Zone
		}
	}
	paths := make([]string, 0, len(zone))
	for _, p := range zone {
		p, _, _ = strings.Cut(p, " (new)")
		paths = append(paths, strings.TrimSpace(p))
	}
	return paths, nil
}

// zoneGate is the zone condition of T4 (spec 4.1, 4.9): in serialize mode
// a ticket whose zone overlaps is held waiting_zone. held tells whether T4
// must not fire.
func (e *Engine) zoneGate(ctx context.Context, tk core.Ticket) (held bool, err error) {
	overlaps, err := e.zoneOverlaps(ctx, tk)
	if err != nil || len(overlaps) == 0 {
		return false, err
	}
	_, err = e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, waitingZone)
	return true, err
}

// zoneFree tells whether a ticket held waiting_zone may start now.
func (e *Engine) zoneFree(ctx context.Context, tk core.Ticket) (bool, error) {
	overlaps, err := e.zoneOverlaps(ctx, tk)
	return len(overlaps) == 0, err
}

// zoneOverlaps returns the tickets in progress, in review or awaiting
// approval whose change zone shares a path with the ticket's (spec 4.9).
func (e *Engine) zoneOverlaps(ctx context.Context, tk core.Ticket) ([]string, error) {
	zone, err := e.zoneOf(ctx, tk.Ref)
	if err != nil || len(zone) == 0 {
		return nil, err
	}
	var overlaps []string
	for _, other := range e.batch {
		switch e.state(ctx, other.Ref) {
		case core.TicketInProgress, core.TicketInReview, core.TicketAwaitingApproval:
		default:
			continue
		}
		if other.Ref == tk.Ref {
			continue
		}
		theirs, err := e.zoneOf(ctx, other.Ref)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(zone, func(p string) bool { return slices.Contains(theirs, p) }) {
			overlaps = append(overlaps, other.Ref)
		}
	}
	return overlaps, nil
}
