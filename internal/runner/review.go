package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
	"github.com/sbraznikov/istari/skill"
)

// Finding is one finding of the reviewer's report (spec section 7.6): an
// axis, a place in the diff, a kind, and a quote from the ticket, the
// document or the standard it rests on.
type Finding = journal.Finding

// ReviewResult is the reviewer's structured report: one summary line per
// axis and the findings.
type ReviewResult struct {
	Standards string    `yaml:"standards" json:"standards"`
	Spec      string    `yaml:"spec" json:"spec"`
	Findings  []Finding `yaml:"findings" json:"findings"`
}

// ParseReviewResult reads and validates a report against its schema.
func ParseReviewResult(data []byte) (ReviewResult, error) {
	var r ReviewResult
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return ReviewResult{}, yamlError("review", data, err)
	}
	bad := func(format string, args ...any) error { return fmt.Errorf("review: "+format, args...) }
	if strings.TrimSpace(r.Standards) == "" || strings.TrimSpace(r.Spec) == "" {
		return ReviewResult{}, bad("one line per axis is needed: standards and spec, the number of findings and the most serious one")
	}
	for i, f := range r.Findings {
		kinds, ok := FindingKinds[f.Axis]
		switch {
		case !ok:
			return ReviewResult{}, bad("finding %d: axis %q is not standards or spec", i+1, f.Axis)
		case !slices.Contains(kinds, f.Kind):
			return ReviewResult{}, bad("finding %d: kind %q is not one of the %s axis: %s", i+1, f.Kind, f.Axis, strings.Join(kinds, ", "))
		case f.File == "" || f.Line < 1:
			return ReviewResult{}, bad("finding %d: a file and a line of the diff are needed", i+1)
		case f.Source == "" || strings.TrimSpace(f.Quote) == "":
			return ReviewResult{}, bad("finding %d: a source (ticket, instructions or the standard's path) and a quote from it are needed", i+1)
		case strings.TrimSpace(f.Text) == "":
			return ReviewResult{}, bad("finding %d: the text of the finding is needed", i+1)
		}
	}
	return r, nil
}

// FindingKinds are the kinds of findings of each axis (spec section 7.6,
// verdict table): on Spec a requirement not met, met partially or wrongly,
// or behaviour the ticket did not ask for; on Standards a documented
// standard violated, or a code smell of the baseline.
var FindingKinds = map[string][]string{
	AxisSpec:      {"missing", "partial", "wrong", "extra"},
	AxisStandards: {KindStandard, KindSmell},
}

// DroppedFinding is a finding code did not accept, and why.
type DroppedFinding struct {
	Finding Finding
	Reason  string
}

// ReviewCheck is a report as code checked it.
type ReviewCheck struct {
	Candidate *journal.CandidateEntry
	Head      string
	Result    ReviewResult
	Accepted  []Finding
	Dropped   []DroppedFinding
}

// Reviews checks and records the reviewer's reports; code, not the reviewer,
// decides which findings stand (spec section 7.7).
type Reviews struct {
	ws      *Workspaces
	journal *journal.Journal
}

// NewReviews returns the report checker.
func NewReviews(ws *Workspaces, j *journal.Journal) *Reviews {
	return &Reviews{ws: ws, journal: j}
}

// Check verifies each finding of a report against the run's diff and the
// sources it quotes; ticket is the ticket's text.
func (r *Reviews) Check(ctx context.Context, run Run, res ReviewResult, ticket string) (ReviewCheck, error) {
	return r.check(ctx, run, res, ticket, nil)
}

// CheckCandidate checks the recorded direct candidate, without a pull request.
func (r *Reviews) CheckCandidate(ctx context.Context, run Run, res ReviewResult, ticket string, candidate *journal.CandidateEntry) (ReviewCheck, error) {
	identity, err := r.DirectIdentity(ctx, run.Ticket, run.Task)
	if err != nil {
		return ReviewCheck{}, err
	}
	if run.ReviewInput == nil || *run.ReviewInput != identity || identity != (journal.CandidateIdentity{Base: candidate.Base, Candidate: candidate.Candidate, Round: candidate.Round}) {
		return ReviewCheck{}, fmt.Errorf("review: candidate identity changed or is missing; start a review of the current candidate")
	}
	return r.check(ctx, run, res, ticket, candidate)
}

// ErrReviewCandidateChanged reports a missing candidate or a different round.
var ErrReviewCandidateChanged = errors.New("review: candidate changed")

