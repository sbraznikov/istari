package vcs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/github/ratelimit"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// Event types of pull requests (spec section 3.1: the VCS adapter's checks
// and reviews). They are read by polling; webhooks come later (#58).
const (
	EventChecks = "vcs.checks"
	EventReview = "vcs.review"
	// EventClosed: the pull request was merged or closed; its payload says
	// which with merged.
	EventClosed = "vcs.closed"
	// EventConflict: GitHub reported the pull request in conflict with its
	// base (mergeable false), once per head and base (spec 4.8).
	EventConflict = "vcs.conflicted"
	// EventMergeable: GitHub reported the pull request free of conflicts.
	EventMergeable = "vcs.mergeable_read"
	// EventRunning: the names of the checks that still run on the head
	// changed (spec section 9). Its prefix is not the one of EventChecks.
	EventRunning = "vcs.running_read"
)

const prKind = "pull_request"

// ChecksNone is the checks state of a pull request whose head commit still
// has no check runs and no commit statuses NoCIWindow after istari's last
// push to it: the repository has no CI (spec section 4.3).
const ChecksNone = "none"

// NoCIWindow is how long a pushed head may go without checks before the
// pull request is read as having no CI.
const NoCIWindow = 10 * time.Minute

// Tracked is a ticket's pull request as istari last saw it.
type Tracked struct {
	Ticket string `json:"ticket"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
	Head   string `json:"head,omitempty"` // the commit istari last pushed to it

	// ObservedHead is the current head read from GitHub, independent of CI (spec 4.8).
	ObservedHead string `json:"observed_head,omitempty"`

	// Replaced is the commit that push replaced: its checks are no longer
	// news, even while GitHub still shows it as the head.
	Replaced string `json:"replaced,omitempty"`
	Checks   string `json:"checks,omitempty"` // as Status.Checks, or ChecksNone
	SHA      string `json:"sha,omitempty"`    // the head commit the checks are of
	// Running names the checks that still ran on the head SHA at the last
	// poll; empty when none ran or when GitHub had not caught up with
	// istari's push (spec section 9).
	Running []string `json:"running,omitempty"`
	// Pushed is when istari last pushed to the pull request (Track or
	// Pushed): the no-CI window runs from here. Zero: tracked before the
	// window existed; the next poll starts the window at its own time.
	Pushed time.Time `json:"pushed"`
	Review string    `json:"review,omitempty"`
	Done   bool      `json:"done,omitempty"` // merged or closed: no longer polled
	// Mergeable is GitHub's last answer whether the pull request merges into
	// its base, MergeableClean or MergeableDirty, at the head MergeHead and the
	// base MergeBase; "" while GitHub has not answered for istari's head.
	Mergeable string `json:"mergeable,omitempty"`
	MergeHead string `json:"merge_head,omitempty"`
	MergeBase string `json:"merge_base,omitempty"`
	// Unrelated is the red head an implementer answered as not caused by the
	// change, with its Reason, until Rerun uses the answer up; Rerun is the
	// head whose failed jobs istari reran or tried to, and Reruns how often,
	// at most MaxReruns times per head (spec 4.3); RedReruns is how many of
	// those attempts Rerun reported RerunRed.
	Unrelated string `json:"unrelated,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Rerun     string `json:"rerun,omitempty"`
	Reruns    int    `json:"reruns,omitempty"`
	RedReruns int    `json:"red_reruns,omitempty"`
	// MainChecks is the CI state of the head MainSHA of the default branch
	// of Repo at the last poll that read it: pending, success, failure, or
	// ChecksNone for a head without checks; "" while none was read.
	MainChecks string `json:"main_checks,omitempty"`
	MainSHA    string `json:"main_sha,omitempty"`
	// MainError is why the last poll that tried to read the head of the
	// default branch could not; "" after a good read. MainChecks and MainSHA
	// keep the state read last.
	MainError string `json:"main_error,omitempty"`

	version int64
}

// MaxReruns is how often istari reruns, or tries to rerun, the failed jobs of
// one head answered unrelated; the next answer on it is spent (spec 4.3).
const MaxReruns = 2

