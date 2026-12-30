package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
)

// Event types of ticket workspaces.
const (
	EventWorkspaceCreated = "workspace.created"
	EventWorkspaceRemoved = "workspace.removed"
	EventWorkspaceKept    = "workspace.kept" // not removed: it holds work that is not pushed
)

const workspaceKind = "workspace"

// Workspace states.
const (
	WorkspaceActive  = "active"
	WorkspaceKept    = "kept"
	WorkspaceRemoved = "removed"
)

// Workspace is a ticket's git worktree (spec section 7.2).
type Workspace struct {
	Ticket  string    `json:"ticket"`
	Project string    `json:"project"`
	Repo    string    `json:"repo"`
	Dir     string    `json:"dir"`
	Branch  string    `json:"branch"`
	State   string    `json:"state"`            // active, kept or removed
	Reason  string    `json:"reason,omitempty"` // why a kept workspace was not removed
	Updated time.Time `json:"updated"`

	version int64
}

// WorkspaceOptions configures Workspaces.
type WorkspaceOptions struct {
	DataDir string
	// Server is the git server of the repositories; "" means
	// https://github.com.
	Server string
	// Remote returns the git URL of a repository (owner/repo); nil means
	// <Server>/<repo>.git.
	Remote func(repo string) string
	Clock  func() time.Time
	// Retention is retention.workspaces (spec section 12); the zero value
	// is the default: remove the worktree at once at done and canceled.
	Retention WorkspaceRetention
	// Projects gives the repositories (owner/repo) of each project; a
	// ticket's worktree has a read-only checkout of each other repository
	// of its project (spec section 7.2). nil: no ticket gets such a
	// checkout.
	Projects map[string][]string
}

// WorkspaceRetention is how long a worktree stays after its ticket is done or
// canceled (spec section 12, retention.workspaces).
type WorkspaceRetention struct {
	Keep  bool          // mode keep: istari does not remove the worktree
	After time.Duration // mode delete: the retention pass removes it after this time; 0: at once
}

// atOnce tells whether a done or canceled ticket loses its worktree at once.
func (r WorkspaceRetention) atOnce() bool { return !r.Keep && r.After == 0 }

// Workspaces keeps the worktrees of tickets. Every repository has one clone
// of istari's own in <data_dir>/repos, fetched from its remote; the worktrees
// are made from it, so the human's working copy is never used or changed.
type Workspaces struct {
	store store.Store
	opts  WorkspaceOptions
	mu    sync.Mutex // one change of the worktrees and clones at a time
	// checked is when a kept workspace was last checked for unsaved work;
	// it is checked again at most once a minute, as each check fetches.
	checked map[string]time.Time

	fetches fetches

	scheduler checkScheduler
	snapshots checkCapacity
}

// fetches are the git fetches running, one per clone at most.
type fetches struct {
	mu      sync.Mutex        // serializes changes of running; not held while git runs
	running map[string]*fetch // by the clone's git dir
}

// fetch is one git fetch of a clone; done is closed when err is set.
type fetch struct {
	done chan struct{}
	err  error
}

// NewWorkspaces returns the ticket workspaces.
func NewWorkspaces(s store.Store, opts WorkspaceOptions) *Workspaces {
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &Workspaces{store: s, opts: opts, checked: map[string]time.Time{}, fetches: fetches{running: map[string]*fetch{}}}
}

// Ensure returns the ticket's worktree, creating it when it does not exist:
// in <data_dir>/workspaces/<project>/<repo>/<ticket> on the ticket's branch.
// A branch that exists, locally or on the remote, is checked out again, so a
// lost worktree is recreated from the ticket branch; otherwise a new branch
// istari/<key>/<slug> starts from the main branch.
func (w *Workspaces) Ensure(ctx context.Context, tk core.Ticket) (Workspace, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ws, err := w.ensure(ctx, tk)
	if err != nil {
		return ws, err
	}
	ws.Reason, err = w.recoveryConflicts(ctx, ws)
	return ws, err
}

