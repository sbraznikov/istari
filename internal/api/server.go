// Package api serves the daemon API over HTTP + JSON and the event stream (spec section 13).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/github/ratelimit"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/scheduler"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tickets/standard"
	"github.com/sbraznikov/istari/internal/vcs"
)

// Server serves the daemon API over HTTP + JSON:
//
//	GET  /v1/health
//	POST /v1/<operation>        one core operation; the body is its JSON request
//	GET  /v1/events             a page of events: after, project, ticket, type, limit
//	GET  /v1/events/stream      the same as server-sent events, live
//
// Operations are RPC-style rather than resource paths because ticket
// references contain '/' and '#'. A refusal by the core answers with its code:
// 404 for not_found, 409 for the others; a malformed request answers 400.
type Server struct {
	monitor        monitoringState
	deliveryBudget func(context.Context, core.Ticket, string) (bool, error)

	store     store.Store
	tasks     *core.Tasks
	tickets   *core.Tickets
	sched     *scheduler.Scheduler
	syncer    *tickets.Syncer
	journal   *journal.Journal // the one of the syncer and the runner
	spaces    *runner.Workspaces
	runs      *runner.Runs
	runner    *runner.Runner
	engine    *pipeline.Engine
	vcs       *vcs.Client
	githubApp bool // vcs acts as a GitHub App (ServerOptions.GitHubApp)
	watch     *vcs.Watcher
	saves     *runner.Checkpoints
	refines   *runner.Refines
	plans     *runner.Plans
	reviews   *runner.Reviews
	prs       *runner.PullRequests
	questions *runner.Questions
	slack     *slackLoop // nil: Slack is off
	tracker   tickets.SyncProvider
	github    *ratelimit.Transport // nil: no counts, no hold
	priority  string               // the default ticket priority; "" means core.DefaultPriority
	firstRepo string               // the first configured repository: where a plan goes without its own
	repos     map[string]bool      // the configured repositories: only their tickets get worktrees
	ops       map[string]operation
	changed   *notifier
	clock     func() time.Time
	daily     float64 // the daily budget in dollars (ServerOptions.DailyBudgetUSD)
	keys      keyLocks
	mu        sync.Mutex // one POST /v1/step at a time
	closing   chan struct{}
	once      sync.Once
	mux       *http.ServeMux
}

// ServerOptions configures a Server.
type ServerOptions struct {
	Clock  func() time.Time
	Limits core.Limits
	// Priority is the default ticket priority; "" means core.DefaultPriority.
	Priority string
	Tick     time.Duration // scheduler tick; 0 means scheduler.DefaultTick
	// Tracker and Repos turn on the ticket sync; without a tracker there is none.
	Tracker tickets.SyncProvider
	Repos   []tickets.SyncRepo
	// Standards turns on admission and the re-check on edit.
	Standards tickets.Standards
	// Workspaces turns on ticket worktrees when its DataDir is set.
	Workspaces runner.WorkspaceOptions
	// Runner turns on the runner when it has slots; it needs workspaces.
	Runner runner.RunnerOptions
	// Defaults are the installation's pipeline defaults; the repositories'
	// pipeline files are read from the tracker when it has them.
	Defaults config.Defaults
	// VCS is the GitHub side: pushes, pull requests, checks and reviews.
	VCS *vcs.Client
	// GitHubApp tells that VCS acts as a GitHub App ([github_app]): its pull
	// requests are the App's, so every human can approve them with a GitHub
	// review, and istari gate approve does not stand in for one (spec 4.3).
	GitHubApp bool
	// GitHub is the transport under Tracker and VCS: the sync and the PR
	// watch wait while its quota is low, and istari doctor reads its counts
	// (#208). nil: neither waits, and there are no counts.
	GitHub *ratelimit.Transport
	// Stepped serves POST /v1/step, one pass of a loop per request; only a
	// daemon of a test build sets it (spec section 3.1).
	Stepped bool
	// Retention is the installation's [retention]: the scheduler runs a
	// retention pass with it once an hour (spec sections 8 and 12). nil: no
	// retention pass.
	Retention *config.Retention
	// DaemonLog is the daemon's log: the retention pass removes its rotated
	// log files by retention.daemon_log. nil: there are none to remove.
	DaemonLog *DaemonLog
	// DailyBudgetUSD is the installation's [daemon] daily_budget_usd, which
	// budget.daily shows; 0: no cap (spec section 7.5).
	DailyBudgetUSD float64
	// Slack turns on the ticket threads in Slack; nil: Slack is off.
	Slack *SlackOptions
}

