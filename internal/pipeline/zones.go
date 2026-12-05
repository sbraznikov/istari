package pipeline

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

const waitingZone = "waiting_zone"

// zoneGate is the zone condition of T4 (spec 4.1, 4.9), by the zones
// parameter: serialize holds a ticket that overlaps waiting_zone, warn notes
// the overlap in the ticket's journal once, off compares nothing. held tells
// whether T4 must not fire.
func (e *Engine) zoneGate(ctx context.Context, tk core.Ticket, tasks []core.Task) (held bool, err error) {
	mode := e.zoneMode()
	if mode == "off" {
		return false, nil
	}
	overlaps, err := e.zoneOverlaps(ctx, tk, tasks)
	if err != nil || len(overlaps) == 0 {
		return false, err
	}
	if mode == "warn" {
		return false, e.noteOnce(ctx, tk.Ref, zoneNote(overlaps))
	}
	_, err = e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, waitingZone)
	return true, err
}

// zoneNote is the journal note on a ticket that starts in warn mode while
// its zone overlaps the zones of the tickets.
func zoneNote(overlaps []string) string {
	return "the change zone of this ticket overlaps the change zones of " + strings.Join(overlaps, ", ") +
		": zones = warn, so it starts in parallel with them (spec 4.9)"
}

// zoneMode returns the zones parameter; serialize when it is not set.
func (e *Engine) zoneMode() string {
	if e.opts.Defaults.Zones == "" {
		return "serialize"
	}
	return e.opts.Defaults.Zones
}

// zoneBlocked tells whether a ticket held waiting_zone stays held: in
// serialize mode while its zone overlaps.
func (e *Engine) zoneBlocked(ctx context.Context, tk core.Ticket, tasks []core.Task) (bool, error) {
	if e.zoneMode() != "serialize" {
		return false, nil
	}
	overlaps, err := e.zoneOverlaps(ctx, tk, tasks)
	return len(overlaps) > 0, err
}

// zoneStop is the zone condition of a ticket in progress (spec 4.9): a
// checkpoint extended its zone, and in serialize mode it stops with the hold
// waiting_zone when the zone overlaps a ticket in work that goes first. held
// tells whether it stopped.
func (e *Engine) zoneStop(ctx context.Context, tk core.Ticket, tasks []core.Task) (held bool, err error) {
	blocked, err := e.zoneBlocked(ctx, tk, tasks)
	if err != nil || !blocked {
		return false, err
	}
	_, err = e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, waitingZone)
	return true, err
}

// zoneOverlaps returns the tickets whose change zone keeps the ticket from
// development: those of the same repository in progress, in review or
// awaiting approval whose zone overlaps, and the overlapping tickets held
// waiting_zone that go first by priority, then by age (spec 4.9). For a
// ticket in progress, whose zone a checkpoint extended, only the tickets in
// work that go first count. A zone path is relative to the ticket's
// repository, so tickets of other repositories never overlap. A split parent
// (T5) has no zone: its children declare theirs, so it neither overlaps nor
// is overlapped.
func (e *Engine) zoneOverlaps(ctx context.Context, tk core.Ticket, tasks []core.Task) ([]string, error) {
	if len(tk.Children) > 0 {
		return nil, nil
	}
	zone, err := e.zoneOf(ctx, tk.Ref)
	if err != nil || len(zone) == 0 {
		return nil, err
	}
	own, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return nil, err
	}
	var overlaps []string
	for _, other := range e.batch {
		if other.Ref == tk.Ref || len(other.Children) > 0 {
			continue // a split parent has no zone: its children declare theirs (T5, spec 4.9)
		}
		ref, err := tickets.ParseRef(other.Ref)
		if err != nil {
			return nil, err
		}
		if ref.Repo != own.Repo {
			continue
		}
		switch e.state(ctx, other.Ref) {
		case core.TicketInProgress, core.TicketInReview, core.TicketAwaitingApproval:
			if tk.State == core.TicketInProgress && !e.goesFirst(other, tk, tasks) {
				continue
			}
		case core.TicketPlanning:
			if tk.State == core.TicketInProgress || other.Hold != waitingZone || !e.goesFirst(other, tk, tasks) {
				continue
			}
		default:
			continue
		}
		theirs, err := e.zoneOf(ctx, other.Ref)
		if err != nil {
			return nil, err
		}
		if overlap(zone, theirs) {
			overlaps = append(overlaps, other.Ref)
		}
	}
	return overlaps, nil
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

// zoneOf returns the ticket's change zone in its journal: its latest plan's
// zone with the extensions of the checkpoints after it (journal.Zone); nil
// without a journal or a plan.
func (e *Engine) zoneOf(ctx context.Context, ref string) ([]string, error) {
	entries, err := e.entries(ctx, ref)
	if err != nil {
		return nil, err
	}
	return journal.Zone(entries), nil
}

// overlap tells whether two zones share a path.
func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(p string) bool { return slices.Contains(b, p) })
}