// ValidateDelivery checks that a direct target names an existing remote branch.
func (w *Workspaces) ValidateDelivery(ctx context.Context, repo string, settings core.DeliverySettings) error {
	if settings.Mode != "direct" {
		return nil
	}
	if _, err := gitOut(ctx, "", "check-ref-format", "refs/heads/"+settings.TargetBranch); err != nil {
		return fmt.Errorf("delivery.target_branch %q: use a valid branch name: %w", settings.TargetBranch, err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	clone, err := w.clone(ctx, repo)
	if err != nil {
		return err
	}
	out, err := gitOut(ctx, clone, "ls-remote", "--heads", "origin", "refs/heads/"+settings.TargetBranch)
	if err != nil {
		return fmt.Errorf("delivery.target_branch %q: %w", settings.TargetBranch, err)
	}
	for _, line := range strings.Split(out, "\n") {
		_, ref, ok := strings.Cut(line, "\t")
		if ok && ref == "refs/heads/"+settings.TargetBranch {
			return nil
		}
	}
	return fmt.Errorf("delivery.target_branch %q does not exist: select an existing remote branch", settings.TargetBranch)
}

func (w *Workspaces) ensure(ctx context.Context, tk core.Ticket) (Workspace, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return Workspace{}, err
	}
	if ref.Provider != "gh" {
		return Workspace{}, fmt.Errorf("workspace of %s: only GitHub repositories have workspaces so far", tk.Ref)
	}
	ws, err := w.get(ctx, tk.Ref)
	if err != nil {
		return Workspace{}, err
	}
	if ws.State == WorkspaceActive && isWorktree(ctx, ws.Dir) {
		return ws, w.reconcileSnapshots(ctx, ws, false)
	}
	ws.Ticket, ws.Repo = tk.Ref, ref.Repo
	if ws.Dir == "" {
		ws.Project = tk.Project
		if ws.Project == "" {
			ws.Project = repoName(ref.Repo)
		}
		ws.Dir = filepath.Join(w.opts.DataDir, "workspaces", ws.Project, repoName(ref.Repo), strconv.Itoa(ref.Number))
	}
	if isWorktree(ctx, ws.Dir) {
		// The worktree is there: kept at a removal, or made before istari
		// could record it. It is the ticket's again, as it is.
		if ws.Branch, err = gitOut(ctx, ws.Dir, "branch", "--show-current"); err != nil {
			return Workspace{}, err
		}
		if err := InstallTicketHook(ctx, ws.Dir, tk.Ref); err != nil {
			return Workspace{}, err
		}
		ws.State, ws.Reason = WorkspaceActive, ""
		delete(w.checked, ws.Ticket)
		if err := w.reconcileSnapshots(ctx, ws, false); err != nil {
			return Workspace{}, err
		}
		return ws, w.commit(ctx, &ws, EventWorkspaceCreated, map[string]any{"dir": ws.Dir, "branch": ws.Branch, "from": "the existing worktree"})
	}
	clone, err := w.clone(ctx, ref.Repo)
	if err != nil {
		return Workspace{}, err
	}
	if ws.Branch == "" {
		if ws.Branch, err = remoteBranch(ctx, clone, ref); err != nil {
			return Workspace{}, err
		}
	}
	if ws.Branch == "" {
		ws.Branch = Branch(ref, tk.Title)
	}
	if _, err := gitOut(ctx, clone, "worktree", "prune"); err != nil {
		return Workspace{}, err
	}
	if err := os.MkdirAll(filepath.Dir(ws.Dir), 0o755); err != nil {
		return Workspace{}, err
	}
	var from string
	local, remote := "refs/heads/"+ws.Branch, "refs/remotes/origin/"+ws.Branch
	switch {
	case hasRef(ctx, clone, local):
		from = ws.Branch
		// The remote moved on (another machine pushed): take it, unless the
		// local branch has commits of its own.
		recovery, scanErr := gitOut(ctx, clone, "for-each-ref", "--format=%(refname)", "refs/istari/recovery/"+ws.Branch+"/")
		if scanErr != nil {
			return Workspace{}, scanErr
		}
		if recovery == "" && hasRef(ctx, clone, remote) && isAncestor(ctx, clone, local, remote) {
			if _, err := gitOut(ctx, clone, "update-ref", local, remote); err != nil {
				return Workspace{}, err
			}
			from = "origin/" + ws.Branch
		}
		_, err = gitOut(ctx, clone, "worktree", "add", ws.Dir, ws.Branch)
	case hasRef(ctx, clone, remote):
		from = "origin/" + ws.Branch
		_, err = gitOut(ctx, clone, "worktree", "add", "-b", ws.Branch, ws.Dir, from)
	default:
		main, merr := mainBranch(ctx, clone)
		if tk.Delivery.Mode == "direct" {
			main, merr = tk.Delivery.TargetBranch, nil
		}
		if merr != nil {
			return Workspace{}, merr
		}
		from = "origin/" + main
		_, err = gitOut(ctx, clone, "worktree", "add", "-b", ws.Branch, ws.Dir, from)
	}
	if err != nil {
		return Workspace{}, err
	}
	if err := InstallTicketHook(ctx, ws.Dir, tk.Ref); err != nil {
		return Workspace{}, err
	}
	if err := w.restoreSnapshot(ctx, ws); err != nil {
		return Workspace{}, err
	}
	ws.State, ws.Reason = WorkspaceActive, ""
	delete(w.checked, ws.Ticket)
	if err := w.commit(ctx, &ws, EventWorkspaceCreated, map[string]any{"dir": ws.Dir, "branch": ws.Branch, "from": from}); err != nil {
		return Workspace{}, err
	}
	return ws, nil
}

// Remove deletes the ticket's worktree and its local branch, at done and at
// canceled (spec section 7.2). A worktree with uncommitted changes or commits
// that are not on the remote is kept instead, with one workspace.kept event:
// losing work is worse than leaving a directory behind. The remote branch is
// not touched.
func (w *Workspaces) Remove(ctx context.Context, tk core.Ticket) (Workspace, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.remove(ctx, tk.Ref, false)
}

// remove removes the ticket's worktree; now checks a kept one at once,
// instead of at most once a minute.
func (w *Workspaces) remove(ctx context.Context, ref string, now bool) (Workspace, error) {
	ws, err := w.get(ctx, ref)
	if err != nil || ws.Ticket == "" || ws.State == WorkspaceRemoved {
		return ws, err
	}
	at := w.opts.Clock()
	if ws.State == WorkspaceKept && !now && at.Sub(w.checked[ref]) < time.Minute {
		return ws, nil
	}
	w.checked[ref] = at
	clone := w.clonePath(ws.Repo)
	worktree := isWorktree(ctx, ws.Dir)
	var reason string
	switch {
	case worktree:
		reason, err = w.unsaved(ctx, ws.Dir, "HEAD")
	case hasRef(ctx, clone, "refs/heads/"+ws.Branch):
		// The directory is gone; the local branch may hold the only copy.
		reason, err = w.unsaved(ctx, clone, "refs/heads/"+ws.Branch)
	}
	if err != nil {
		return Workspace{}, err
	}
	if reason != "" {
		if ws.State == WorkspaceKept && ws.Reason == reason {
			return ws, nil
		}
		ws.State, ws.Reason = WorkspaceKept, reason
		return ws, w.commit(ctx, &ws, EventWorkspaceKept, map[string]any{"dir": ws.Dir, "reason": reason})
	}
	if worktree {
		if _, err := gitOut(ctx, clone, "worktree", "remove", ws.Dir); err != nil {
			return Workspace{}, err
		}
	} else if err := os.RemoveAll(ws.Dir); err != nil {
		return Workspace{}, err
	}
	// verify_red's worktree holds only the previous code: nothing to lose.
	gitOut(ctx, clone, "worktree", "remove", "--force", redDir(ws)) //nolint:errcheck // the RemoveAll and prune below clear what is left
	if err := os.RemoveAll(redDir(ws)); err != nil {
		return Workspace{}, err
	}
	if err := w.removeSiblings(ctx, ws); err != nil {
		return Workspace{}, err
	}
	if _, err := gitOut(ctx, clone, "worktree", "prune"); err != nil {
		return Workspace{}, err
	}
	if hasRef(ctx, clone, "refs/heads/"+ws.Branch) {
		if _, err := gitOut(ctx, clone, "branch", "-D", ws.Branch); err != nil {
			return Workspace{}, err
		}
	}
	delete(w.checked, ref)
	ws.State, ws.Reason = WorkspaceRemoved, ""
	return ws, w.commit(ctx, &ws, EventWorkspaceRemoved, map[string]any{"dir": ws.Dir, "branch": ws.Branch})
}

// unsaved says what removing would lose, or "": in dir, a worktree,
// uncommitted changes; in dir, a worktree or the clone, commits of rev that
// the remote has on no branch. The remote is fetched first.
func (w *Workspaces) unsaved(ctx context.Context, dir, rev string) (string, error) {
	if rev == "HEAD" {
		status, err := gitOut(ctx, dir, "status", "--porcelain")
		if err != nil {
			return "", err
		}
		if status != "" {
			return "uncommitted changes", nil
		}
	}
	if err := w.fetch(ctx, dir); err != nil {
		return "", err
	}
	// Commits are safe once the remote has them on some branch: the ticket
	// branch, or the main branch after a merge commit.
	out, err := gitOut(ctx, dir, "rev-list", "--count", rev, "--not", "--remotes=origin")
	if err != nil {
		return "", err
	}
	if out != "0" {
		return out + " commits not on the remote", nil
	}
	return "", nil
}

// Reconcile gives every ticket the worktree its state calls for (spec
// section 7.2): from T3 until merge a ticket has one; a parent split into
// children (T5) has none of its own; done and canceled tickets lose theirs.
// Tickets before planning have none: the refiner reads the main branch. It
// is idempotent, so it also repairs what a restart or a hand left behind.
func (w *Workspaces) Reconcile(ctx context.Context, all []core.Ticket) error {
	var errs []error
	for _, tk := range all {
		if ref, err := tickets.ParseRef(tk.Ref); err != nil || ref.Provider != "gh" {
			continue
		}
		var err error
		switch tk.State {
		case core.TicketPlanning, core.TicketInProgress, core.TicketInReview, core.TicketAwaitingApproval:
			var parent bool
			if parent, err = w.split(ctx, tk.Ref); err == nil {
				if parent {
					_, err = w.Remove(ctx, tk)
				} else {
					_, err = w.Ensure(ctx, tk)
				}
			}
		case core.TicketDone, core.TicketCanceled:
			if w.opts.Retention.atOnce() {
				_, err = w.Remove(ctx, tk)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", tk.Ref, err))
		}
	}
	return errors.Join(errs...)
}

// List returns every workspace istari has recorded, removed ones included.
func (w *Workspaces) List(ctx context.Context) ([]Workspace, error) {
	recs, err := w.store.List(ctx, workspaceKind)
	if err != nil {
		return nil, err
	}
	out := make([]Workspace, 0, len(recs))
	for _, rec := range recs {
		var ws Workspace
		if err := json.Unmarshal(rec.Data, &ws); err != nil {
			return nil, fmt.Errorf("workspace %s: %w", rec.ID, err)
		}
		ws.version = rec.Version
		out = append(out, ws)
	}
	return out, nil
}

// Orphans returns the worktrees that should not exist: of a ticket istari does
// not know, or of a done or canceled ticket that a removal left behind (spec
// section 7.2: istari doctor finds them). A worktree that retention keeps
// (spec section 12) is no orphan.
func (w *Workspaces) Orphans(ctx context.Context, all []core.Ticket) ([]Workspace, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.orphans(ctx, all)
}

func (w *Workspaces) orphans(ctx context.Context, all []core.Ticket) ([]Workspace, error) {
	state := map[string]core.TicketState{}
	for _, tk := range all {
		state[tk.Ref] = tk.State
	}
	list, err := w.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []Workspace
	recorded := map[string]bool{}
	for _, ws := range list {
		if ws.State == WorkspaceRemoved {
			continue
		}
		recorded[ws.Dir] = true
		st, known := state[ws.Ticket]
		if known && st != core.TicketDone && st != core.TicketCanceled {
			continue
		}
		if known {
			// A finished ticket's worktree that retention keeps is no orphan.
			retained, err := w.retained(ctx, ws.Ticket)
			if err != nil {
				return nil, err
			}
			if retained {
				continue
			}
		}
		out = append(out, ws)
	}
	// Directories istari has no record of, e.g. after its database was lost.
	// No record keeps their kept state, so it is checked here: a prune would
	// keep one with unsaved work again.
	dirs, err := filepath.Glob(filepath.Join(w.opts.DataDir, "workspaces", "*", "*", "*"))
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if recorded[dir] || recorded[strings.TrimSuffix(dir, redSuffix)] || !isWorktree(ctx, dir) {
			continue
		}
		o := Workspace{Dir: dir, State: WorkspaceActive, Reason: "no record"}
		if reason, err := w.unsaved(ctx, dir, "HEAD"); err == nil && reason != "" {
			o.State, o.Reason = WorkspaceKept, reason
		}
		out = append(out, o)
	}
	return out, nil
}

// Prune removes the orphans and returns the ones it removed and the ones it
// kept: an orphan that holds unsaved work is kept, as at any removal, with
// the reason (spec section 7.2).
func (w *Workspaces) Prune(ctx context.Context, all []core.Ticket) ([]Workspace, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	orphans, err := w.orphans(ctx, all)
	if err != nil {
		return nil, err
	}
	var out []Workspace
	var errs []error
	for _, o := range orphans {
		var ws Workspace
		var err error
		if o.Ticket == "" {
			ws, err = w.removeUnrecorded(ctx, o)
		} else {
			ws, err = w.remove(ctx, o.Ticket, true)
		}
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", o.Ticket, err))
		case ws.State == WorkspaceRemoved, ws.State == WorkspaceKept:
			out = append(out, ws)
		}
	}
	return out, errors.Join(errs...)
}

