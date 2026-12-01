package pipeline

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

const waitingZone = "waiting_zone"

// zoneGate is the zone condition of T4 (spec 4.1, 4.9): in serialize mode
// a ticket that zoneBlocked stops is held waiting_zone. held tells whether
// T4 must not fire.
func (e *Engine) zoneGate(ctx context.Context, tk core.Ticket, tasks []core.Task) (held bool, err error) {
	if held, err = e.zoneBlocked(ctx, tk, tasks); err != nil || !held {
		return false, err
	}
	_, err = e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, waitingZone)
	return true, err
}

// zoneBlocked tells whether the ticket's change zone keeps it from
// development: it overlaps the zone of a ticket in progress, in review or
// awaiting approval, or of a ticket held waiting_zone that goes first by
// priority, then by age (spec 4.9).
func (e *Engine) zoneBlocked(ctx context.Context, tk core.Ticket, tasks []core.Task) (bool, error) {
	zone, err := e.zoneOf(ctx, tk.Ref)
	if err != nil || len(zone) == 0 {
		return false, err
	}
	for _, other := range e.batch {
		if other.Ref == tk.Ref {
			continue
		}
		switch e.state(ctx, other.Ref) {
		case core.TicketInProgress, core.TicketInReview, core.TicketAwaitingApproval:
		case core.TicketPlanning:
			if other.Hold != waitingZone || !e.goesFirst(other, tk, tasks) {
				continue
			}
		default:
			continue
		}
		theirs, err := e.zoneOf(ctx, other.Ref)
		if err != nil {
			return false, err
		}
		if overlap(zone, theirs) {
			return true, nil
		}
	}
	return false, nil
}

// goesFirst tells whether ticket a starts before ticket b when their zones
// overlap: the higher priority first, at equal priority the older one. The
// age of a ticket is the creation time of its first plan task, as in the
// claim queue (spec 4.9).
func (e *Engine) goesFirst(a, b core.Ticket, tasks []core.Task) bool {
	if pa, pb := e.priority(a), e.priority(b); pa != pb {
		return pa < pb // P0 is the highest
	}
	return planCreated(a.Ref, tasks).Before(planCreated(b.Ref, tasks))
}

// priority returns the ticket's own priority, or the default one.
func (e *Engine) priority(tk core.Ticket) string {
	switch {
	case tk.Priority != "":
		return tk.Priority
	case e.opts.Defaults.Priority != "":
		return e.opts.Defaults.Priority
	}
	return core.DefaultPriority
}

// planCreated returns the creation time of the ticket's plan task of round
// 1; the zero time without one.
func planCreated(ref string, tasks []core.Task) time.Time {
	for _, t := range tasks {
		if t.Ticket == ref && StageOf(t) == "plan" && RoundOf(t) == 1 {
			return t.CreatedAt
		}
	}
	return time.Time{}
}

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

// overlap tells whether two zones share a path.
func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(p string) bool { return slices.Contains(b, p) })
}