// NewServer returns the API on top of a store. Every append made through the
// server wakes the event streams.
func NewServer(s store.Store, opts ServerOptions) *Server {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	n := newNotifier()
	ns := notifyingStore{Store: s, n: n, clock: opts.Clock}
	srv := &Server{
		store:    ns,
		tickets:  core.NewTickets(ns, core.TicketOptions{Clock: opts.Clock}),
		changed:  n,
		clock:    opts.Clock,
		daily:    opts.DailyBudgetUSD,
		priority: opts.Priority,
		closing:  make(chan struct{}),
		mux:      http.NewServeMux(),
	}
	srv.tasks = core.NewTasks(ns, core.TaskOptions{Clock: opts.Clock, Limits: opts.Limits, DefaultPriority: opts.Priority, Unpublished: srv.unpublished})
	schedOpts := scheduler.Options{Clock: opts.Clock, Tick: opts.Tick, Prepare: srv.Prepare}
	if opts.Retention != nil {
		repos := make([]string, len(opts.Repos))
		for i, r := range opts.Repos {
			repos[i] = r.Repo
		}
		schedOpts.Retention = srv.retentionPass(*opts.Retention, repos, opts.DaemonLog)
	}
	srv.sched = scheduler.New(ns, srv.tasks, srv.Do, schedOpts)
	// One journal for the syncer, the runner and the watcher, so a ticket's
	// entries keep one order in the tracker and in istari's log. It writes to
	// the tracker when it can, else to istari's log.
	var jt journal.Tracker
	if t, ok := opts.Tracker.(journal.Tracker); ok {
		jt = t
	}
	j := journal.New(jt, ns, opts.Clock)
	srv.journal = j
	if opts.Tracker != nil {
		note := func(ctx context.Context, ref tickets.Ref, text string) error {
			return j.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: text})
		}
		comment := func(ctx context.Context, ref tickets.Ref, c tickets.Comment) error {
			return j.Append(ctx, ref, journal.Entry{Kind: journal.Comment, Actor: "human:" + c.Author, Text: c.Body, Link: c.URL})
		}
		answer := func(ctx context.Context, ref tickets.Ref, c tickets.Comment) (bool, error) {
			return j.AnswerComment(ctx, srv.tickets, ref, c)
		}
		syncOpts := tickets.SyncOptions{Clock: opts.Clock, Standards: opts.Standards, Needs: standard.Needs, SoftNeeds: standard.SoftNeeds, Parent: standard.Parent, Note: note, Comment: comment, Answer: answer, Merged: srv.merged}
		// The engine is made below; a sync starts only after NewServer.
		syncOpts.NotifyMerged = func(ctx context.Context, ref string) error { return srv.engine.NotifyMerged(ctx, ref) }
		if opts.GitHub != nil {
			syncOpts.Hold = opts.GitHub.Hold
		}
		srv.syncer = tickets.NewSyncer(opts.Tracker, srv.tickets, ns, opts.Repos, syncOpts)
	}
	srv.github = opts.GitHub
	srv.tracker = opts.Tracker
	if opts.Slack != nil {
		srv.slack = newSlackLoop(ns, *opts.Slack)
	}
	if len(opts.Repos) > 0 {
		srv.firstRepo = opts.Repos[0].Repo
	}
	srv.repos = map[string]bool{}
	for _, r := range opts.Repos {
		srv.repos[strings.ToLower(r.Repo)] = true
	}
	if opts.Workspaces.DataDir != "" {
		ws := opts.Workspaces
		ws.Clock = opts.Clock
		// A run reads the other repositories of its ticket's project (spec 7.2).
		ws.Projects = map[string][]string{}
		for _, r := range opts.Repos {
			ws.Projects[r.Project] = append(ws.Projects[r.Project], r.Repo)
		}
		if opts.Retention != nil {
			rule := opts.Retention.Workspaces
			ws.Retention = runner.WorkspaceRetention{Keep: rule.Mode == config.RetentionKeep, After: rule.Age()}
		}
		srv.spaces = runner.NewWorkspaces(ns, ws)
		if len(opts.Runner.Budgets) > 0 {
			budgetOptions := opts.Runner
			budgetOptions.Clock = opts.Clock
			srv.deliveryBudget = runner.New(ns, srv.tasks, srv.tickets, srv.spaces, budgetOptions).DeliveryBudget
		}
		var tokens vcs.Tokens
		if opts.VCS != nil {
			tokens = opts.VCS.Tokens()
		}
		srv.saves = runner.NewCheckpoints(srv.spaces, j, tokens, opts.Defaults.Zones)
		if len(opts.Runner.Slots) > 0 {
			ro := opts.Runner
			ro.Clock = opts.Clock
			ro.Checkpoints = srv.saves
			ro.Journal = j
			srv.runner = runner.New(ns, srv.tasks, srv.tickets, srv.spaces, ro)
		}
	}
	srv.runs = runner.NewRuns(ns, srv.tasks, opts.Clock)
	var files pipeline.Files
	if f, ok := opts.Tracker.(pipeline.Files); ok {
		files = f
	}
	if opts.VCS != nil {
		srv.vcs, srv.githubApp = opts.VCS, opts.GitHubApp
		// A red head's CI failure entry reaches the rework brief (spec 4.3).
		srv.watch = vcs.NewWatcher(opts.VCS, ns, vcs.WatcherOptions{Clock: opts.Clock, Journal: j, ReadMain: srv.waitsForAutoMerge})
	}
	var needsRefine func(ctx context.Context, tk core.Ticket) (bool, error)
	if opts.Tracker != nil && opts.Standards != nil {
		needsRefine = func(ctx context.Context, tk core.Ticket) (bool, error) {
			ref, err := tickets.ParseRef(tk.Ref)
			if err != nil {
				return false, nil
			}
			t, err := opts.Tracker.Get(ctx, ref)
			if err != nil {
				return false, err
			}
			conf, err := opts.Standards.Check(ctx, ref.Repo, t)
			if err != nil || len(conf.Deviations) == 0 {
				return false, err
			}
			// Only a ticket that would be admitted costs a refiner run (spec 4.5).
			return srv.syncer.Refinable(ctx, tk.Ref)
		}
		if rt, ok := opts.Tracker.(runner.RefineTracker); ok {
			var jt journal.Tracker
			if t, ok := opts.Tracker.(journal.Tracker); ok {
				jt = t
			}
			srv.refines = runner.NewRefines(rt, journal.New(jt, ns, opts.Clock), srv.tickets, opts.Standards)
		}
	}
	// hasPlan counts only a plan of the ticket's current work: one recorded
	// before its last reopen does not satisfy T4 (spec 4.1, T14).
	hasPlan := func(ctx context.Context, ref string) (bool, error) {
		r, err := tickets.ParseRef(ref)
		if err != nil {
			return false, nil
		}
		tk, err := srv.tickets.Get(ctx, ref)
		if err != nil {
			return false, err
		}
		entries, err := journal.New(nil, ns, nil).Stored(ctx, r)
		return slices.ContainsFunc(entries, func(e journal.Entry) bool {
			return e.Kind == journal.Plan && !e.At.Before(tk.ReopenedAt)
		}), err
	}
	var merged func(ctx context.Context, ref string) (bool, error)
	var checks func(ctx context.Context, ref string) (string, bool)
	var mainChecks func(ctx context.Context, ref string) (pipeline.MainCI, bool)
	var ready func(ctx context.Context, ref string) error
	var conflict func(ctx context.Context, ref string) (pipeline.PRConflict, bool, error)
	var rerun func(ctx context.Context, ref string) (core.RerunOutcome, error)
	var spent func(ctx context.Context, ref string) (bool, error)
	if srv.watch != nil {
		merged = srv.watch.SeenMerged
		rerun = srv.watch.Rerun // red CI an implementer answered as unrelated (spec 4.3)
		spent = srv.watch.Spent
		conflict = func(ctx context.Context, ref string) (pipeline.PRConflict, bool, error) {
			pr, err := srv.watch.PullRequestOf(ctx, ref)
			if errors.Is(err, store.ErrNotFound) {
				return pipeline.PRConflict{}, false, nil
			}
			return pipeline.PRConflict{PR: pr.Number, Head: pr.MergeHead}, err == nil && pr.Mergeable == vcs.MergeableDirty, err
		}
		checks = func(ctx context.Context, ref string) (string, bool) {
			pr, err := srv.watch.PullRequestOf(ctx, ref)
			if err != nil || pr.Checks == "" {
				return "", false
			}
			return pr.Checks, true
		}
		mainChecks = func(ctx context.Context, ref string) (pipeline.MainCI, bool) {
			pr, err := srv.watch.PullRequestOf(ctx, ref)
			if err != nil || pr.MainChecks == "" {
				return pipeline.MainCI{}, false
			}
			return pipeline.MainCI{State: pr.MainChecks, SHA: pr.MainSHA}, true
		}
		// The draft ends on green CI, before T6 (spec 4.3, stage verify).
		ready = func(ctx context.Context, ref string) error {
			pr, err := srv.watch.PullRequestOf(ctx, ref)
			if err != nil {
				return err
			}
			return opts.VCS.MarkReady(ctx, pr.Repo, pr.Number)
		}
	}
	// The engine's notes go to the ticket when the tracker takes comments.
	eo := pipeline.EngineOptions{Defaults: opts.Defaults, Files: files, Clock: opts.Clock, NeedsRefine: needsRefine, HasPlan: hasPlan, Checks: checks, MainChecks: mainChecks, Rerun: rerun, Spent: spent, Ready: ready, Review: srv.reviewOf, Unpublished: srv.unpublished, Merged: merged, Conflict: conflict, Journal: j, Log: ns}
	eo.ResolvePlan = srv.resolveSplit
	eo.Publish = srv.publishDelivery
	eo.ReconcilePublication = srv.reconcilePublication
	eo.DirectApproval = srv.directApproval
	eo.DirectChanges = srv.directChanges
	eo.Rebuild = srv.rebuildDelivery
	eo.ResumeDelivery = srv.resumeDelivery
	eo.DirectQueueBlocked = srv.deliveryQueueBlocked
	if srv.spaces != nil {
		eo.DirectQueueKey = func(repo, target string) string {
			remote, _ := srv.spaces.PushTarget(repo)
			return remote + "\x00" + target
		}
	}
	eo.Released = func(repo string) bool {
		return slices.ContainsFunc(opts.Repos, func(r tickets.SyncRepo) bool { return r.Released && strings.EqualFold(r.Repo, repo) })
	}
	if srv.watch != nil {
		eo.Approval, eo.Changes, eo.Merge = srv.mergeHooks()
		eo.MergedCommits = srv.mergedCommits
		eo.UpdateBranch = srv.updateBranch
		if srv.vcs != nil {
			eo.MergeCommit, eo.Release = srv.mergeCommit, srv.vcs.Release
		}
	}
	if srv.spaces != nil {
		eo.ValidateDelivery = srv.spaces.ValidateDelivery
	}
	srv.engine = pipeline.NewEngine(srv.tasks, srv.tickets, eo)
	if srv.runner != nil {
		srv.runner.SetSelfReview(func(ctx context.Context, repo string) bool {
			s, err := srv.engine.SettingsOf(ctx, repo)
			return err != nil || s.SelfReview
		})
		if srv.watch != nil && srv.vcs != nil {
			srv.runner.SetMergeCommit(srv.mergeCommit)
		}
	}
	if srv.saves != nil && srv.vcs != nil {
		srv.prs = runner.NewPullRequests(srv.saves, srv.vcs, srv.watch, srv.tickets)
	}
	srv.questions = runner.NewQuestions(j, srv.tickets)
	if srv.spaces != nil {
		var jt journal.Tracker
		if t, ok := opts.Tracker.(journal.Tracker); ok {
			jt = t
		}
		var sizer runner.Sizer
		if t, ok := opts.Tracker.(runner.RefineTracker); ok {
			sizer = t
		}
		srv.plans = runner.NewPlans(srv.spaces, journal.New(jt, ns, opts.Clock), srv.tickets, sizer)
		srv.reviews = runner.NewReviews(srv.spaces, journal.New(jt, ns, opts.Clock))
		if srv.syncer != nil {
			srv.plans.WithSplit(srv.tasks, opts.Tracker, srv.syncer.Created)
		}
	}
	srv.ops = srv.operations()
	srv.mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	srv.mux.HandleFunc("GET /v1/events", srv.events)
	srv.mux.HandleFunc("GET /v1/events/stream", srv.stream)
	for name, op := range srv.ops {
		srv.mux.HandleFunc("POST /v1/"+name, srv.handle(name, op))
	}
	if opts.Stepped {
		srv.mux.HandleFunc("POST /v1/step", srv.stepHandler())
	}
	return srv
}

