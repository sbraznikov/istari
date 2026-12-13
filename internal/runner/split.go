package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// ResolveSplit carries out the checked split after its specific approval
// question and every other question have answers (spec sections 4.3 and 4.6).
func (p *Plans) ResolveSplit(ctx context.Context, ref tickets.Ref) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	entries, err := p.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	pending := journal.PendingSplit(entries)
	if pending == nil {
		return nil
	}
	tk, err := p.tickets.Get(ctx, ref.String())
	if err != nil || tk.State.Finished() || pending.At.Before(tk.ReopenedAt) {
		return err
	}
	plan := pending.Plan
	for _, answer := range entries {
		if answer.Kind != journal.Answer || answer.ID != plan.ApprovalQuestion {
			continue
		}
		if !answer.Rejected {
			if len(journal.Summarize(entries).OpenQuestions) > 0 {
				return nil
			}
			if tk.Hold != "" && tk.Hold != "needs_input" {
				return nil
			}
			run := Run{ID: plan.PlannerRun, Task: plan.PlannerTask, Ticket: ref.String(), Role: "planner", Profile: strings.TrimPrefix(pending.Actor, "agent:")}
			tracker, ok := p.creator.(tickets.Provider)
			if !ok {
				return fmt.Errorf("plan: resuming a split needs the ticket tracker")
			}
			refs := map[string]tickets.Ref{}
			for key, text := range plan.SplitRefs {
				ref, err := tickets.ParseRef(text)
				if err != nil {
					return err
				}
				refs[key] = ref
			}
			save := func(refs map[string]tickets.Ref) error {
				plan.SplitRefs = map[string]string{}
				for key, ref := range refs {
					plan.SplitRefs[key] = ref.String()
				}
				pending.At = time.Time{}
				return p.journal.Append(ctx, ref, *pending)
			}
			refs, err = tickets.ResumePlan(ctx, tracker, *plan.Split, plan.PlannerRun+":"+plan.ApprovalQuestion, refs, save)
			if err != nil {
				return err
			}
			var children []string
			var list []tickets.Ref
			for _, child := range plan.Split.Tickets {
				children = append(children, refs[child.Key].String())
				list = append(list, refs[child.Key])
			}
			if err := p.finishSplit(ctx, run, children, list, true); err != nil {
				return err
			}
		}
		plan.SplitDone = true
		pending.At = time.Time{}
		return p.journal.Append(ctx, ref, *pending)
	}
	return nil
}

// RestoreSplit restores completed split children from the tracker journal
// after database loss. It creates no tracker ticket (spec section 4.6).
func (p *Plans) RestoreSplit(ctx context.Context, ref tickets.Ref) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	entries, err := p.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	tk, err := p.tickets.Get(ctx, ref.String())
	if err != nil || tk.State.Finished() {
		return err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Kind != journal.Plan {
			continue
		}
		if e.At.Before(tk.ReopenedAt) || e.Plan == nil || e.Plan.Split == nil || !e.Plan.SplitDone || len(e.Plan.SplitRefs) == 0 {
			return nil
		}
		var children []string
		var refs []tickets.Ref
		for _, child := range e.Plan.Split.Tickets {
			ref, err := tickets.ParseRef(e.Plan.SplitRefs[child.Key])
			if err != nil {
				return err
			}
			children = append(children, ref.String())
			refs = append(refs, ref)
		}
		run := Run{Ticket: ref.String(), Task: e.Plan.PlannerTask, Profile: strings.TrimPrefix(e.Actor, "agent:"), Role: "planner"}
		return p.finishSplit(ctx, run, children, refs, false)
	}
	return nil
}