// removeUnrecorded removes a worktree directory istari has no record of,
// unless it holds unsaved work, and its checkouts of the other repositories
// of its project. Its clone is the one git names for it.
func (w *Workspaces) removeUnrecorded(ctx context.Context, o Workspace) (Workspace, error) {
	reason, err := w.unsaved(ctx, o.Dir, "HEAD")
	if err != nil || reason != "" {
		o.State, o.Reason = WorkspaceKept, reason
		return o, err
	}
	clone, err := gitOut(ctx, o.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return o, err
	}
	if _, err := gitOut(ctx, clone, "worktree", "remove", o.Dir); err != nil {
		return o, err
	}
	if err := w.removeSiblings(ctx, o); err != nil {
		return o, err
	}
	o.State = WorkspaceRemoved
	return o, nil
}

// split tells whether the ticket was split into children (T5) since it was
// last started.
func (w *Workspaces) split(ctx context.Context, ref string) (bool, error) {
	events, err := w.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: core.EventTicketTransitioned}, 0)
	if err != nil {
		return false, err
	}
	split := false
	for _, e := range events {
		var p struct {
			Trigger string `json:"trigger"`
		}
		if json.Unmarshal(e.Payload, &p) == nil {
			switch p.Trigger {
			case "split":
				split = true
			case "start":
				split = false
			}
		}
	}
	return split, nil
}