// rerunsOf is how often the head was rerun or tried. A record from before
// the count names its head once.
func (t Tracked) rerunsOf(head string) int {
	if t.Rerun != head {
		return 0
	}
	return max(1, t.Reruns)
}

// What GitHub says about merging a pull request into its base.
const (
	MergeableClean = "clean"
	MergeableDirty = "dirty" // conflicts
)

// Watcher polls tracked pull requests and turns changes of their checks and
// reviews into events.
type Watcher struct {
	client   *Client
	store    store.Store
	clock    func() time.Time
	journal  *journal.Journal
	readMain func(ctx context.Context, ticket string) bool
}

// WatcherOptions configures a Watcher.
type WatcherOptions struct {
	Clock func() time.Time // nil: time.Now
	// Journal is where the watcher records a CI failure entry when it sees a
	// red head (spec 4.3); nil: a red head is only a vcs.checks event.
	Journal *journal.Journal
	// ReadMain tells whether the ticket of an open tracked pull request waits
	// for the CI of the main head (spec 4.8, auto mode). A poll reads the
	// main head of a repository only when ReadMain is true for one of its
	// tickets (spec 5). nil: each poll reads it.
	ReadMain func(ctx context.Context, ticket string) bool
}

// NewWatcher returns a watcher.
func NewWatcher(c *Client, s store.Store, opts WatcherOptions) *Watcher {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &Watcher{client: c, store: s, clock: opts.Clock, journal: opts.Journal, readMain: opts.ReadMain}
}

// Track starts watching a ticket's pull request.
func (w *Watcher) Track(ctx context.Context, ticket, repo string, pr Opened) error {
	now := w.clock().UTC()
	data, _ := json.Marshal(Tracked{Ticket: ticket, Repo: repo, Number: pr.Number, URL: pr.URL, Pushed: now})
	raw, _ := json.Marshal(map[string]any{"repo": repo, "number": pr.Number})
	_, err := w.store.Append(ctx, store.Event{Type: "vcs.tracked", At: now, Actor: "system", Ticket: ticket, Payload: raw},
		store.Change{Kind: prKind, ID: ticket, Data: data})
	if errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("vcs: %s already has a tracked pull request", ticket)
	}
	return err
}

// PullRequestOf returns the ticket's tracked pull request.
func (w *Watcher) PullRequestOf(ctx context.Context, ticket string) (Tracked, error) {
	rec, err := w.store.Get(ctx, prKind, ticket)
	if err != nil {
		return Tracked{}, err
	}
	var t Tracked
	if err := json.Unmarshal(rec.Data, &t); err != nil {
		return Tracked{}, err
	}
	t.version = rec.Version
	return t, nil
}

// SeenMerged reports whether the watch saw the ticket's pull request merged
// (spec 4.8: a human may merge it before istari does). It reads only what
// the watch recorded; false without a tracked pull request.
func (w *Watcher) SeenMerged(ctx context.Context, ticket string) (bool, error) {
	t, err := w.PullRequestOf(ctx, ticket)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || !t.Done {
		return false, err
	}
	events, err := w.store.Read(ctx, "", store.Filter{Ticket: ticket, TypePrefix: EventClosed}, 0)
	if err != nil {
		return false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != EventClosed {
			continue
		}
		var p struct{ Merged bool }
		if err := json.Unmarshal(events[i].Payload, &p); err != nil {
			return false, err
		}
		return p.Merged, nil
	}
	return false, nil
}

// Merged reports whether the ticket's pull request is merged: as the watch
// recorded it once it saw it closed, else as GitHub has it now. Sync asks
// before it reads a closed issue as a cancel, which may come before the
// watch's poll. false without a tracked pull request.
func (w *Watcher) Merged(ctx context.Context, ticket string) (bool, error) {
	t, err := w.PullRequestOf(ctx, ticket)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if t.Done {
		return w.SeenMerged(ctx, ticket)
	}
	s, err := w.client.Status(ctx, t.Repo, t.Number)
	return s.Merged, err
}

