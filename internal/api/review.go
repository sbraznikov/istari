package api

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// ReviewAnswer is what istari review submit answers: the findings code
// accepted and dropped. The verdict follows from them, by code.
type ReviewAnswer struct {
	Accepted int `json:"accepted"`
	Dropped  int `json:"dropped"`
}

// submitReview checks and records the reviewer's report and publishes it on
// the pull request (spec sections 7.6 and 7.7). It moves no ticket: the
// pipeline computes the verdict from the recorded report. A report outside
// its schema fails the run, unless a later report of the run is accepted.
func (s *Server) submitReview(ctx context.Context, r ReviewSubmitRequest) (any, error) {
	run, isAgent := runOf(ctx)
	switch {
	case !isAgent:
		return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari review submit is for the reviewer: it needs the run token in ISTARI_TOKEN"}
	case run.Role != "reviewer":
		return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the reviewer submits a review, not the " + run.Role}
	case s.reviews == nil || s.tracker == nil:
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "reviewing is off: istari has no workspaces or no ticket tracker"}
	}
	checked, err := s.checkReview(ctx, run, r.Report)
	if early := (*notInReview)(nil); errors.As(err, &early) {
		return nil, s.yieldReview(ctx, run, early)
	}
	if errors.Is(err, pipeline.ErrReviewHeadChanged) {
		if _, yieldErr := s.runs.Yield(ctx, run.ID, err.Error()); yieldErr != nil {
			return nil, yieldErr
		}
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "the pull request head changed. Stop without istari complete. The implementer must update the pull request"}
	}
	if err != nil {
		return nil, s.rejectOrYield(ctx, run, err)
	}
	// Published before it is recorded: a review the code host cannot take
	// leaves nothing behind, and the next run does it again (spec section 4.2).
	if checked.Candidate == nil {
		err = s.publishReview(ctx, run.Ticket, checked)
	}
	if errors.Is(err, tickets.ErrUnavailable) {
		return nil, s.rejectOrYield(ctx, run, err)
	}
	if err != nil {
		log.Printf("istari: review of %s: publishing on the pull request: %v", run.Ticket, err)
	}
	err = s.reviews.Record(ctx, run, checked)
	if errors.Is(err, tickets.ErrUnavailable) {
		return nil, s.rejectOrYield(ctx, run, err)
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.runs.Accept(ctx, run.ID); err != nil {
		return nil, err
	}
	return ReviewAnswer{Accepted: len(checked.Accepted), Dropped: len(checked.Dropped)}, nil
}

func (s *Server) checkReview(ctx context.Context, run runner.Run, raw string) (runner.ReviewCheck, error) {
	res, err := runner.ParseReviewResult([]byte(raw))
	if err != nil {
		return runner.ReviewCheck{}, err
	}
	if tk, err := s.tickets.Get(ctx, run.Ticket); err != nil || tk.State != core.TicketInReview {
		if err != nil {
			return runner.ReviewCheck{}, err
		}
		allowed, err := s.earlyReviewAllowed(ctx, run, tk)
		if err != nil {
			return runner.ReviewCheck{}, err
		}
		if !allowed {
			return runner.ReviewCheck{}, &notInReview{ticket: run.Ticket, state: tk.State}
		}
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return runner.ReviewCheck{}, err
	}
	t, err := s.tracker.Get(ctx, ref)
	if err != nil {
		return runner.ReviewCheck{}, err
	}
	tk, err := s.tickets.Get(ctx, run.Ticket)
	if err != nil {
		return runner.ReviewCheck{}, err
	}
	if tk.Delivery.Mode == "direct" {
		entries, err := journal.New(nil, s.store, nil).Stored(ctx, ref)
		if err != nil {
			return runner.ReviewCheck{}, err
		}
		candidate := journal.Summarize(entries).Candidate
		if candidate == nil || candidate.Base == "" || candidate.Candidate == "" || candidate.Round == "" {
			return runner.ReviewCheck{}, fmt.Errorf("review: submit a direct candidate before review")
		}
		return s.reviews.CheckCandidate(ctx, run, res, journal.StripWorkState(t.Body), candidate)
	}
	checked, err := s.reviews.Check(ctx, run, res, journal.StripWorkState(t.Body))
	if err != nil {
		return runner.ReviewCheck{}, err
	}
	if s.watch != nil {
		pr, err := s.watch.PullRequestOf(ctx, run.Ticket)
		if err != nil {
			return runner.ReviewCheck{}, err
		}
		if s.vcs != nil {
			status, err := s.vcs.Status(ctx, pr.Repo, pr.Number)
			if err != nil {
				return runner.ReviewCheck{}, err
			}
			if pr.Head != "" && status.HeadSHA != "" && status.HeadSHA != pr.Head && status.HeadSHA != pr.Replaced {
				if err := s.watch.Observe(ctx, pr, status); err != nil && !errors.Is(err, store.ErrConflict) {
					return runner.ReviewCheck{}, err
				}
				return runner.ReviewCheck{}, pipeline.ErrReviewHeadChanged
			}
			if status.HeadSHA != "" && status.HeadSHA != checked.Head {
				return runner.ReviewCheck{}, fmt.Errorf("review: reviewed head differs from the pull request head; review the current pull request head")
			}
		}
		if pr.Head != "" && pr.Head != checked.Head {
			return runner.ReviewCheck{}, fmt.Errorf("review: reviewed head differs from the tracked head; review the current pull request head")
		}
	}
	return checked, nil
}