// Scratch returns a detached checkout of the main branch of the ticket's
// repository in dir, for a role that works before the ticket has a worktree:
// the refiner reads the main branch (spec section 7.2). remove deletes it.
func (w *Workspaces) Scratch(ctx context.Context, ticket, dir string) (remove func(), err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return nil, err
	}
	clone, err := w.clone(ctx, ref.Repo)
	if err != nil {
		return nil, err
	}
	main, err := mainBranch(ctx, clone)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if _, err := gitOut(ctx, clone, "worktree", "add", "--detach", dir, "origin/"+main); err != nil {
		return nil, err
	}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		bg := context.WithoutCancel(ctx)
		// A scratch checkout of main holds nothing to lose: what is left of
		// it is only logged.
		_, removeErr := gitOut(bg, clone, "worktree", "remove", "--force", dir)
		removeAllErr := os.RemoveAll(dir)
		_, pruneErr := gitOut(bg, clone, "worktree", "prune")
		if err := errors.Join(removeErr, removeAllErr, pruneErr); err != nil {
			log.Printf("istari: scratch %s: remove: %v", dir, err)
		}
	}, nil
}

// Sibling is a checkout of the main branch of another repository of the
// ticket's project, which the agent reads and does not write (spec section
// 7.2).
type Sibling struct {
	Repo string // owner/repo
	Dir  string
}