// Pushed records the commit istari pushed to a tracked pull request: the
// checks and the mergeable istari knew are of an older commit, so they are
// forgotten until GitHub reports on this one.
func (w *Watcher) Pushed(ctx context.Context, ticket, head string) error {
	for {
		t, err := w.PullRequestOf(ctx, ticket)
		if err != nil {
			return err
		}
		if old := cmp.Or(t.SHA, t.MergeHead, t.ObservedHead); old != "" {
			t.Replaced = old
		}
		t.Head, t.Checks, t.SHA, t.Pushed = head, "", "", w.clock().UTC()
		t.Mergeable, t.MergeHead, t.MergeBase = "", "", ""
		data, _ := json.Marshal(t)
		raw, _ := json.Marshal(map[string]any{"number": t.Number, "head": head})
		_, err = w.store.Append(ctx, store.Event{Type: "vcs.pushed", At: w.clock().UTC(), Actor: "system", Ticket: ticket, Payload: raw},
			store.Change{Kind: prKind, ID: ticket, Data: data, IfVersion: t.version})
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
}

// ErrNotRed refuses an unrelated answer on a head whose CI istari last read
// is neither red nor still running: there is nothing to rerun.
var ErrNotRed = errors.New("the CI istari last read is not red, there is nothing to rerun")

// Unrelated records an implementer's answer that the red CI of the pull
// request's head is not caused by the change (spec 4.3). A head whose run
// still runs may be answered too: one of its jobs may have failed already,
// and the rerun waits until the run has finished. It is refused while the
// head istari knows is green or has no CI.
func (w *Watcher) Unrelated(ctx context.Context, ticket, reason string) error {
	for {
		t, err := w.PullRequestOf(ctx, ticket)
		if err != nil {
			return err
		}
		if (t.Checks != "failure" && t.Checks != "pending") || t.SHA == "" {
			return fmt.Errorf("vcs: the CI of %s's pull request: %w", ticket, ErrNotRed)
		}
		t.Unrelated, t.Reason = t.SHA, reason
		data, _ := json.Marshal(t)
		raw, _ := json.Marshal(map[string]any{"number": t.Number, "sha": t.SHA, "reason": reason})
		_, err = w.store.Append(ctx, store.Event{Type: "vcs.answered_unrelated", At: w.clock().UTC(), Actor: "system", Ticket: ticket, Payload: raw},
			store.Change{Kind: prKind, ID: ticket, Data: data, IfVersion: t.version})
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
}

// Rerun reruns the failed jobs of the pull request's red head, when an
// implementer answered it as unrelated (spec 4.3), at most MaxReruns times
// per head. The answer is used up by the attempt: a rerun's red result, or a
// refused rerun, is reported RerunRed once and opens the unrelated round. A
// server error, a rate limit or a network error that stays after the retries
// is no refusal: Rerun returns it, and the answer stays for the next Rerun
// without an attempt. An answer on a head that was rerun or refused
// MaxReruns times already is spent. The checks istari knew are forgotten
// when a rerun starts, so the next poll reads its result, and a note in the
// journal says what was rerun and why, or why not.
func (w *Watcher) Rerun(ctx context.Context, ticket string) (core.RerunOutcome, error) {
	t, err := w.PullRequestOf(ctx, ticket)
	if errors.Is(err, store.ErrNotFound) {
		return core.RerunNone, nil
	}
	if err != nil || t.Checks != "failure" {
		return core.RerunNone, err
	}
	head, reason := t.SHA, t.Reason
	if t.Unrelated != head {
		if n := t.rerunsOf(head); n > t.RedReruns {
			return core.RerunRed, w.record(ctx, t, "vcs.rerun_reported_red", map[string]any{"number": t.Number, "sha": head, "reruns": n}, func(t *Tracked) {
				t.RedReruns = n
			})
		}
		return core.RerunNone, nil
	}
	if n := t.rerunsOf(head); n >= MaxReruns {
		return core.RerunSpent, w.spend(ctx, t, n)
	}
	jobs, rerr := w.client.RerunFailed(ctx, t.Repo, head)
	started := len(jobs) > 0
	if !started && errors.Is(rerr, errTransient) {
		return core.RerunNone, rerr // GitHub's passing trouble is no refusal: the answer stays and uses up no attempt
	}
	n := t.rerunsOf(head) + 1
	if err := w.record(ctx, t, "vcs.rerun", map[string]any{"number": t.Number, "sha": head, "jobs": jobs, "started": started, "reruns": n}, func(t *Tracked) {
		if t.Rerun != head {
			t.RedReruns = 0 // the count of reds is of the head rerun
		}
		t.Rerun, t.Reruns = head, n // GitHub has the rerun: it is recorded even when a poll came between
		if !started {
			t.RedReruns = n // reported red below
		}
		if t.Unrelated == head {
			t.Unrelated = ""
		}
		if started && t.SHA == head {
			t.Checks = ""
		}
	}); err != nil {
		return core.RerunNone, err
	}
	if !started {
		return core.RerunRed, w.note(ctx, ticket, fmt.Sprintf("CI on `%s` could not be rerun (%d of %d), so the unrelated round starts: %v. The implementer said it is not this change: %s", head, n, MaxReruns, rerr, reason))
	}
	text := fmt.Sprintf("CI on `%s` is rerun (%d of %d): %s. The implementer says it is not this change: %s", head, n, MaxReruns, strings.Join(jobs, ", "), reason)
	if rerr != nil {
		text += fmt.Sprintf(". Not rerun: %v", rerr)
	}
	return core.RerunStarted, w.note(ctx, ticket, text)
}

// Spent tells whether the pull request's head was rerun, or tried, MaxReruns
// times already (spec 4.3). It reads only what the watch recorded and changes
// nothing; false without a tracked pull request.
func (w *Watcher) Spent(ctx context.Context, ticket string) (bool, error) {
	t, err := w.PullRequestOf(ctx, ticket)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil && t.SHA != "" && t.rerunsOf(t.SHA) >= MaxReruns, err
}

// spend records that the unrelated answer on the tracked red head finds its
// reruns used up, and notes the head and its failed checks for the human who
// decides how to go on.
func (w *Watcher) spend(ctx context.Context, t Tracked, reruns int) error {
	head, reason := t.SHA, t.Reason
	checks := "its failed checks could not be read"
	if runs, err := w.client.failedRuns(ctx, t.Repo, head); err != nil {
		checks += ": " + err.Error()
	} else if len(runs) > 0 {
		names := make([]string, len(runs))
		for i, r := range runs {
			names[i] = r.Name
		}
		checks = "failed: `" + strings.Join(names, "`, `") + "`"
	}
	if err := w.record(ctx, t, "vcs.rerun_spent", map[string]any{"number": t.Number, "sha": head, "reason": reason, "reruns": reruns}, func(t *Tracked) {
		t.Unrelated = "" // the answer holds the ticket once; a human goes on from there
	}); err != nil {
		return err
	}
	return w.note(ctx, t.Ticket, fmt.Sprintf("CI on `%s` is not rerun again, and no further round starts: it was rerun, or could not be, %d times already; %s. The implementer says it is not this change: %s. A human decides how to go on.", head, reruns, checks, reason))
}

// record appends an event of the tracked pull request with change applied,
// reading it again when a poll came between.
func (w *Watcher) record(ctx context.Context, t Tracked, typ string, payload map[string]any, change func(*Tracked)) error {
	raw, _ := json.Marshal(payload)
	for {
		change(&t)
		data, _ := json.Marshal(t)
		_, err := w.store.Append(ctx, store.Event{Type: typ, At: w.clock().UTC(), Actor: "system", Ticket: t.Ticket, Payload: raw},
			store.Change{Kind: prKind, ID: t.Ticket, Data: data, IfVersion: t.version})
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
		if t, err = w.PullRequestOf(ctx, t.Ticket); err != nil {
			return err
		}
	}
}

// note records a system note in the ticket's journal.
func (w *Watcher) note(ctx context.Context, ticket, text string) error {
	if w.journal == nil {
		return nil
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return err
	}
	return w.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: text})
}

