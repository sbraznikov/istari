package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

func deliveryIdentity(c *journal.CandidateEntry) journal.CandidateIdentity {
	return journal.CandidateIdentity{Base: c.Base, Candidate: c.Candidate, Round: c.Round}
}

func (s *Server) directApproval(ctx context.Context, ticket string) (string, error) {
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return "", err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return "", err
	}
	candidate := journal.Summarize(entries).Candidate
	if candidate == nil {
		return "", nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Approval != nil && e.Approval.CandidateIdentity == deliveryIdentity(candidate) && e.Actor == "human:"+e.Approval.By {
			if err := s.requireGateTrusted(ctx, ref, e.Approval.By, "direct publication", "restore trusted approval"); err != nil {
				return "", err
			}
			return e.Approval.By, nil
		}
	}
	if s.engine != nil {
		auto, err := s.engine.DirectAutoApproval(ctx, ticket)
		if err != nil {
			return "", err
		}
		if auto {
			return "auto", nil
		}
	}
	return "", nil
}

func (s *Server) directChanges(ctx context.Context, ticket string) (vcs.Changes, error) {
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return vcs.Changes{}, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return vcs.Changes{}, err
	}
	candidate := journal.Summarize(entries).Candidate
	if candidate == nil || s.spaces == nil {
		return vcs.Changes{}, fmt.Errorf("delivery: submit a candidate before auto approval")
	}
	return s.spaces.CandidateChanges(ctx, ticket, *candidate)
}

func (s *Server) approveDelivery(ctx context.Context, actor string, task core.Task) (core.Task, error) {
	tk, err := s.tickets.Get(ctx, task.Ticket)
	if err != nil {
		return core.Task{}, err
	}
	if !strings.HasPrefix(actor, "human:") || !isOpenApproveTask(task) || tk.State != core.TicketAwaitingApproval || tk.Hold != "" {
		return core.Task{}, &core.Error{Code: core.CodeInvalidState, Message: "approve an open direct gate without a hold"}
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return core.Task{}, err
	}
	by := strings.TrimPrefix(actor, "human:")
	if err := s.requireGateTrusted(ctx, ref, by, "istari gate approve", "configure trusted members"); err != nil {
		return core.Task{}, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return core.Task{}, err
	}
	c := journal.Summarize(entries).Candidate
	if c == nil || c.Results == nil || c.Results.Red || c.Results.Commit != c.Candidate {
		return core.Task{}, &core.Error{Code: core.CodeInvalidState, Message: "submit a checked direct candidate before approval"}
	}
	identity, err := s.reviews.DirectIdentity(ctx, tk.Ref, task.ID)
	if err != nil || identity != deliveryIdentity(c) {
		return core.Task{}, &core.Error{Code: core.CodeInvalidState, Message: "review the current direct candidate before approval", Err: err}
	}
	clean := false
	for i := len(entries) - 1; i >= 0; i-- {
		if report := entries[i].Review; report != nil {
			clean = report.CandidateIdentity == identity && report.Head == c.Candidate && len(report.Accepted) == 0 && len(report.Findings) == 0
			break
		}
	}
	if !clean {
		return core.Task{}, &core.Error{Code: core.CodeInvalidState, Message: "submit a clean full review of the current candidate before approval"}
	}
	err = s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: actor, Text: "Direct candidate approved", Approval: &journal.ApprovalEntry{CandidateIdentity: deliveryIdentity(c), By: by}})
	return task, err
}