// Store returns the store as the server writes it: appends wake the streams.
func (s *Server) Store() store.Store { return s.store }

// Tasks returns the task machine.
func (s *Server) Tasks() *core.Tasks { return s.tasks }

// Tickets returns the ticket machine.
func (s *Server) Tickets() *core.Tickets { return s.tickets }

// Syncer returns the ticket sync, or nil when no tracker is configured.
func (s *Server) Syncer() *tickets.Syncer { return s.syncer }

// RunWorkspaces moves every ticket of a configured repository through its
// pipeline and gives it the worktree its state calls for, at once
// and after every change, and once a minute to repair what was missed, until
// ctx ends. Without workspaces it returns at once.
func (s *Server) RunWorkspaces(ctx context.Context) {
	if len(s.repos) == 0 {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		changed := s.changed.wait()
		s.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-ticker.C:
		}
	}
}

// reconcile is one pass of RunWorkspaces: the pipeline first, so a ticket it
// starts gets its worktree at once, then the worktrees. Errors are logged;
// the next pass repairs them.
func (s *Server) reconcile(ctx context.Context) {
	all, err := s.tickets.List(ctx)
	if err == nil {
		recheck := false
		for _, tk := range s.configured(all) {
			if tk.Hold != "needs_input" || tk.State != core.TicketInProgress {
				continue
			}
			recheck = true
			if recoveryErr := s.recoverFormat(ctx, tk); recoveryErr != nil {
				log.Printf("format recovery %s: %v", tk.Ref, recoveryErr)
			}
		}
		if recheck {
			all, err = s.tickets.List(ctx)
		}
		if err == nil {
			err = s.engine.Reconcile(ctx, s.configured(all))
		}
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("istari: pipeline: %v", err)
	}
	if s.spaces != nil {
		all, err := s.tickets.List(ctx)
		if err == nil {
			err = s.spaces.Reconcile(ctx, s.configured(all))
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("istari: workspaces: %v", err)
		}
	}
}