// Siblings returns a checkout of the main branch of each other repository of
// the ticket's project, fetched just now, in <ticket>.repos/<owner>/<repo>
// next to the ticket's worktree. A ticket without a worktree has none.
func (w *Workspaces) Siblings(ctx context.Context, ticket string) ([]Sibling, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ws, err := w.get(ctx, ticket)
	if err != nil || ws.State != WorkspaceActive {
		return nil, err
	}
	var out []Sibling
	for _, repo := range w.opts.Projects[ws.Project] {
		if strings.EqualFold(repo, ws.Repo) {
			continue
		}
		dir := filepath.Join(siblingsDir(ws), filepath.FromSlash(repo))
		if err := w.siblingCheckout(ctx, repo, dir); err != nil {
			return nil, fmt.Errorf("checkout of %s: %w", repo, err)
		}
		out = append(out, Sibling{Repo: repo, Dir: dir})
	}
	return out, nil
}

// siblingCheckout makes dir a detached checkout of the main branch of
// repo, as istari's clone has it after a fetch, with no local changes and
// no untracked or ignored files: it holds nothing to lose.
func (w *Workspaces) siblingCheckout(ctx context.Context, repo, dir string) error {
	clone, err := w.clone(ctx, repo)
	if err != nil {
		return err
	}
	main, err := mainBranch(ctx, clone)
	if err != nil {
		return err
	}
	if isWorktree(ctx, dir) {
		if _, err := gitOut(ctx, dir, "checkout", "-q", "--detach", "--force", "origin/"+main); err != nil {
			return err
		}
		_, err = gitOut(ctx, dir, "clean", "-q", "-fdx")
		return err
	}
	// Whatever is left of a broken one holds nothing to lose; if it cannot
	// be cleared, worktree add below fails and says why.
	os.RemoveAll(dir)                       //nolint:errcheck // as said above: worktree add fails and says why
	gitOut(ctx, clone, "worktree", "prune") //nolint:errcheck // as said above: worktree add fails and says why
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	_, err = gitOut(ctx, clone, "worktree", "add", "--detach", dir, "origin/"+main)
	return err
}