// Reconciliation only reads the remote. Local workspaces and leases can be
// absent after recovery from the tracker.
func (s *Server) reconcilePublication(ctx context.Context, tk core.Ticket) (bool, bool, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return true, false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return true, false, err
	}
	c := journal.Summarize(entries).Candidate
	if c == nil || c.Target != tk.Delivery.TargetBranch {
		return false, false, nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		p := entries[i].Publication
		if p == nil || p.CandidateIdentity != deliveryIdentity(c) || p.Target != "refs/heads/"+c.Target {
			continue
		}
		if p.Refused != "" {
			return false, false, nil
		}
		report := p.Report
		if report == nil {
			// Older intents refer to the full report by its task.
			for j := i - 1; j >= 0; j-- {
				if r := entries[j].Review; r != nil && r.Task == p.Review {
					report = r
					break
				}
			}
		}
		if report == nil || report.Task != p.Review || report.CandidateIdentity != p.CandidateIdentity || report.Head != c.Candidate || len(report.Accepted) != 0 || len(report.Findings) != 0 {
			return true, false, s.holdDelivery(ctx, ref, "Cannot verify the clean review for the publication. Inspect the candidate and the review in the journal.")
		}
		if p.Operation == "" || p.Checks == nil || p.Checks.Red || p.Checks.Commit != c.Candidate || p.Approval == "" || p.Review == "" {
			return true, false, s.holdDelivery(ctx, ref, "Incomplete delivery intent. Check the publication evidence before recovery.")
		}
		if p.Published != c.Candidate || p.RemoteHead == "" {
			if s.spaces == nil {
				return true, false, s.holdDelivery(ctx, ref, "Configure repository access to reconcile publication.")
			}
			remote, private := s.spaces.PushTarget(ref.Repo)
			pub := vcs.Publication{URL: remote, Private: private + fmt.Sprintf(".delivery/%x", sha256.Sum256([]byte(c.Target))), Target: p.Target, Base: c.Base, Candidate: c.Candidate}
			if s.vcs != nil && s.vcs.Tokens() != nil {
				pub.Token, err = s.vcs.Tokens().Token(ctx, ref.Repo)
				if err != nil {
					return true, false, err
				}
			}
			head, confirmed, err := vcs.ConfirmPublication(ctx, pub)
			if err != nil || !confirmed {
				return true, false, s.holdDelivery(ctx, ref, fmt.Sprintf("Publication outcome cannot be proved for %s. Inspect %s for %s before recovery. Remote head %s. Error %v", p.Operation, p.Target, c.Candidate, head, err))
			}
			proof := *p
			proof.Published, proof.RemoteHead = c.Candidate, head
			if err := s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Publication confirmed", Publication: &proof}); err != nil {
				return true, false, err
			}
		}
		settings, err := s.engine.SettingsOf(ctx, ref.Repo)
		if err != nil {
			return true, false, err
		}
		ready, err := s.deliveryCI(ctx, tk, c, "published", c.Candidate, settings.Merge.RequireCI)
		if !ready || err != nil {
			return true, false, err
		}
		for _, need := range append(append([]string{}, tk.Needs...), tk.Soft...) {
			n, err := s.tickets.Get(ctx, need)
			if err != nil || n.State != core.TicketDone {
				return true, false, err
			}
		}
		return true, true, nil
	}
	return false, false, nil
}

func (s *Server) publishDelivery(ctx context.Context, ticket, reviewTask string) (bool, error) {
	tk, err := s.tickets.Get(ctx, ticket)
	if err != nil || tk.Hold != "" || tk.State != core.TicketAwaitingApproval {
		return false, err
	}
	for _, need := range append(append([]string{}, tk.Needs...), tk.Soft...) {
		n, err := s.tickets.Get(ctx, need)
		if err != nil || n.State != core.TicketDone {
			return false, err
		}
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return false, err
	}
	settings, err := s.engine.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	c := journal.Summarize(entries).Candidate
	if c == nil || c.Target != tk.Delivery.TargetBranch || c.Results == nil || c.Results.Red || c.Results.Commit != c.Candidate {
		return false, nil
	}
	if s.deliveryBudget != nil {
		available, err := s.deliveryBudget(ctx, tk, c.Round)
		if err != nil || !available {
			return false, err
		}
	}
	findings, submitted, err := s.reviewOf(ctx, ticket, reviewTask)
	if err != nil || !submitted || findings != 0 {
		return false, err
	}
	by, err := s.directApproval(ctx, ticket)
	if err != nil || by == "" {
		return false, err
	}
	changed, err := s.saves.RestoreDeliveryLinks(ctx, tk, *c)
	if errors.Is(err, runner.ErrLinkUnrestored) {
		return false, fmt.Errorf("%v: %w", err, vcs.ErrMergeRefused)
	}
	if err != nil {
		return false, err
	}
	if changed {
		return false, vcs.ErrTargetChanged
	}
	ws, err := s.spaces.Get(ctx, ticket)
	if err != nil {
		return false, err
	}
	url, private := s.spaces.PushTarget(ref.Repo)
	// Publication never shares FETCH_HEAD with agent branch pushes.
	private += fmt.Sprintf(".delivery/%x", sha256.Sum256([]byte(c.Target)))
	p := vcs.Publication{Worktree: ws.Dir, URL: url, Private: private, Target: "refs/heads/" + c.Target, Base: c.Base, Candidate: c.Candidate}
	if s.vcs != nil && s.vcs.Tokens() != nil {
		p.Token, err = s.vcs.Tokens().Token(ctx, ref.Repo)
		if err != nil {
			return false, err
		}
	}
	operation := fmt.Sprintf("%x", sha256.Sum256([]byte(ticket+"\x00"+p.Target+"\x00"+c.Base+"\x00"+c.Candidate+"\x00"+c.Round)))
	var intent *journal.PublicationEntry
	for _, entry := range entries {
		if entry.Publication != nil && entry.Publication.CandidateIdentity == deliveryIdentity(c) && entry.Publication.Target == p.Target {
			operation = entry.Publication.Operation
			intent = entry.Publication
		}
	}
	if intent != nil && intent.Refused == "" {
		// Only reconcilePublication can resume a recorded attempt.
		return false, nil
	}
	base, err := vcs.PublicationTarget(ctx, p)
	if err != nil {
		return false, err
	}
	if base != c.Base {
		return false, vcs.ErrTargetChanged
	}
	green, err := s.deliveryCI(ctx, tk, c, "base", c.Base, settings.Merge.RequireCI)
	if err != nil || !green {
		return false, err
	}
	text := "Delivery retry authorized"
	if intent == nil {
		text = "Delivery intent"
	}
	intent = &journal.PublicationEntry{CandidateIdentity: deliveryIdentity(c), Operation: operation, Target: p.Target, Approval: by, Review: reviewTask, Checks: c.Results}
	for i := len(entries) - 1; i >= 0; i-- {
		if report := entries[i].Review; report != nil && report.Task == reviewTask {
			intent.Report = report
			break
		}
	}
	p.BeforePush = func(ctx context.Context) error {
		allowed, err := s.freshDeliveryGuards(ctx, ticket, reviewTask, c)
		if err != nil {
			return err
		}
		if !allowed {
			return vcs.ErrPublicationDeferred
		}
		return s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: text, Publication: intent})
	}
	remote, err := vcs.Publish(ctx, p)
	if err != nil {
		if errors.Is(err, vcs.ErrPublicationDeferred) {
			return false, nil
		}
		if errors.Is(err, vcs.ErrTargetChanged) || errors.Is(err, vcs.ErrMergeRefused) {
			return false, err
		}
		if errors.Is(err, vcs.ErrPublicationRefused) {
			intent.Refused = err.Error()
			if recordErr := s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Remote protection refused publication", Publication: intent}); recordErr != nil {
				return false, recordErr
			}
		}
		return false, s.holdDelivery(ctx, ref, "Publication refused. Preserve the candidate and resolve the remote error before retry: "+err.Error())
	}
	intent.Published, intent.RemoteHead = c.Candidate, remote
	err = s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Publication confirmed", Publication: intent})
	if err != nil {
		return false, err
	}
	return s.deliveryCI(ctx, tk, c, "published", c.Candidate, settings.Merge.RequireCI)
}

