package pipeline

import (
	"context"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func (e *Engine) directStage(ctx context.Context, tk core.Ticket, r round, softOpen bool) error {
	if e.opts.Publish == nil || e.opts.DirectApproval == nil || !r.done("review") {
		return nil
	}
	by, err := e.opts.DirectApproval(ctx, tk.Ref)
	if err != nil || by == "" {
		return err
	}
	if a, ok := approveTask(r); ok && a.State == core.TaskReady {
		if err := e.complete(ctx, a.ID); err != nil {
			return err
		}
	}
	m, ok := r.tasks[StageMerge]
	if !ok || softOpen {
		return nil
	}
	m, err = e.tasks.Get(ctx, m.ID)
	if err != nil || m.State != core.TaskReady {
		return err
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	key := e.deliveryKey(ref, tk)
	e.waiting[key] = append(e.waiting[key], queued{tk: tk, repo: ref.Repo, merge: m, review: r.tasks["review"].ID})
	return nil
}

func (e *Engine) deliveryKey(ref tickets.Ref, tk core.Ticket) string {
	key := ref.Repo + "\x00refs/heads/" + tk.Delivery.TargetBranch
	if e.opts.DirectQueueKey != nil {
		key = e.opts.DirectQueueKey(ref.Repo, "refs/heads/"+tk.Delivery.TargetBranch)
	}
	return key
}

// DirectAutoApproval checks every auto restriction for the current candidate.
func (e *Engine) DirectAutoApproval(ctx context.Context, ticket string) (bool, error) {
	tk, err := e.tickets.Get(ctx, ticket)
	if err != nil {
		return false, err
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return false, err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil || s.Merge.Mode != MergeAuto || tk.Delivery.Mode != "direct" {
		return false, err
	}
	all, err := e.tasks.List(ctx)
	if err != nil {
		return false, err
	}
	r := roundOf(tk, all)
	if !r.done("review") || !r.done(StageVerify) {
		return false, nil
	}
	head, refused, err := e.autoRefusals(ctx, tk, r, s.Merge)
	if err != nil {
		return false, err
	}
	if len(refused) != 0 {
		return false, e.refuseAuto(ctx, ticket, head, refused)
	}
	return true, nil
}

func (e *Engine) verifyDelivery(ctx context.Context, tk core.Ticket, r round, fire func(string) error) error {
	v, ok := r.tasks[StageVerify]
	if !ok || v.State != core.TaskReady {
		return nil
	}
	entries, err := e.entries(ctx, tk.Ref)
	if err != nil {
		return err
	}
	c := journal.Summarize(entries).Candidate
	if c == nil || c.Round != r.tasks["implement"].ID || c.Results == nil || c.Results.Red || c.Results.Commit != c.Candidate {
		return nil
	}
	if err := e.complete(ctx, v.ID); err != nil {
		return err
	}
	return fire("pr_ready")
}

func (e *Engine) rebuildDelivery(ctx context.Context, tk core.Ticket) error {
	fresh, err := e.tickets.Get(ctx, tk.Ref)
	if err != nil || fresh.Hold != "" || fresh.State != core.TicketAwaitingApproval {
		return err
	}
	tk = fresh
	all, err := e.tasks.List(ctx)
	if err != nil {
		return err
	}
	r := roundOf(tk, all)
	if err := e.noteOnce(ctx, tk.Ref, "Delivery inputs changed. Rebuild the candidate and repeat checks, full review and approval."); err != nil {
		return err
	}
	if err := e.nextRound(ctx, tk.Ref, e.opts.Actor, r, conflictRound); err != nil {
		return err
	}
	if _, err := e.tickets.Fire(ctx, e.opts.Actor, tk.Ref, "merge_failed"); err != nil {
		return err
	}
	if e.opts.Rebuild == nil {
		return nil
	}
	id := taskID(tk, r.n+1, conflictRound, "implement")
	ready, err := e.opts.Rebuild(ctx, tk.Ref, id)
	if err != nil || !ready {
		return err
	}
	return e.complete(ctx, id)
}
