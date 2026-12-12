package runner

import (
	"context"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// ResolveSplit carries out the checked split after its specific approval
// question and every other question have answers (spec sections 4.3 and 4.6).
func (p *Plans) ResolveSplit(ctx context.Context, ref tickets.Ref) error {
	entries, err := p.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	pending := journal.PendingSplit(entries)
	if pending == nil {
		return nil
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
			run := Run{ID: plan.PlannerRun, Task: plan.PlannerTask, Ticket: ref.String(), Role: "planner", Profile: strings.TrimPrefix(pending.Actor, "agent:")}
			if _, err := p.split(ctx, run, *plan.Split, true); err != nil {
				return err
			}
		}
		plan.SplitDone = true
		pending.At = time.Time{}
		return p.journal.Append(ctx, ref, *pending)
	}
	return nil
}