func (s *Server) freshDeliveryGuards(ctx context.Context, ticket, review string, candidate *journal.CandidateEntry) (bool, error) {
	tk, err := s.tickets.Get(ctx, ticket)
	if err != nil || tk.State != core.TicketAwaitingApproval || tk.Hold != "" || tk.Delivery.Mode != "direct" || tk.Delivery.TargetBranch != candidate.Target {
		return false, err
	}
	for _, need := range tk.Needs {
		n, err := s.tickets.Get(ctx, need)
		if err != nil || n.State != core.TicketDone {
			return false, err
		}
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return false, err
	}
	settings, err := s.engine.SettingsOf(ctx, ref.Repo)
	if err != nil || settings.Delivery != tk.Delivery {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	current := journal.Summarize(entries).Candidate
	if current == nil || deliveryIdentity(current) != deliveryIdentity(candidate) || current.Results == nil || current.Results.Red || current.Results.Commit != candidate.Candidate {
		return false, nil
	}
	findings, submitted, err := s.reviewOf(ctx, ticket, review)
	if err != nil || !submitted || findings > 0 {
		return false, err
	}
	by, err := s.directApproval(ctx, ticket)
	if err != nil || by == "" {
		return false, err
	}
	if s.deliveryBudget != nil {
		available, err := s.deliveryBudget(ctx, tk, candidate.Round)
		if err != nil || !available {
			return false, err
		}
	}
	changed, err := s.saves.RestoreDeliveryLinks(ctx, tk, *candidate)
	if err != nil {
		return false, err
	}
	if changed {
		return false, vcs.ErrTargetChanged
	}
	ws, err := s.spaces.Get(ctx, ticket)
	if err != nil {
		return false, err
	}
	if err := s.saves.RequireSubmitted(ctx, runner.Run{Ticket: ticket, Task: candidate.Round, Dir: ws.Dir}, tk.Delivery); err != nil {
		return false, fmt.Errorf("%v: %w", err, vcs.ErrMergeRefused)
	}
	if settings.Merge.RequireCI {
		return s.deliveryCI(ctx, tk, candidate, "base", candidate.Base, true)
	}
	return true, nil
}

func (s *Server) deliveryCI(ctx context.Context, tk core.Ticket, c *journal.CandidateEntry, phase, sha string, required bool) (bool, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	var previous *journal.TargetCIEntry
	for i := len(entries) - 1; i >= 0; i-- {
		ci := entries[i].TargetCI
		if ci != nil && (ci.CandidateIdentity == deliveryIdentity(c) || phase == "base") && ci.Phase == phase && ci.SHA == sha {
			previous = ci
			break
		}
	}
	state := "unknown"
	var readErr error
	if s.vcs != nil {
		state, readErr = s.vcs.CommitChecks(ctx, ref.Repo, sha)
	}
	timeout := tk.Delivery.TargetCITimeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ci := &journal.TargetCIEntry{CandidateIdentity: deliveryIdentity(c), Phase: phase, SHA: sha, State: state, Deadline: s.clock().UTC().Add(timeout)}
	if previous != nil {
		ci.Deadline = previous.Deadline
	}
	if readErr != nil {
		ci.State = "unknown"
		ci.Details = &journal.CIEntry{Commit: sha, Error: readErr.Error()}
	}
	ci.Held = required && ci.State != "success" && (ci.State == "failure" || !s.clock().Before(ci.Deadline) || (previous != nil && previous.Held))
	if ci.State == "failure" && s.vcs != nil {
		failure, err := s.vcs.FailureLog(ctx, ref.Repo, sha)
		ci.Details = &journal.CIEntry{Check: failure.Check, Commit: sha, URL: failure.URL, Output: failure.Output, Cut: failure.Cut}
		if err != nil {
			ci.Details.Error = err.Error()
		}
	}
	if previous == nil || previous.State != ci.State || previous.Held != ci.Held {
		if err := s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: fmt.Sprintf("Target CI %s at %s: %s", phase, sha, ci.State), TargetCI: ci}); err != nil {
			return false, err
		}
	}
	if ci.Held {
		fresh, err := s.tickets.Get(ctx, tk.Ref)
		if err != nil {
			return false, err
		}
		if fresh.Hold == "" {
			_, err = s.tickets.SetHold(ctx, "system", tk.Ref, "needs_input")
			return false, err
		}
	}
	return !required || ci.State == "success", nil
}