// removeSiblings deletes the ticket's checkouts of the other repositories of
// its project, and their records in istari's clones of these repositories.
func (w *Workspaces) removeSiblings(ctx context.Context, ws Workspace) error {
	root := siblingsDir(ws)
	dirs, err := filepath.Glob(filepath.Join(root, "*", "*"))
	if err != nil {
		return err
	}
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	for _, dir := range dirs {
		repo, err := filepath.Rel(root, dir)
		if err != nil {
			return err
		}
		clone := w.clonePath(filepath.ToSlash(repo))
		if _, err := os.Stat(clone); err != nil {
			continue // no clone, no record of the checkout
		}
		if _, err := gitOut(ctx, clone, "worktree", "prune"); err != nil {
			return err
		}
	}
	return nil
}

// siblingsDir holds the ticket's checkouts of the other repositories of its
// project, next to its worktree.
func siblingsDir(ws Workspace) string { return ws.Dir + siblingsSuffix }

const siblingsSuffix = ".repos"

// redDir is the ticket's worktree for verify_red: one per ticket, at a fixed
// path next to its own, so the test caches of the toolchain, keyed by the
// path, stay warm between checkpoints (spec section 7.7).
func redDir(ws Workspace) string { return ws.Dir + redSuffix }

const redSuffix = ".red"

// redCheckout returns the ticket's verify_red worktree at commit, with no
// untracked or ignored files: what one checkpoint left there is gone at the
// next. It is made at its first use and removed with the ticket's worktree.
func (w *Workspaces) redCheckout(ctx context.Context, ws Workspace, commit string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	dir := redDir(ws)
	if !isWorktree(ctx, dir) {
		clone := w.clonePath(ws.Repo)
		// Whatever is left of a broken one only holds previous code; if it
		// cannot be cleared, worktree add below fails and says why.
		os.RemoveAll(dir)                       //nolint:errcheck // as said above: worktree add fails and says why
		gitOut(ctx, clone, "worktree", "prune") //nolint:errcheck // as said above: worktree add fails and says why
		_, err := gitOut(ctx, clone, "worktree", "add", "--detach", dir, commit)
		return dir, err
	}
	if _, err := gitOut(ctx, dir, "checkout", "-q", "--detach", "--force", commit); err != nil {
		return "", err
	}
	_, err := gitOut(ctx, dir, "clean", "-q", "-fdx")
	return dir, err
}

// PushTarget returns the repository's URL and istari's private repository
// that pushes are made from, out of the agent's reach.
func (w *Workspaces) PushTarget(repo string) (url, private string) {
	return w.remote(repo), filepath.Join(w.opts.DataDir, "push", repo+".git")
}

// ForgetRemoteBranches removes from istari's clone of repo the
// remote-tracking refs of branches that the remote no longer has. Without a
// clone there is nothing to remove.
func (w *Workspaces) ForgetRemoteBranches(ctx context.Context, repo string, branches []string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	clone := w.clonePath(repo)
	if _, err := os.Stat(clone); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, b := range branches {
		if _, err := gitOut(ctx, clone, "update-ref", "-d", "refs/remotes/origin/"+b); err != nil {
			return err
		}
	}
	return nil
}

// MainHas tells what the repository's main branch, as last fetched, has at
// path: "blob" for a file, "tree" for a directory, "" for nothing.
func (w *Workspaces) MainHas(ctx context.Context, repo, path string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	clone := w.clonePath(repo)
	main, err := mainBranch(ctx, clone)
	if err != nil {
		return "", err
	}
	kind, err := gitOut(ctx, clone, "cat-file", "-t", "origin/"+main+":"+strings.TrimSuffix(path, "/"))
	if err != nil {
		return "", nil
	}
	return kind, nil
}