// configured returns the tickets of the configured repositories.
func (s *Server) configured(all []core.Ticket) []core.Ticket {
	var out []core.Ticket
	for _, tk := range all {
		if ref, err := tickets.ParseRef(tk.Ref); err == nil && s.repos[strings.ToLower(ref.Repo)] {
			out = append(out, tk)
		}
	}
	return out
}

// waitsForAutoMerge tells the PR watch whether ticket waits for an auto
// merge: its repository merges in auto mode, and the ticket is in review or
// awaits approval (spec 4.8). Only then does the CI of the main head count,
// so only then does a poll read it (spec 5). A ticket or a pipeline that
// cannot be read counts as waiting: a needless read is safer than a merge
// on an old main state.
func (s *Server) waitsForAutoMerge(ctx context.Context, ticket string) bool {
	tk, err := s.tickets.Get(ctx, ticket)
	if err != nil {
		return true
	}
	if tk.State != core.TicketInReview && tk.State != core.TicketAwaitingApproval {
		return false
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return true
	}
	settings, err := s.engine.SettingsOf(ctx, ref.Repo)
	return err != nil || settings.Merge.Mode == pipeline.MergeAuto
}

// mergeHooks are the merge stage's ways to GitHub (spec 4.8), on the ticket's
// tracked pull request. The approval is asked only once the PR watch has seen
// an approving review, and the diff is read once per head, so a pull request
// that waits for a human costs no requests on every reconcile. Without one,
// the author's istari gate approve of the current head approves (spec 4.3).
func (s *Server) mergeHooks() (
	approval func(ctx context.Context, ref string) (string, error),
	changes func(ctx context.Context, ref string) (vcs.Changes, error),
	merge func(ctx context.Context, ref, method string) error,
) {
	var mu sync.Mutex                // serializes read: reconciles and requests may ask at once
	read := map[string]vcs.Changes{} // "<ticket> <head>" → its changes
	approval = func(ctx context.Context, ref string) (string, error) {
		pr, err := s.watch.PullRequestOf(ctx, ref)
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if pr.Review == "approved" {
			by, err := s.vcs.Approval(ctx, pr.Repo, pr.Number)
			if err != nil || by != "" {
				return by, err
			}
		}
		return s.gateApproval(ctx, pr)
	}
	changes = func(ctx context.Context, ref string) (vcs.Changes, error) {
		pr, err := s.watch.PullRequestOf(ctx, ref)
		if err != nil {
			return vcs.Changes{}, err
		}
		key := ref + " " + pr.SHA
		mu.Lock()
		c, ok := read[key]
		mu.Unlock()
		if ok && pr.SHA != "" {
			return c, nil
		}
		if c, err = s.vcs.Changes(ctx, pr.Repo, pr.Number); err != nil {
			return vcs.Changes{}, err
		}
		mu.Lock()
		read[key] = c
		mu.Unlock()
		return c, nil
	}
	merge = func(ctx context.Context, ref, method string) error {
		pr, err := s.watch.PullRequestOf(ctx, ref)
		if err != nil {
			return err
		}
		// A merge istari made before its task completed is not merged again:
		// GitHub would refuse it, and the refusal would read as T10.
		if merged, err := s.watch.Merged(ctx, ref); err != nil || merged {
			return err
		}
		return s.vcs.Merge(ctx, pr.Repo, pr.Number, method)
	}
	return approval, changes, merge
}