func (s *Server) resumeDelivery(ctx context.Context, tk core.Ticket) (bool, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	candidate := journal.Summarize(entries).Candidate
	if candidate == nil || len(journal.Summarize(entries).OpenQuestions) != 0 {
		return false, nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		ci := entries[i].TargetCI
		if ci == nil || ci.CandidateIdentity != deliveryIdentity(candidate) {
			continue
		}
		if !ci.Held {
			return false, nil
		}
		return s.deliveryCI(ctx, tk, candidate, ci.Phase, ci.SHA, true)
	}
	return false, nil
}

func (s *Server) deliveryQueueBlocked(ctx context.Context, ticket string) (bool, error) {
	tk, err := s.tickets.Get(ctx, ticket)
	if err != nil || tk.Delivery.Mode != "direct" || tk.State.Finished() {
		return false, err
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return false, err
	}
	settings, err := s.engine.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return false, err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return false, err
	}
	c := journal.Summarize(entries).Candidate
	if c == nil {
		return false, nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if ci := entries[i].TargetCI; ci != nil && ci.CandidateIdentity == deliveryIdentity(c) && ci.Phase == "published" && ci.SHA == c.Candidate {
			return settings.Merge.RequireCI && ci.State != "success", nil
		}
		if p := entries[i].Publication; p != nil && p.CandidateIdentity == deliveryIdentity(c) {
			return p.Refused == "" && (p.Published == "" || settings.Merge.RequireCI), nil
		}
	}
	return false, nil
}

func (s *Server) holdDelivery(ctx context.Context, ref tickets.Ref, reason string) error {
	if err := s.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: reason}); err != nil {
		return err
	}
	_, err := s.tickets.SetHold(ctx, "system", ref.String(), "needs_input")
	return err
}

func (s *Server) rebuildDelivery(ctx context.Context, ticket, implement string) (bool, error) {
	tk, err := s.tickets.Get(ctx, ticket)
	if err != nil || tk.Hold != "" {
		return false, err
	}
	ws, err := s.spaces.Get(ctx, ticket)
	if err != nil {
		return false, err
	}
	run := runner.Run{ID: implement + "-rebuild", Ticket: ticket, Task: implement, Profile: "daemon", Role: "implementer", Dir: ws.Dir}
	candidate, err := s.saves.Submit(ctx, run, tk.Delivery)
	if errors.Is(err, runner.ErrMainRed) {
		ref, parseErr := tickets.ParseRef(ticket)
		if parseErr != nil {
			return false, parseErr
		}
		return false, s.holdDelivery(ctx, ref, err.Error())
	}
	return candidate != nil && err == nil, err
}