// earlyReviewAllowed checks the explicit implement-only dependency (spec 4.2).
func (s *Server) earlyReviewAllowed(ctx context.Context, run runner.Run, tk core.Ticket) (bool, error) {
	if tk.State != core.TicketInProgress || tk.Delivery.Mode == "direct" || s.watch == nil {
		return false, nil
	}
	if _, err := s.watch.PullRequestOf(ctx, run.Ticket); err != nil {
		return false, nil
	}
	task, err := s.tasks.Get(ctx, run.Task)
	if err != nil {
		return false, err
	}
	if len(task.Needs) != 1 {
		return false, nil
	}
	dependency, err := s.tasks.Get(ctx, task.Needs[0])
	if err != nil {
		return false, err
	}
	return pipeline.StageOf(dependency) == "implement" && dependency.State == core.TaskCompleted, nil
}

// notInReview refuses a review because of the ticket's state, not the
// report: the agent could not have made it acceptable.
type notInReview struct {
	ticket string
	state  core.TicketState
}

func (e *notInReview) Error() string {
	return fmt.Sprintf("review: %s is %s; a review is submitted in in_review", e.ticket, e.state)
}

// yieldReview ends a review run that came too early without a result and
// without spending an attempt (spec section 4.2), and notes it once per task
// in the ticket's journal.
func (s *Server) yieldReview(ctx context.Context, run runner.Run, early *notInReview) error {
	// The note comes first: once the run yields, the task is handed out
	// again, and the next early run must find the note already written.
	if err := s.noteEarlyReview(ctx, run, early.state); err != nil {
		log.Printf("istari: review of %s: noting the early hand-out: %v", run.Ticket, err)
	}
	if _, err := s.runs.Yield(ctx, run.ID, early.Error()); err != nil {
		return err
	}
	return &core.Error{Code: core.CodeInvalidState, Message: early.Error() +
		". Stop and end your run without a result, without istari complete: istari asks for the review again once the ticket is in review"}
}

// noteEarlyReview records that a review task was handed out before its
// ticket was in review, unless the journal already says so for this task.
func (s *Server) noteEarlyReview(ctx context.Context, run runner.Run, state core.TicketState) error {
	jt, ok := s.tracker.(journal.Tracker)
	if !ok {
		return nil
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return err
	}
	j := journal.New(jt, s.store, s.clock)
	entries, err := j.Stored(ctx, ref)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Kind == journal.Note && e.ID == run.Task {
			return nil
		}
	}
	return j.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", ID: run.Task,
		Text: fmt.Sprintf("The review task %s was handed out before the ticket was in review: the ticket is %s. Its run ended without a result and spent no attempt.", run.Task, state)})
}

// publishReview posts the checked report on the ticket's pull request, the
// two axes apart; findings code dropped are not published.
func (s *Server) publishReview(ctx context.Context, ticket string, c runner.ReviewCheck) error {
	if s.vcs == nil || s.watch == nil {
		return nil
	}
	pr, err := s.watch.PullRequestOf(ctx, ticket)
	if err != nil {
		return err
	}
	return s.vcs.PublishReview(ctx, pr.Repo, pr.Number, c.Published())
}