// DirectIdentity returns the current candidate identity for the review task.
// The candidate must belong to the current implement dependency (spec 7.7).
func (r *Reviews) DirectIdentity(ctx context.Context, ticket, task string) (journal.CandidateIdentity, error) {
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return journal.CandidateIdentity{}, err
	}
	entries, err := r.journal.Stored(ctx, ref)
	if err != nil {
		return journal.CandidateIdentity{}, err
	}
	candidate := journal.Summarize(entries).Candidate
	if candidate == nil || candidate.Mode != "direct" || candidate.Base == "" || candidate.Candidate == "" || candidate.Round == "" {
		return journal.CandidateIdentity{}, fmt.Errorf("submit a direct candidate before review: %w", ErrReviewCandidateChanged)
	}
	tasks := core.NewTasks(r.ws.store, core.TaskOptions{})
	pending, seen := []string{task}, map[string]bool{}
	for len(pending) > 0 {
		id := pending[0]
		pending = pending[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		t, err := tasks.Get(ctx, id)
		if err != nil {
			return journal.CandidateIdentity{}, err
		}
		if t.Ticket != ticket {
			return journal.CandidateIdentity{}, fmt.Errorf("dependency belongs to another ticket; start a review of the current candidate: %w", ErrReviewCandidateChanged)
		}
		if t.Role == "implementer" {
			if id != candidate.Round || t.State != core.TaskCompleted {
				return journal.CandidateIdentity{}, fmt.Errorf("submit a candidate for the current implement task before review: %w", ErrReviewCandidateChanged)
			}
			return journal.CandidateIdentity{Base: candidate.Base, Candidate: candidate.Candidate, Round: candidate.Round}, nil
		}
		pending = append(pending, t.Needs...)
	}
	return journal.CandidateIdentity{}, fmt.Errorf("candidate belongs to a different round; start a review of the current candidate: %w", ErrReviewCandidateChanged)
}

func (r *Reviews) check(ctx context.Context, run Run, res ReviewResult, ticket string, candidate *journal.CandidateEntry) (ReviewCheck, error) {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return ReviewCheck{}, err
	}
	var diff reviewDiff
	if candidate != nil {
		diff, err = diffBetween(ctx, run.Dir, candidate.Base, candidate.Candidate)
	} else {
		diff, err = r.ws.reviewDiff(ctx, run.Ticket, run.Dir)
	}
	if err != nil {
		return ReviewCheck{}, err
	}
	src := sources{ticket: ticket, base: "the main branch"}
	mainFile := func(path string) ([]byte, error) { return r.ws.MainFile(ctx, ref.Repo, path) }
	if candidate != nil {
		src.base = "the recorded base"
		mainFile = func(path string) ([]byte, error) { return fileAt(ctx, run.Dir, candidate.Base, path) }
		src.standards, err = standardsAt(ctx, run.Dir, candidate.Base)
	} else {
		src.standards, err = r.ws.mainStandards(ctx, ref.Repo)
	}
	if err != nil {
		return ReviewCheck{}, err
	}
	if src.instructions, err = skill.Instruction("reviewer", mainFile); err != nil {
		return ReviewCheck{}, err
	}
	head := ""
	if candidate != nil {
		head = candidate.Candidate
	} else {
		head, err = gitOut(ctx, run.Dir, "rev-parse", "HEAD")
		if err != nil {
			return ReviewCheck{}, err
		}
	}
	out := ReviewCheck{Head: head, Result: res, Candidate: candidate}
	for _, f := range res.Findings {
		reason := ""
		if !diff.has(f.File, f.Line) {
			reason = fmt.Sprintf("%s:%d is not in the diff", f.File, f.Line)
		} else if reason, err = src.check(f, mainFile); err != nil {
			return ReviewCheck{}, err
		}
		if reason != "" {
			out.Dropped = append(out.Dropped, DroppedFinding{f, reason})
			continue
		}
		out.Accepted = append(out.Accepted, f)
	}
	return out, nil
}

// sources are the permitted quotes at the review base (spec 7.6 and 7.7):
// the ticket or repository files for Spec, standards files for a standard,
// and the reviewer's baseline instructions for a smell.
type sources struct {
	base                 string
	ticket, instructions string
	standards            []string
}