// EventMainChecks: the CI state of the head of the default branch, or that
// head, changed for a tracked pull request (spec 4.8).
const EventMainChecks = "vcs.main_checks_read"

// mainHead is the head of a repository's default branch and its CI state;
// err is why the poll could not read it.
type mainHead struct {
	sha, checks string
	err         error
}

// Poll reads every open tracked pull request once, and the CI of the head of
// the default branch once per repository. A failed read of that head keeps
// the state recorded last and records the cause.
func (w *Watcher) Poll(ctx context.Context) error {
	ctx = ratelimit.WithKind(ctx, ratelimit.KindPRWatch)
	recs, err := w.store.List(ctx, prKind)
	if err != nil {
		return err
	}
	var errs []error
	var open []Tracked
	wanted := map[string]bool{} // the repositories whose main head this poll reads
	for _, rec := range recs {
		var t Tracked
		if err := json.Unmarshal(rec.Data, &t); err != nil {
			errs = append(errs, err)
			continue
		}
		t.version = rec.Version
		if t.Done {
			continue
		}
		open = append(open, t)
		if !wanted[t.Repo] && (w.readMain == nil || w.readMain(ctx, t.Ticket)) {
			wanted[t.Repo] = true
		}
	}
	mains := map[string]*mainHead{}
	for _, t := range open {
		main, ok := mains[t.Repo]
		if !ok && wanted[t.Repo] {
			sha, checks, err := w.client.MainChecks(ctx, t.Repo)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: the default branch: %w", t.Repo, err))
			}
			main = &mainHead{sha: sha, checks: checks, err: err}
			mains[t.Repo] = main
		}
		if err := w.poll(ctx, t, main); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.Ticket, err))
		}
	}
	return errors.Join(errs...)
}