// mergedCommits reads the commits of the ticket's tracked pull request for
// the post-merge notification (spec 4.9); none when istari tracks no pull
// request of the ticket.
func (s *Server) mergedCommits(ctx context.Context, ref string) ([]vcs.Commit, error) {
	pr, err := s.watch.PullRequestOf(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.vcs.Commits(ctx, pr.Repo, pr.Number)
}

// mergeCommit reads the merge commit of the ticket's tracked pull request
// for the brief of a ticket that needs it (spec 4.4); "" when istari tracks
// no pull request of the ticket.
func (s *Server) mergeCommit(ctx context.Context, ref string) (string, error) {
	tk, err := s.tickets.Get(ctx, ref)
	if err != nil {
		return "", err
	}
	if tk.Delivery.Mode == "direct" {
		r, err := tickets.ParseRef(ref)
		if err != nil {
			return "", err
		}
		entries, err := s.journal.Stored(ctx, r)
		if err != nil {
			return "", err
		}
		for i := len(entries) - 1; i >= 0; i-- {
			if p := entries[i].Publication; p != nil && p.Published != "" {
				return p.Published, nil
			}
		}
		return "", nil
	}
	pr, err := s.watch.PullRequestOf(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.vcs.MergeCommit(ctx, pr.Repo, pr.Number)
}

// updateBranch brings the ticket's pull request up to date with the main
// branch before the merge queue merges it (spec 4.9). current is true when
// GitHub's head contains main and the PR watch has read that head, so the CI
// state the watch keeps is the head's.
func (s *Server) updateBranch(ctx context.Context, ref string) (current bool, err error) {
	pr, err := s.watch.PullRequestOf(ctx, ref)
	if err != nil {
		return false, err
	}
	head, updated, err := s.vcs.UpdateBranch(ctx, pr.Repo, pr.Number)
	if err != nil || updated {
		return false, err
	}
	return head == pr.ObservedHead, nil
}

// MergeRules is a repository's merge mode and the review rules of its main
// branch, for istari doctor (spec 11). Error is why the rules could not be
// read.
type MergeRules struct {
	DirectTarget string          `json:"direct_target,omitempty"`
	Repo         string          `json:"repo"`
	Mode         string          `json:"mode"`
	Rules        vcs.BranchRules `json:"rules"`
	Error        string          `json:"error,omitempty"`
}

// mergeRules reads the merge rules of each configured repository; none
// without VCS.
func (s *Server) mergeRules(ctx context.Context) []MergeRules {
	if s.vcs == nil {
		return nil
	}
	var out []MergeRules
	for _, repo := range slices.Sorted(maps.Keys(s.repos)) {
		r := MergeRules{Repo: repo}
		settings, err := s.engine.SettingsOf(ctx, repo)
		if err == nil {
			r.Mode = settings.Merge.Mode
			if settings.Delivery.Mode == "direct" {
				r.DirectTarget = settings.Delivery.TargetBranch
				if s.spaces != nil {
					err = s.spaces.ValidateDelivery(ctx, repo, settings.Delivery)
				} else {
					err = fmt.Errorf("cannot verify the target without repository access")
				}
				if err == nil {
					r.Rules, err = s.vcs.BranchRulesFor(ctx, repo, r.DirectTarget)
				}
			} else {
				r.Rules, err = s.vcs.BranchRules(ctx, repo)
			}
		}
		if err != nil {
			r.Error = err.Error()
		}
		out = append(out, r)
	}
	return out
}

// merged tells sync whether a ticket's pull request is merged (spec 4.8):
// fresh asks GitHub while the PR watch has not seen it closed yet.
func (s *Server) merged(ctx context.Context, ref string, fresh bool) (bool, error) {
	switch {
	case s.watch == nil:
		return false, nil
	case fresh:
		return s.watch.Merged(ctx, ref)
	default:
		return s.watch.SeenMerged(ctx, ref)
	}
}

// RunVCS polls the tracked pull requests every interval until ctx ends: their
// checks and reviews become events. Without VCS it returns at once.
func (s *Server) RunVCS(ctx context.Context, every time.Duration) {
	if s.watch == nil {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if s.github != nil && s.github.Hold(ctx, "the PR watch") != nil {
			return // ctx ended
		}
		// A refusal for the rate limit is "later" (#208): the next Hold waits.
		if err := s.watch.Poll(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, ratelimit.ErrRateLimited) {
			log.Printf("istari: pull requests: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Runner returns the runner, or nil when it is off; the daemon runs it.
func (s *Server) Runner() *runner.Runner { return s.runner }

// ReasonDaemonRestarted is how a run ends that a daemon left running.
const ReasonDaemonRestarted = "the daemon restarted"

// EndRunsLeftRunning ends the runs a previous daemon left running; the
// daemon calls it on start, before the runner starts a run (spec section 7.2).
func (s *Server) EndRunsLeftRunning(ctx context.Context) error {
	return s.runs.EndLeftRunning(ctx, ReasonDaemonRestarted)
}

// Scheduler returns the scheduler; the daemon runs it.
func (s *Server) Scheduler() *scheduler.Scheduler { return s.sched }

// Prepare checks a write request for later: op must be a write operation and
// request must decode and validate as its request. A request without an actor
// gets actor when the operation's request has one.
func (s *Server) Prepare(op string, request json.RawMessage, actor string) (json.RawMessage, error) {
	o, ok := s.ops[op]
	if !ok || o.again == nil {
		return nil, fmt.Errorf("%q is not a write operation", op)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request, &fields); err != nil {
		return nil, fmt.Errorf("the request is not a JSON object: %w", err)
	}
	if _, named := fields["actor"]; !named {
		fields["actor"], _ = json.Marshal(actor)
		withActor, _ := json.Marshal(fields)
		if o.check(withActor) == nil {
			return withActor, nil
		}
	}
	if err := o.check(request); err != nil {
		return nil, err
	}
	return request, nil
}

// Do performs a write operation as an HTTP request with an idempotency key
// would. Refusals and malformed requests come back as *core.Error.
func (s *Server) Do(ctx context.Context, op, key string, request json.RawMessage) error {
	o, ok := s.ops[op]
	if !ok || o.again == nil {
		return &core.Error{Code: "bad_request", Message: fmt.Sprintf("%q is not a write operation", op)}
	}
	var err error
	if key != "" {
		_, err = s.idempotent(ctx, key, op, o, request)
	} else {
		_, err = o.run(ctx, request)
	}
	var bad errBadRequest
	if errors.As(err, &bad) {
		return &core.Error{Code: "bad_request", Message: bad.Error(), Err: err}
	}
	return err
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Close ends the event streams; ordinary requests are not affected.
func (s *Server) Close() { s.once.Do(func() { close(s.closing) }) }

// operation is one API operation. run decodes its request from raw and returns
// the response; check only decodes and validates. A write has again, which
// answers a repeat of an idempotency key from the current projections; reads
// have none.
type operation struct {
	run   func(ctx context.Context, raw json.RawMessage) (any, error)
	check func(raw json.RawMessage) error
	again func(ctx context.Context, done requestRecord) (any, error)
	// rerun makes a repeat run the request again in place of again: the
	// write converges, so a second run does only what the first one left.
	rerun bool
}

// convergent marks a write whose repeat runs the request again.
func convergent(op operation) operation {
	op.rerun = true
	return op
}

func read[Req any](f func(ctx context.Context, req Req) (any, error)) operation {
	return operation{run: decode(f), check: checker[Req]()}
}

func write[Req any](again func(context.Context, requestRecord) (any, error), f func(ctx context.Context, req Req) (any, error)) operation {
	return operation{run: decode(f), check: checker[Req](), again: again}
}

func checker[Req any]() func(json.RawMessage) error {
	run := decode(func(context.Context, Req) (any, error) { return nil, nil })
	return func(raw json.RawMessage) error {
		_, err := run(context.Background(), raw)
		return err
	}
}

// errBadRequest marks a request the server could not understand.
type errBadRequest struct{ err error }

func (e errBadRequest) Error() string { return e.err.Error() }

// validator is a request that checks itself, e.g. that it names an actor.
type validator interface{ validate() error }

// decode adapts a typed operation: it decodes the request strictly (unknown
// fields are an error) and validates it.
func decode[Req any](f func(ctx context.Context, req Req) (any, error)) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var req Req
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return nil, errBadRequest{fmt.Errorf("decoding request: %w", err)}
		}
		if v, ok := any(&req).(validator); ok {
			if err := v.validate(); err != nil {
				return nil, errBadRequest{err}
			}
		}
		return f(ctx, req)
	}
}

// maxRequestBytes bounds a request body.
const maxRequestBytes = 1 << 20

func (s *Server) handle(name string, op operation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err != nil {
			writeError(w, errBadRequest{fmt.Errorf("reading request: %w", err)})
			return
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			raw = []byte("{}") // no body is an empty request
		}
		ctx := r.Context()
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			// An agent's request: it acts as its run's agent, on its run's
			// ticket only (spec sections 7.2 and 11).
			var run runner.Run
			if run, raw, err = s.asAgent(ctx, name, raw, token); err != nil {
				writeError(w, err)
				return
			}
			ctx = context.WithValue(ctx, runKey{}, run)
		}
		var resp any
		key := r.Header.Get(IdempotencyHeader)
		if strings.HasPrefix(key, timerKeyPrefix) {
			writeError(w, errBadRequest{fmt.Errorf("idempotency keys starting with %q belong to the scheduler", timerKeyPrefix)})
			return
		}
		if key != "" && op.again != nil {
			resp, err = s.idempotent(ctx, key, name, op, raw)
		} else {
			resp, err = op.run(ctx, raw)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// ErrorBody is the JSON body of every failed request.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, err error) {
	var coreErr *core.Error
	var bad errBadRequest
	switch {
	case errors.Is(err, store.ErrInvalidCursor):
		writeJSON(w, http.StatusBadRequest, ErrorBody{Code: "bad_request", Message: err.Error()})
	case errors.As(err, &coreErr):
		status := http.StatusConflict
		switch coreErr.Code {
		case core.CodeNotFound:
			status = http.StatusNotFound
		case CodeTrackerUnavailable:
			status = http.StatusServiceUnavailable
		case runner.CodeTokenInvalid:
			status = http.StatusUnauthorized
		case runner.CodeTokenScope, CodeTokenForbidden, vcs.CodePushRefused:
			status = http.StatusForbidden
		}
		writeJSON(w, status, ErrorBody{Code: coreErr.Code, Message: coreErr.Message})
	case errors.As(err, &bad):
		writeJSON(w, http.StatusBadRequest, ErrorBody{Code: "bad_request", Message: bad.Error()})
	default:
		log.Printf("istari: internal error: %v", err)
		writeJSON(w, http.StatusInternalServerError, ErrorBody{Code: "internal", Message: err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck // the status is sent; a body that fails to write means the client went away
}