// check tells why a finding's quote is not verbatim in a source its axis and
// kind allow, or "". Runs of white space count as one space, as Markdown
// wraps lines.
func (s sources) check(f Finding, mainFile skill.ReadFile) (string, error) {
	var text, name string
	switch {
	case f.Axis == AxisSpec && f.Source == SourceTicket:
		text, name = s.ticket, "the ticket"
	case f.Axis == AxisSpec:
		if f.Source == SourceInstructions {
			return "a spec finding quotes the ticket or a repository file, not " + f.Source, nil
		}
		data, err := mainFile(f.Source)
		if errors.Is(err, fs.ErrNotExist) {
			return f.Source + " is not a file on " + s.base, nil
		}
		if err != nil {
			return "", err
		}
		text, name = string(data), f.Source
	case f.Kind == KindSmell:
		if f.Source != SourceInstructions {
			return "a smell finding quotes the baseline of code smells (source " + SourceInstructions + "), not " + f.Source, nil
		}
		if !isBaselineSmell(f.Quote) {
			return "the quote is not a code smell of the baseline: it starts with the smell's name", nil
		}
		text, name = s.instructions, "the reviewer's instructions"
	default: // a documented standard
		if f.Source == SourceTicket || f.Source == SourceInstructions {
			return "a standard finding quotes a standards file, not " + f.Source, nil
		}
		if !slices.Contains(s.standards, f.Source) {
			return f.Source + " is not a standards file on " + s.base, nil
		}
		data, err := mainFile(f.Source)
		if err != nil {
			return "", err
		}
		text, name = string(data), f.Source
	}
	if !strings.Contains(squeeze(text), squeeze(f.Quote)) {
		return "the quote is not in " + name, nil
	}
	return "", nil
}

// baselineSmells are the code smells every review checks (spec section 7.6).
var baselineSmells = []string{"mysterious name", "duplicated code", "feature envy", "data clumps", "primitive obsession", "repeated switches",
	"shotgun surgery", "divergent change", "speculative generality", "message chains", "middle man", "refused bequest"}

// isBaselineSmell tells whether a quote is one of the baseline's smells: it
// starts with the smell's name.
func isBaselineSmell(quote string) bool {
	q := strings.ToLower(squeeze(quote))
	return slices.ContainsFunc(baselineSmells, func(name string) bool { return strings.HasPrefix(q, name) })
}

// The axes, the kinds the verdict table names and the sources of quotes
// that are not a file's path (spec section 7.6).
const (
	AxisStandards = "standards"
	AxisSpec      = "spec"
	KindStandard  = "standard"
	KindSmell     = "smell"
	// SourceTicket is the ticket's text.
	SourceTicket = "ticket"
	// SourceInstructions is the reviewer's instructions, where the baseline
	// of code smells is.
	SourceInstructions = "instructions"
	// The verdicts a review entry records.
	VerdictPassed           = "passed"
	VerdictChangesRequested = "changes_requested"
)

// squeeze turns every run of white space into one space.
func squeeze(s string) string { return strings.Join(strings.Fields(s), " ") }

// Record writes a checked report into the ticket's journal, with the
// findings code dropped and why.
func (r *Reviews) Record(ctx context.Context, run Run, c ReviewCheck) error {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return err
	}
	if c.Candidate != nil {
		identity, err := r.DirectIdentity(ctx, run.Ticket, run.Task)
		if err != nil {
			return err
		}
		if run.ReviewInput == nil || *run.ReviewInput != identity || c.Candidate.Base != identity.Base || c.Candidate.Candidate != identity.Candidate || c.Candidate.Round != identity.Round {
			return fmt.Errorf("review: candidate changed during validation; start a review of the current candidate")
		}
	}
	verdict := VerdictPassed
	if len(c.Accepted) > 0 {
		verdict = VerdictChangesRequested
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	e := journal.ReviewEntry{ID: fmt.Sprintf("%s/%x", run.ID, sha256.Sum256(data)), Verdict: verdict, Task: run.Task, Head: c.Head, Standards: c.Result.Standards, Spec: c.Result.Spec}
	if c.Candidate != nil {
		e.Base, e.Candidate, e.Round = c.Candidate.Base, c.Candidate.Candidate, c.Candidate.Round
	}
	for i, f := range c.Accepted {
		e.Findings = append(e.Findings, f.String())
		e.Accepted = append(e.Accepted, journal.ReviewFinding{ID: e.ID + "/finding:" + strconv.Itoa(i+1), Finding: f})
	}
	for _, d := range c.Dropped {
		e.Dropped = append(e.Dropped, d.Finding.String()+" — dropped: "+d.Reason)
		e.Discarded = append(e.Discarded, journal.DiscardedFinding{Finding: d.Finding, Reason: d.Reason})
	}
	return r.journal.Append(ctx, ref, journal.Entry{Kind: journal.Review, Actor: run.Agent(), Review: &e})
}