// poll reads the tracked pull request; main is nil when this poll does not
// read the main head of its repository, and the recorded state stays.
func (w *Watcher) poll(ctx context.Context, t Tracked, main *mainHead) error {
	s, err := w.client.Status(ctx, t.Repo, t.Number)
	if err != nil {
		return err
	}
	return w.observe(ctx, t, s, main)
}

// Observe records a live PR reading from review submission. The version
// on t prevents this reading from replacing a concurrent publication.
func (w *Watcher) Observe(ctx context.Context, t Tracked, s Status) error {
	return w.observe(ctx, t, s, nil)
}

func (w *Watcher) observe(ctx context.Context, t Tracked, s Status, main *mainHead) error {
	type change struct {
		typ     string
		payload map[string]any
	}
	var changes []change
	if t.Pushed.IsZero() { // tracked before the window existed: it starts now
		t.Pushed = w.clock().UTC()
		changes = append(changes, change{"vcs.window", map[string]any{"number": t.Number, "from": t.Pushed}})
	}
	stale := s.HeadSHA == t.Replaced && s.HeadSHA != t.Head // GitHub has not caught up with istari's push
	if !stale && s.HeadSHA != "" && s.HeadSHA != t.ObservedHead {
		t.ObservedHead = s.HeadSHA
		changes = append(changes, change{"vcs.head_read", map[string]any{"number": t.Number, "head": s.HeadSHA}})
	}
	checks := s.Checks
	if checks == "" && s.HeadSHA != "" && !w.clock().Before(t.Pushed.Add(NoCIWindow)) {
		checks = ChecksNone
	}
	var failed error // a CI failure entry that could not be recorded; the event goes on regardless
	if checks != "" && !stale && (checks != t.Checks || s.HeadSHA != t.SHA) {
		t.Checks, t.SHA = checks, s.HeadSHA
		changes = append(changes, change{EventChecks, map[string]any{"number": t.Number, "checks": checks, "sha": s.HeadSHA}})
		if checks == "failure" {
			failed = w.recordFailure(ctx, t)
		}
	}
	if running := runningOf(s, stale); !slices.Equal(running, t.Running) {
		t.Running = running
		changes = append(changes, change{EventRunning, map[string]any{"number": t.Number, "running": running, "sha": s.HeadSHA}})
	}
	if s.Review != t.Review && (t.Review != "" || s.Review != ReviewNone) {
		t.Review = s.Review
		changes = append(changes, change{EventReview, map[string]any{"number": t.Number, "review": s.Review, "by": s.By}})
	}
	if m, ok := mergeable(s, t, stale); ok {
		t.Mergeable, t.MergeHead, t.MergeBase = m, s.HeadSHA, s.BaseSHA
		typ := EventMergeable
		if m == MergeableDirty {
			typ = EventConflict
		}
		changes = append(changes, change{typ, map[string]any{"number": t.Number, "head": s.HeadSHA, "base": s.BaseSHA, "state": s.MergeableState}})
	}
	switch {
	case main == nil: // not read: the recorded state stays
	case main.err != nil:
		if cause := main.err.Error(); cause != t.MainError {
			t.MainError = cause
			changes = append(changes, change{EventMainChecks, map[string]any{"number": t.Number, "error": cause}})
		}
	case main.checks != t.MainChecks || main.sha != t.MainSHA || t.MainError != "":
		t.MainChecks, t.MainSHA, t.MainError = main.checks, main.sha, ""
		changes = append(changes, change{EventMainChecks, map[string]any{"number": t.Number, "checks": main.checks, "sha": main.sha}})
	}
	if (s.Merged || s.Closed) && !t.Done {
		t.Done = true
		changes = append(changes, change{EventClosed, map[string]any{"number": t.Number, "merged": s.Merged}})
	}
	for i, c := range changes {
		raw, _ := json.Marshal(c.payload)
		var more []store.Change
		if i == len(changes)-1 {
			data, _ := json.Marshal(t)
			more = append(more, store.Change{Kind: prKind, ID: t.Ticket, Data: data, IfVersion: t.version})
		}
		if _, err := w.store.Append(ctx, store.Event{Type: c.typ, At: w.clock().UTC(), Actor: "system", Ticket: t.Ticket, Payload: raw}, more...); err != nil {
			return errors.Join(failed, err)
		}
	}
	return failed
}