// MainFile reads a file of the repository's main branch, as last fetched;
// a missing file is an error wrapping fs.ErrNotExist.
func (w *Workspaces) MainFile(ctx context.Context, repo, path string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	clone := w.clonePath(repo)
	main, err := mainBranch(ctx, clone)
	if err != nil {
		return nil, err
	}
	rev := "origin/" + main + ":" + path
	if !hasRef(ctx, clone, rev) {
		return nil, fmt.Errorf("%s: %w", rev, fs.ErrNotExist)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", clone, "show", rev).Output()
	if err != nil {
		return nil, fmt.Errorf("git show %s: %w", rev, err)
	}
	return out, nil
}

// Get returns the ticket's workspace record; a ticket without one gets a zero
// Workspace.
func (w *Workspaces) Get(ctx context.Context, ref string) (Workspace, error) {
	return w.get(ctx, ref)
}

// get returns the ticket's workspace record, or a zero one.
func (w *Workspaces) get(ctx context.Context, ref string) (Workspace, error) {
	rec, err := w.store.Get(ctx, workspaceKind, ref)
	if errors.Is(err, store.ErrNotFound) {
		return Workspace{}, nil
	}
	if err != nil {
		return Workspace{}, err
	}
	var ws Workspace
	if err := json.Unmarshal(rec.Data, &ws); err != nil {
		return Workspace{}, fmt.Errorf("workspace %s: %w", ref, err)
	}
	ws.version = rec.Version
	return ws, nil
}

func (w *Workspaces) commit(ctx context.Context, ws *Workspace, typ string, payload map[string]any) error {
	ws.Updated = w.opts.Clock().UTC()
	data, _ := json.Marshal(ws)
	raw, _ := json.Marshal(payload)
	_, err := w.store.Append(ctx, store.Event{Type: typ, At: ws.Updated, Actor: "system", Project: ws.Project, Ticket: ws.Ticket, Payload: raw},
		store.Change{Kind: workspaceKind, ID: ws.Ticket, Data: data, IfVersion: ws.version})
	if err == nil {
		ws.version++
	}
	return err
}

// remoteBranches fetches the remote's branches as origin/*, so a fetch never
// moves a ticket's local branch.
const remoteBranches = "+refs/heads/*:refs/remotes/origin/*"

func (w *Workspaces) clonePath(repo string) string {
	return filepath.Join(w.opts.DataDir, "repos", repo+".git")
}

// clone returns istari's clone of repo, fetched from its remote just now. A
// clone whose setup was cut short is set up again.
func (w *Workspaces) clone(ctx context.Context, repo string) (string, error) {
	dir := w.clonePath(repo)
	if _, err := gitOut(ctx, dir, "remote", "get-url", "origin"); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		if _, err := gitOut(ctx, dir, "init", "-q", "--bare"); err != nil {
			return "", err
		}
		// The ticket hooks use per-worktree config; with it, core.bare must
		// live in the clone's own worktree config, or every worktree would be
		// taken for bare too.
		for _, args := range [][]string{
			{"config", "extensions.worktreeConfig", "true"},
			{"config", "--worktree", "core.bare", "true"},
			{"config", "--unset-all", "core.bare"},
			{"remote", "add", "origin", w.remote(repo)},
		} {
			if _, err := gitOut(ctx, dir, args...); err != nil && args[1] != "--unset-all" {
				return "", err
			}
		}
	}
	if err := w.fetch(ctx, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// fetch fetches the remote's branches into the clone of dir, the clone or
// one of its worktrees. Two git fetches of one clone at once fail to lock
// the refs they both update, so a caller that finds a fetch of the clone
// running waits for it and takes its result instead of fetching again.
func (w *Workspaces) fetch(ctx context.Context, dir string) error {
	key, err := gitOut(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(key); err == nil {
		key = real
	}
	fe := &w.fetches
	fe.mu.Lock()
	if f, ok := fe.running[key]; ok {
		fe.mu.Unlock()
		select {
		case <-f.done:
			return f.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f := &fetch{done: make(chan struct{})}
	fe.running[key] = f
	fe.mu.Unlock()
	_, f.err = gitOut(ctx, dir, "fetch", "-q", "origin", remoteBranches)
	fe.mu.Lock()
	delete(fe.running, key)
	fe.mu.Unlock()
	close(f.done)
	return f.err
}

func (w *Workspaces) remote(repo string) string {
	if w.opts.Remote != nil {
		return w.opts.Remote(repo)
	}
	server := w.opts.Server
	if server == "" {
		server = "https://github.com"
	}
	return strings.TrimSuffix(server, "/") + "/" + repo + ".git"
}

// mainBranch returns the remote's default branch.
func mainBranch(ctx context.Context, clone string) (string, error) {
	out, err := gitOut(ctx, clone, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			name, _, _ := strings.Cut(rest, "\t")
			return name, nil
		}
	}
	return "", fmt.Errorf("the remote of %s names no default branch", clone)
}

// remoteBranch returns the ticket's branch on the remote, istari/<key>/*, or "".
func remoteBranch(ctx context.Context, clone string, ref tickets.Ref) (string, error) {
	prefix := "refs/remotes/origin/" + BranchPrefix + strconv.Itoa(ref.Number) + "/"
	out, err := gitOut(ctx, clone, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil || out == "" {
		return "", err
	}
	first, _, _ := strings.Cut(out, "\n")
	return strings.TrimPrefix(first, "refs/remotes/origin/"), nil
}

func isAncestor(ctx context.Context, dir, a, b string) bool {
	_, err := gitOut(ctx, dir, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func hasRef(ctx context.Context, dir, ref string) bool {
	_, err := gitOut(ctx, dir, "rev-parse", "--verify", "-q", ref)
	return err == nil
}

func isWorktree(ctx context.Context, dir string) bool {
	if _, err := os.Stat(dir); err != nil {
		return false
	}
	_, err := gitOut(ctx, dir, "rev-parse", "--is-inside-work-tree")
	return err == nil
}

func repoName(repo string) string {
	_, name, _ := strings.Cut(repo, "/")
	return name
}

// MergeMain brings the configured target for direct delivery, or the remote
// default branch for PR delivery, into the ticket's
// worktree (spec section 4.6, resuming: step 2). It returns the files in
// conflict, left with their markers for the worker: resolving them is its
// first step. A fetch that fails twice is an error, and the worktree is left
// as it was.
func (w *Workspaces) MergeMain(ctx context.Context, ticket string) (conflicts []string, err error) {
	ws, err := w.get(ctx, ticket)
	if err != nil {
		return nil, err
	}
	if ws.State != WorkspaceActive || !isWorktree(ctx, ws.Dir) {
		return nil, fmt.Errorf("merge main: %s has no worktree", ticket)
	}
	// A failed fetch is tried once more before the merge is given up.
	clone, err := w.clone(ctx, ws.Repo)
	if err != nil {
		clone, err = w.clone(ctx, ws.Repo)
	}
	if err != nil {
		return nil, err
	}
	main, err := w.integrationBranch(ctx, ticket, clone)
	if err != nil {
		return nil, err
	}
	upstream := "refs/remotes/origin/" + main
	// The merge is istari's own commit, whatever identity the machine has.
	_, merr := gitOut(ctx, ws.Dir, "-c", "user.name=istari", "-c", "user.email=istari@localhost",
		"merge", "--no-edit", "-m", "Merge "+main+" into "+ws.Branch, upstream)
	if merr == nil {
		return nil, nil
	}
	// The merge stopped: on conflicts, or on an earlier merge whose
	// conflicts are not resolved yet. Otherwise it did not start, e.g.
	// uncommitted changes it would overwrite.
	unmerged, err := gitOut(ctx, ws.Dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	if unmerged == "" {
		return nil, fmt.Errorf("merge main into %s: %w", ws.Branch, merr)
	}
	return strings.Split(unmerged, "\n"), nil
}

// OnBranch refuses a worktree that is not on the ticket's branch (spec
// section 7.7, state check).
func OnBranch(ctx context.Context, ws Workspace, dir string) error {
	current, err := gitOut(ctx, dir, "branch", "--show-current")
	if err != nil {
		return err
	}
	if current != ws.Branch {
		return fmt.Errorf("the worktree is on %q, not on the ticket's branch %s: check it out again (git switch %s)", current, ws.Branch, ws.Branch)
	}
	return nil
}

// BasedOnMain tells whether the worktree's HEAD contains the main branch as
// the remote has it now (spec section 7.7, state check).
func (w *Workspaces) BasedOnMain(ctx context.Context, ws Workspace, dir string) (bool, string, error) {
	clone, err := w.clone(ctx, ws.Repo)
	if err != nil {
		return false, "", err
	}
	main, err := w.integrationBranch(ctx, ws.Ticket, clone)
	if err != nil {
		return false, "", err
	}
	return isAncestor(ctx, dir, "refs/remotes/origin/"+main, "HEAD"), main, nil
}

func (w *Workspaces) integrationBranch(ctx context.Context, ticket, clone string) (string, error) {
	tk, err := core.NewTickets(w.store, core.TicketOptions{}).Get(ctx, ticket)
	if err != nil {
		if missing, ok := errors.AsType[*core.Error](err); !ok || missing.Code != core.CodeNotFound {
			return "", err
		}
	}
	if tk.Delivery.Mode == "direct" {
		return tk.Delivery.TargetBranch, nil
	}
	return mainBranch(ctx, clone)
}