// Published is the review istari publishes on the pull request: the
// accepted findings under their axis, the two apart (spec section 7.6).
func (c ReviewCheck) Published() vcs.Review {
	review := vcs.Review{Standards: vcs.Axis{Summary: c.Result.Standards}, Spec: vcs.Axis{Summary: c.Result.Spec}}
	for _, f := range c.Accepted {
		if f.Axis == AxisStandards {
			review.Standards.Findings = append(review.Standards.Findings, f.String())
		} else {
			review.Spec.Findings = append(review.Spec.Findings, f.String())
		}
	}
	return review
}

// reviewDiff is the diff of a ticket's branch against its merge base with
// the main branch: for each file, the line ranges of the new version that
// the diff shows, context included, as GitHub shows it.
type reviewDiff struct {
	main  string // the main branch's name
	base  string
	files map[string][][2]int
	order []string // the changed files, in the diff's order
}

func (d reviewDiff) has(file string, line int) bool {
	for _, h := range d.files[file] {
		if line >= h[0] && line <= h[1] {
			return true
		}
	}
	return false
}

// reviewDiff computes the diff of a ticket's worktree dir against the merge
// base of its HEAD and the main branch as last fetched.
func (w *Workspaces) reviewDiff(ctx context.Context, ticket, dir string) (reviewDiff, error) {
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return reviewDiff{}, err
	}
	main, err := mainBranch(ctx, w.clonePath(ref.Repo))
	if err != nil {
		return reviewDiff{}, err
	}
	base, err := gitOut(ctx, dir, "merge-base", "HEAD", "refs/remotes/origin/"+main)
	if err != nil {
		return reviewDiff{}, err
	}
	d, err := diffBetween(ctx, dir, base, "HEAD")
	d.main = main
	return d, err
}

func diffBetween(ctx context.Context, dir, base, candidate string) (reviewDiff, error) {
	out, err := gitOut(ctx, dir, "diff", "--no-color", "--no-ext-diff", base, candidate, "--")
	if err != nil {
		return reviewDiff{}, err
	}
	d := reviewDiff{base: base, files: map[string][][2]int{}}
	var file string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "+++ "):
			file, _, _ = strings.Cut(strings.TrimPrefix(line, "+++ "), "\t")
			if strings.HasPrefix(file, "\"") {
				file, err = strconv.Unquote(file)
				if err != nil {
					return reviewDiff{}, fmt.Errorf("review: decode diff path: %w", err)
				}
			}
			file = strings.TrimPrefix(file, "b/")
			if file == "/dev/null" {
				file = ""
			} else {
				d.order = append(d.order, file)
			}
		case strings.HasPrefix(line, "@@ ") && file != "":
			// @@ -a,b +c,d @@: the new version's lines c … c+d-1.
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			start, count := hunkRange(strings.TrimPrefix(fields[2], "+"))
			if count > 0 {
				d.files[file] = append(d.files[file], [2]int{start, start + count - 1})
			}
		}
	}
	return d, nil
}

// ReviewInput is what code prepares for the reviewer (spec section 7.7):
// the base of the diff, the changed files and those of them outside the
// plan's change zone, the standards sources and the checks on the main
// branch: what the tooling already enforces (spec section 7.6).
type ReviewInput struct {
	Candidate   string
	Round       string
	Base        string
	Files       []string
	OutsideZone []string
	Standards   []string
	Checks      []pipeline.Check
	// Resolution marks the review of a conflict round: Base is the head the
	// previous review saw, and Files are the files changed since then,
	// without those that came from main unchanged. The review covers only
	// the conflict resolution (spec 4.9).
	Resolution bool
}

// standardsFiles are the files about how to write code that the Standards
// axis reads (spec section 7.6), besides the ADRs under adr/ or docs/adr/.
var standardsFiles = []string{"CODING_STANDARDS.md", "CONTRIBUTING.md", "GLOSSARY.md", "AGENTS.md"}

// ReviewInput prepares the review of a ticket's worktree dir; zone is the
// plan's change zone ("path (new)" for a file the change creates). reviewed
// is the head the previous review saw in a conflict round, "" otherwise: the
// review then covers the ticket's files changed since that head, not what
// came from the main branch.
func (w *Workspaces) ReviewInput(ctx context.Context, ticket, dir string, zone []string, reviewed string) (ReviewInput, error) {
	return w.reviewInput(ctx, ticket, dir, zone, reviewed, nil)
}