// runningOf gives the names of the checks that still run on the head, none
// for a head that istari's push replaced.
func runningOf(s Status, stale bool) []string {
	if stale || len(s.Running) == 0 {
		return nil
	}
	return slices.Sorted(slices.Values(s.Running))
}

// recordFailure appends a CI failure entry for the tracked head, once per
// commit and once more for its rerun: the failed jobs' logs, or why they
// could not be read. It comes before the vcs.checks event, so the rework
// brief has it.
func (w *Watcher) recordFailure(ctx context.Context, t Tracked) error {
	if w.journal == nil {
		return nil
	}
	ref, err := tickets.ParseRef(t.Ticket)
	if err != nil {
		return err
	}
	entries, err := w.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	rerun := t.Rerun == t.SHA
	for _, e := range entries {
		if e.Kind == journal.CI && e.CI.Commit == t.SHA && e.CI.Rerun == rerun {
			return nil // recorded by an earlier poll whose event did not get through
		}
	}
	f, err := w.client.FailureLog(ctx, t.Repo, t.SHA)
	ci := &journal.CIEntry{Check: f.Check, Commit: t.SHA, URL: f.URL, Output: f.Output, Cut: f.Cut, Rerun: rerun}
	if err != nil {
		ci.Error = err.Error()
	}
	if ci.Check == "" {
		ci.Check = "CI"
	}
	return w.journal.Append(ctx, ref, journal.Entry{Kind: journal.CI, Actor: "system", CI: ci})
}

// mergeable reads GitHub's answer whether the pull request merges into its
// base; ok is false when there is nothing new: GitHub has not computed it yet
// (null), the answer is of a head istari has replaced, or it is the one
// recorded for this head and base.
func mergeable(s Status, t Tracked, stale bool) (string, bool) {
	if s.Mergeable == nil || stale || s.Merged || s.Closed {
		return "", false
	}
	m := MergeableClean
	if !*s.Mergeable {
		m = MergeableDirty
	}
	if m == t.Mergeable && s.HeadSHA == t.MergeHead && s.BaseSHA == t.MergeBase {
		return "", false
	}
	return m, true
}