// reviewOf tells how many findings code accepted in the report of a review
// task, from the ticket's journal; submitted is false while it has none.
func (s *Server) reviewOf(ctx context.Context, ticket, task string) (int, bool, error) {
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return 0, false, err
	}
	entries, err := journal.New(nil, s.store, nil).Stored(ctx, ref)
	if err != nil {
		return 0, false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if e := entries[i]; e.Kind == journal.Review && e.Review.Task == task {
			tk, err := s.tickets.Get(ctx, ticket)
			if err != nil {
				return 0, false, err
			}
			if tk.Delivery.Mode == "direct" {
				changed := &core.Error{Code: core.CodeInvalidState, Message: "the direct report does not match the current candidate; start a review of the current candidate before istari complete", Err: pipeline.ErrReviewHeadChanged}
				identity, err := s.reviews.DirectIdentity(ctx, ticket, task)
				if errors.Is(err, runner.ErrReviewCandidateChanged) {
					return 0, false, changed
				}
				if err != nil {
					return 0, false, err
				}
				if identity != e.Review.CandidateIdentity || e.Review.Head != identity.Candidate {
					return 0, false, changed
				}
				return max(len(e.Review.Findings), len(e.Review.Accepted)), true, nil
			}
			if s.watch != nil {
				pr, err := s.watch.PullRequestOf(ctx, ticket)
				if err != nil {
					return 0, false, err
				}
				if e.Review.Head == "" || (pr.ObservedHead != "" && pr.ObservedHead != pr.Replaced && e.Review.Head != pr.ObservedHead) || (pr.Head != "" && e.Review.Head != pr.Head) {
					return 0, false, pipeline.ErrReviewHeadChanged
				}
			}
			return len(e.Review.Findings), true, nil
		}
	}
	return 0, false, nil
}

// replyToFinding records the implementer's reply to a finding of the
// ticket's latest review in its journal (spec 7.6): the next reviewer reads
// it next to the finding.
func (s *Server) replyToFinding(ctx context.Context, r ReviewReplyRequest) (any, error) {
	run, isAgent := runOf(ctx)
	switch {
	case !isAgent:
		return nil, &core.Error{Code: runner.CodeTokenInvalid, Message: "istari review reply is for the implementer: it needs the run token in ISTARI_TOKEN"}
	case run.Role != "implementer":
		return nil, &core.Error{Code: CodeTokenForbidden, Message: "only the implementer replies to a finding, not the " + run.Role}
	}
	jt, ok := s.tracker.(journal.Tracker)
	if !ok {
		return nil, &core.Error{Code: core.CodeInvalidState, Message: "replies are off: istari has no ticket tracker"}
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return nil, err
	}
	j := journal.New(jt, s.store, s.clock)
	entries, err := j.Stored(ctx, ref)
	if err != nil {
		return nil, err
	}
	latest, ok := journal.LatestReview(entries)
	count := len(latest.Findings)
	if latest.Accepted != nil {
		count = len(latest.Accepted)
	}
	switch {
	case !ok:
		return nil, &core.Error{Code: core.CodeInvalidState, Message: run.Ticket + " has no review to reply to; a reply answers a finding of the latest review entry in the journal"}
	case r.Finding < 1 || r.Finding > count:
		return nil, &core.Error{Code: core.CodeInvalidState, Message: fmt.Sprintf("finding %d is not in the latest review of %s: it has %d; name one of them by its number in the review entry, from 1", r.Finding, run.Ticket, count)}
	}
	e := journal.Entry{Kind: journal.FindingReply, Actor: run.Agent(), Text: r.Text, Reply: &journal.ReplyEntry{Review: latest.Task, Finding: r.Finding}}
	if len(latest.Accepted) > 0 {
		e.Reply.ReportID = latest.ID
		e.Reply.FindingID = latest.Accepted[r.Finding-1].ID
	}
	if err := j.Append(ctx, ref, e); err != nil {
		return nil, err
	}
	return OK{OK: true}, nil
}

// unpublished ignores a delayed reading of the previous push. A recovered
// PR without a recorded push still uses the live head check at submission.
func (s *Server) unpublished(ctx context.Context, ref string) (bool, error) {
	if s.watch == nil {
		return false, nil
	}
	pr, err := s.watch.PullRequestOf(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !pr.Done && pr.Head != "" && pr.ObservedHead != "" && pr.ObservedHead != pr.Head && pr.ObservedHead != pr.Replaced, nil
}