func (w *Workspaces) reviewInput(ctx context.Context, ticket, dir string, zone []string, reviewed string, identity *journal.CandidateIdentity) (ReviewInput, error) {
	var d reviewDiff
	var err error
	if identity != nil {
		d, err = diffBetween(ctx, dir, identity.Base, identity.Candidate)
		reviewed = "" // Direct review always covers the complete candidate (spec 7.6).
	} else {
		d, err = w.reviewDiff(ctx, ticket, dir)
	}
	if err != nil {
		return ReviewInput{}, err
	}
	in := ReviewInput{Base: d.base, Files: d.order}
	if identity != nil {
		in.Candidate, in.Round = identity.Candidate, identity.Round
		// NUL records keep exact paths. Status precedes the first path so
		// gitOut's whitespace trim cannot remove a leading space in it.
		out, err := gitOut(ctx, dir, "diff", "--name-status", "-z", "--no-renames", identity.Base, identity.Candidate, "--")
		if err != nil {
			return ReviewInput{}, err
		}
		in.Files = nil
		records := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
		for i := 1; i < len(records); i += 2 {
			in.Files = append(in.Files, records[i])
		}
	}
	if reviewed != "" {
		out, err := gitOut(ctx, dir, "diff", "--name-only", "--no-renames", reviewed, "HEAD", "--")
		if err != nil {
			return ReviewInput{}, err
		}
		before, err := ticketFilesAt(ctx, dir, d.main, reviewed)
		if err != nil {
			return ReviewInput{}, err
		}
		in = ReviewInput{Base: reviewed, Resolution: true}
		for _, f := range strings.Fields(out) {
			// A file neither the reviewed head nor HEAD changes against main
			// came from main unchanged; one the reviewed head changed stays,
			// also when the resolution dropped the ticket's change to it.
			if slices.Contains(d.order, f) || slices.Contains(before, f) {
				in.Files = append(in.Files, f)
			}
		}
	}
	inZone := map[string]bool{}
	for _, z := range zone {
		path, _ := strings.CutSuffix(strings.TrimSpace(z), "(new)")
		inZone[strings.TrimSpace(path)] = true
	}
	for _, f := range in.Files {
		if !inZone[f] {
			in.OutsideZone = append(in.OutsideZone, f)
		}
	}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		return ReviewInput{}, err
	}
	if identity != nil {
		in.Standards, err = standardsAt(ctx, dir, identity.Base)
	} else {
		in.Standards, err = w.mainStandards(ctx, ref.Repo)
	}
	if err != nil {
		return ReviewInput{}, err
	}
	var checks pipeline.Checks
	if identity != nil {
		data, readErr := fileAt(ctx, dir, identity.Base, pipeline.Path)
		switch {
		case errors.Is(readErr, fs.ErrNotExist):
		case readErr != nil:
			err = readErr
		default:
			var p pipeline.Pipeline
			p, err = pipeline.Parse(data)
			checks = p.Checks
		}
	} else {
		checks, err = w.checks(ctx, ref.Repo)
	}
	if err != nil {
		return ReviewInput{}, err
	}
	in.Checks = checks.List
	return in, nil
}

// ticketFilesAt lists the files the ticket changed at head: the diff of head
// against its merge base with the main branch.
func ticketFilesAt(ctx context.Context, dir, main, head string) ([]string, error) {
	base, err := gitOut(ctx, dir, "merge-base", head, "refs/remotes/origin/"+main)
	if err != nil {
		return nil, err
	}
	out, err := gitOut(ctx, dir, "diff", "--name-only", "--no-renames", base, head, "--")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// mainStandards lists the standards sources on the main branch.
func (w *Workspaces) mainStandards(ctx context.Context, repo string) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	clone := w.clonePath(repo)
	main, err := mainBranch(ctx, clone)
	if err != nil {
		return nil, err
	}
	return standardsAt(ctx, clone, "origin/"+main)
}

func fileAt(ctx context.Context, dir, base, path string) ([]byte, error) {
	rev := base + ":" + path
	kind, err := gitOut(ctx, dir, "cat-file", "-t", rev)
	if err != nil || kind != "blob" {
		return nil, fmt.Errorf("%s: %w", rev, fs.ErrNotExist)
	}
	out, err := gitOut(ctx, dir, "show", rev)
	return []byte(out), err
}

func standardsAt(ctx context.Context, dir, base string) ([]string, error) {
	out, err := gitOut(ctx, dir, "ls-tree", "-r", "--name-only", base)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, path := range strings.Split(out, "\n") {
		if slices.Contains(standardsFiles, path) || strings.HasPrefix(path, "adr/") || strings.HasPrefix(path, "docs/adr/") {
			found = append(found, path)
		}
	}
	return found, nil
}

// hunkRange reads "c,d" or "c" (d = 1) of a hunk header.
func hunkRange(s string) (start, count int) {
	a, b, found := strings.Cut(s, ",")
	start, _ = strconv.Atoi(a)
	count = 1
	if found {
		count, _ = strconv.Atoi(b)
	}
	return start, count
}
