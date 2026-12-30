// Package journal keeps the ticket journal (spec section 4.6): typed entries
// stored as comments on the ticket, and the "Work state" block in the ticket
// body that code builds from them. Nothing here calls a model.
package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
)

// Kind is the type of a journal entry.
type Kind string

// The entry types of spec section 4.6.
const (
	Question   Kind = "question"
	Answer     Kind = "answer"
	Decision   Kind = "decision"
	Assumption Kind = "assumption"
	Plan       Kind = "plan"
	Seams      Kind = "seams" // the plan's seams that no human approved, without plan_gate; not an assumption
	Size       Kind = "size"  // the refiner's or the planner's change of the size; not an assumption
	Checkpoint Kind = "checkpoint"
	Review     Kind = "review"
	Transition Kind = "transition"
	Note       Kind = "note"    // something istari noticed; ID names the task it is about
	CI         Kind = "ci"      // a failed check on the pull request's head, with its output
	Comment    Kind = "comment" // a trusted member's comment on the issue while the ticket is in work
)

// FindingReply is the implementer's reply to a finding of a review: why it is
// not a flaw in this place (spec 7.6). Its name keeps clear of Reply, an
// answer to an open question.
const FindingReply Kind = "reply"

// Entry is one journal entry. Which fields it uses depends on its kind:
// question and answer use ID, Text and (answer) Link; assumption, seams and
// size use Text;
// note uses Text and ID, the task it is about; comment uses Text, a trusted
// member's comment verbatim, and Link; reply uses Text and Reply; the others
// their own part.
type Entry struct {
	Cases       *map[string]string     `json:"cases,omitempty"`
	Route       string                 `json:"route,omitempty"`
	Recipient   string                 `json:"recipient,omitempty"`
	Evidence    string                 `json:"evidence,omitempty"`
	TargetCI    *TargetCIEntry         `json:"target_ci,omitempty"`
	Approval    *ApprovalEntry         `json:"approval,omitempty"`
	Publication *PublicationEntry      `json:"publication,omitempty"`
	Delivery    *core.DeliverySettings `json:"delivery,omitempty"`
	Candidate   *CandidateEntry        `json:"candidate,omitempty"`

	Completion *CompletionRecord `json:"completion,omitempty"`
	Kind       Kind              `json:"kind"`
	At         time.Time         `json:"at"`
	Actor      string            `json:"actor"`
	ID         string            `json:"id,omitempty"`       // a question's id; its answer names it
	Text       string            `json:"text,omitempty"`     // the question, the answer verbatim, the assumption
	Link       string            `json:"link,omitempty"`     // where the answer was given
	Rejected   bool              `json:"rejected,omitempty"` // the answer rejects a spec change; Text is the reason (spec 4.3)
	Comment    int64             `json:"comment,omitempty"`  // the tracker comment the entry was posted as, not in its marker; 0 without a tracker
	Decision   *DecisionEntry    `json:"decision,omitempty"`
	Plan       *PlanEntry        `json:"plan,omitempty"`
	Checkpoint *CheckpointEntry  `json:"checkpoint,omitempty"`
	Review     *ReviewEntry      `json:"review,omitempty"`
	Reply      *ReplyEntry       `json:"reply,omitempty"`
	Transition *TransitionEntry  `json:"transition,omitempty"`
	CI         *CIEntry          `json:"ci,omitempty"`
}

// TargetCIEntry retains exact-SHA status and its original timeout deadline.
type TargetCIEntry struct {
	CandidateIdentity
	Phase    string    `json:"phase"`
	SHA      string    `json:"sha"`
	State    string    `json:"state"`
	Deadline time.Time `json:"deadline"`
	Held     bool      `json:"held,omitempty"`
	Details  *CIEntry  `json:"details,omitempty"`
}

// ApprovalEntry binds a trusted human approval to a direct candidate.
type ApprovalEntry struct {
	CandidateIdentity
	By string `json:"by"`
}

// PublicationEntry records intent and remote proof for one delivery operation.
type PublicationEntry struct {
	CandidateIdentity
	Refused    string           `json:"refused,omitempty"`
	Report     *ReviewEntry     `json:"report,omitempty"`
	Operation  string           `json:"operation"`
	Target     string           `json:"target"`
	Published  string           `json:"published,omitempty"`
	RemoteHead string           `json:"remote_head,omitempty"`
	Approval   string           `json:"approval"`
	Review     string           `json:"review"`
	Checks     *CheckpointEntry `json:"checks"`
}

// CandidateEntry identifies an immutable direct integration candidate.
type CandidateEntry struct {
	Results *CheckpointEntry `json:"results,omitempty"`

	Mode         string `json:"mode"`
	Target       string `json:"target"`
	Base         string `json:"base"`
	SourceBranch string `json:"source_branch"`
	SourceHead   string `json:"source_head"`
	Candidate    string `json:"candidate"`
	Ref          string `json:"ref"`
	Round        string `json:"round"`
}

// CIEntry is a failed check on a pull request's head (spec 4.3): the end of
// its output, or why the output could not be read.
type CIEntry struct {
	Check  string `json:"check"`         // the failed checks' names
	Commit string `json:"commit"`        // the head commit they ran on
	URL    string `json:"url,omitempty"` // the run
	Output string `json:"output,omitempty"`
	Cut    bool   `json:"cut,omitempty"`   // Output is the end of a longer log
	Error  string `json:"error,omitempty"` // why the log could not be read
	Rerun  bool   `json:"rerun,omitempty"` // the failure is of istari's rerun of the commit: it failed too
}

// DecisionEntry is a decision card and, once made, the choice (spec 4.6).
type DecisionEntry struct {
	Problem        string   `json:"problem"`
	State          string   `json:"state"`
	Options        []Option `json:"options"`
	Recommendation string   `json:"recommendation"` // which option and why
	Recommended    string   `json:"recommended"`    // the letter of the recommended option
	Status         string   `json:"status"`         // proposed, chosen or dismissed
	Chosen         string   `json:"chosen,omitempty"`
	ChosenBy       string   `json:"chosen_by,omitempty"`
	Comment        string   `json:"comment,omitempty"`
}

// Option is one option of a decision card.
type Option struct {
	Letter       string `json:"letter"`
	Gist         string `json:"gist"`
	Consequences string `json:"consequences,omitempty"`
	Size         string `json:"size,omitempty"`
	Risks        string `json:"risks,omitempty"`
	Changes      string `json:"changes,omitempty"`
}

// PlanEntry is the result of the plan stage.
type PlanEntry struct {
	Variants []string `json:"variants,omitempty"`
	Summary  string   `json:"summary"`
	Slices   []string `json:"slices,omitempty"`
	Seams    []string `json:"seams,omitempty"`
	Zone     []string `json:"zone,omitempty"`
	// SpecChange is the spec change the owner approves before the code
	// (spec 4.3).
	SpecChange string `json:"spec_change,omitempty"`
	// Split is the checked split held for spec approval. Nil means that the
	// entry has no pending split, including entries written before this field.
	Split            *tickets.Plan `json:"split,omitempty"`
	ApprovalQuestion string        `json:"approval_question,omitempty"`
	PlannerRun       string        `json:"planner_run,omitempty"`
	PlannerTask      string        `json:"planner_task,omitempty"`
	SplitDone        bool          `json:"split_done,omitempty"`

	SplitRefs map[string]string `json:"split_refs,omitempty"`
}

// PendingSplit returns the latest plan when its split awaits resolution.
// Entries without split fields have no pending split.
func PendingSplit(entries []Entry) *Entry {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == Plan {
			p := entries[i].Plan
			if p != nil && p.Split != nil && !p.SplitDone {
				return &entries[i]
			}
			return nil
		}
	}
	return nil
}

// CheckpointEntry is a meaningful step of work: what the agent says is done
// and next, and what code adds.
type CheckpointEntry struct {
	ExpectedRed    bool     `json:"expected_red,omitempty"`
	Infrastructure []string `json:"infrastructure,omitempty"` // Checks that could not run or reached their deadline.
	CheckKey       string   `json:"check_key,omitempty"`      // Digest of HEAD, content and check configuration.
	Snapshot       string   `json:"snapshot,omitempty"`       // full ID of the private recovery commit
	Content        string   `json:"content,omitempty"`        // full ID of the saved Git tree
	Reason         string   `json:"reason,omitempty"`         // why the recovery point was saved
	Sequence       int      `json:"sequence,omitempty"`       // local save order, independent of clock precision

	Done   string            `json:"done"`
	Next   string            `json:"next,omitempty"`
	Branch string            `json:"branch,omitempty"`
	Commit string            `json:"commit,omitempty"`
	Checks map[string]string `json:"checks,omitempty"` // check name → its result, as code ran it
	Red    bool              `json:"red,omitempty"`    // a check failed: code calls the checkpoint red, whatever the agent said
	// Failures is the diagnostic excerpt of a red check, by check.
	Failures  map[string]string  `json:"failures,omitempty"`
	Notes     []string           `json:"notes,omitempty"` // what code found, e.g. a slice without a test change
	Files     []string           `json:"files,omitempty"`
	Durations map[string]float64 `json:"durations,omitempty"` // elapsed seconds by check, including zero for work that did not start
	PR        string             `json:"pr,omitempty"`
	// Zone is the zone extension: the changed files outside the ticket's
	// change zone, which the checkpoint added to it (spec 4.9).
	Zone []string `json:"zone,omitempty"`
	// Main is the red check run again on the main branch's tip, to tell
	// whose failure it is (spec section 7.7).
	Main *MainCheck `json:"main,omitempty"`
}

// MainCheck is the result of a check run on a commit of the main branch.
type MainCheck struct {
	Commit string `json:"commit"`
	Check  string `json:"check"`
	Result string `json:"result"`           // green or red
	Output string `json:"output,omitempty"` // the end of a red run's output
}

// ReviewEntry is the result of the review stage; the details are in the PR.
type ReviewEntry struct {
	CandidateIdentity

	ID        string             `json:"id,omitempty"`
	Standards string             `json:"standards,omitempty"`
	Spec      string             `json:"spec,omitempty"`
	Accepted  []ReviewFinding    `json:"accepted,omitempty"`
	Discarded []DiscardedFinding `json:"discarded,omitempty"`

	Head string `json:"head,omitempty"` // the reviewed worktree commit

	Verdict  string   `json:"verdict"`
	Summary  string   `json:"summary,omitempty"`
	PR       string   `json:"pr,omitempty"`
	Task     string   `json:"task,omitempty"`     // the review task the report is of
	Findings []string `json:"findings,omitempty"` // accepted by code
	Dropped  []string `json:"dropped,omitempty"`  // dropped by code, with why
}

// Finding is the complete evidence of one reviewer finding.
type Finding struct {
	Axis   string `yaml:"axis" json:"axis"`
	Kind   string `yaml:"kind" json:"kind"`
	File   string `yaml:"file" json:"file"`
	Line   int    `yaml:"line" json:"line"`
	Source string `yaml:"source" json:"source"`
	Quote  string `yaml:"quote" json:"quote"`
	Text   string `yaml:"text" json:"text"`
}

// String renders a finding with its complete quote and location.
func (f Finding) String() string {
	return fmt.Sprintf("`%s:%d` %s %s: %s (“%s”, %s)", f.File, f.Line, f.Axis, f.Kind, f.Text, f.Quote, f.Source)
}

// ReviewFinding gives an accepted finding a report-qualified stable ID.
type ReviewFinding struct {
	Finding
	ID string `json:"id"`
}

// DiscardedFinding retains the original finding and the reason code discarded it.
type DiscardedFinding struct {
	Finding Finding `json:"finding"`
	Reason  string  `json:"reason"`
}

// CandidateIdentity binds a direct review to one immutable candidate and round.
type CandidateIdentity struct {
	Base      string `json:"base,omitempty"`
	Candidate string `json:"candidate,omitempty"`
	Round     string `json:"round,omitempty"`
}

// ReplyEntry names the finding a reply answers: the review task whose entry
// holds it and its number there, from 1.
type ReplyEntry struct {
	ReportID  string `json:"report_id,omitempty"`
	FindingID string `json:"finding_id,omitempty"`

	Review  string `json:"review"`
	Finding int    `json:"finding"`
}

// TransitionEntry is a change of the ticket's state or hold.
type TransitionEntry struct {
	From    string `json:"from,omitempty"`
	To      string `json:"to"`
	Trigger string `json:"trigger,omitempty"`
	Hold    string `json:"hold,omitempty"`
}

// validate refuses an entry that misses what its kind needs.
func (e Entry) validate() error {
	missing := func(what string) error { return fmt.Errorf("journal: a %s entry needs %s", e.Kind, what) }
	if e.Actor == "" {
		return missing("an actor")
	}
	switch e.Kind {
	case Question, Answer:
		if e.ID == "" || e.Text == "" {
			return missing("an id and a text")
		}
	case Assumption, Seams, Size, Note, Comment:
		if e.Text == "" {
			return missing("a text")
		}
	case CI:
		if e.CI == nil || e.CI.Check == "" || e.CI.Commit == "" {
			return missing("the check and the commit")
		}
	case Decision:
		return e.Decision.validate()
	case Plan:
		if e.Plan == nil || e.Plan.Summary == "" {
			return missing("a summary")
		}
	case Checkpoint:
		if e.Checkpoint == nil || e.Checkpoint.Done == "" {
			return missing("what is done")
		}
	case Review:
		if e.Review == nil || e.Review.Verdict == "" {
			return missing("a verdict")
		}
	case FindingReply:
		if e.Text == "" || e.Reply == nil || e.Reply.Review == "" || e.Reply.Finding < 1 {
			return missing("a text, the review task and the finding")
		}
	case Transition:
		if e.Transition == nil || e.Transition.To == "" {
			return missing("the state it went to")
		}
	default:
		return fmt.Errorf("journal: %q is not an entry type", e.Kind)
	}
	return nil
}

// validate checks a decision card against its schema (spec sections 4.6 and
// 7.7): problem, current state, at least two complete options with sizes from
// the scale, and a recommendation and a choice that name existing options.
func (d *DecisionEntry) validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("journal: a decision card "+format, args...)
	}
	if d == nil || d.Problem == "" || d.State == "" {
		return bad("needs the problem and the current state")
	}
	if len(d.Options) < 2 {
		return bad("needs at least two options")
	}
	letters := map[string]bool{}
	for _, o := range d.Options {
		switch {
		case o.Letter == "" || letters[o.Letter]:
			return bad("needs a distinct letter for every option")
		case o.Gist == "" || o.Consequences == "" || o.Risks == "" || o.Changes == "":
			return bad("needs the gist, consequences, risks and changes of option %s", o.Letter)
		case !slices.Contains(core.Sizes(), o.Size):
			return bad("sizes option %s %q, not one of %s", o.Letter, o.Size, strings.Join(core.Sizes(), ", "))
		}
		letters[o.Letter] = true
	}
	if d.Recommendation == "" || !letters[d.Recommended] {
		return bad("needs a recommendation of one of its options, with its reasons")
	}
	switch d.Status {
	case "proposed", "dismissed":
	case "chosen":
		if !letters[d.Chosen] || d.ChosenBy == "" {
			return bad("chosen needs one of its options and who chose it")
		}
	default:
		return bad("status %q is not proposed, chosen or dismissed", d.Status)
	}
	return nil
}

// maxComment keeps a comment below the tracker's limit (GitHub: 65536).
const maxComment = 60000

// marker carries the entry, machine-readable, in its comment. JSON escapes
// '<' and '>', so the entry cannot end the HTML comment early.
var marker = regexp.MustCompile(regexp.QuoteMeta(markerStart) + ` (\{.*\}) -->`)

// markerStart begins the marker: a comment that has it is istari's, or a
// copy of one of istari's.
const markerStart = "<!-- istari:journal"

// Render returns the comment of an entry: a short text for people and the
// entry itself in a marker.
func Render(e Entry) (string, error) {
	if err := e.validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	out := Text(e) + "\n\n" + markerStart + " " + string(data) + " -->"
	if len(out) > maxComment {
		return "", fmt.Errorf("journal: the %s entry is %d characters as a comment, more than %d", e.Kind, len(out), maxComment)
	}
	return out, nil
}

// Parse returns the entry of a comment; ok is false for any other comment.
func Parse(body string) (e Entry, ok bool, err error) {
	m := marker.FindStringSubmatch(body)
	if m == nil {
		return Entry{}, false, nil
	}
	if err := json.Unmarshal([]byte(m[1]), &e); err != nil {
		return Entry{}, false, fmt.Errorf("journal: a marked comment does not parse: %w", err)
	}
	return e, true, nil
}

// Text is what a person reads of an entry: its comment without the marker.
func Text(e Entry) string {
	by := " — " + e.Actor
	switch e.Kind {
	case Question:
		return "**Question** " + e.ID + by + "\n\n" + e.Text
	case Answer:
		if e.Rejected {
			return "**Rejection** of " + e.ID + by + "\n\nThe spec change is rejected: " + e.Text + linkLine(e.Link)
		}
		return "**Answer** to " + e.ID + by + "\n\n" + e.Text + linkLine(e.Link)
	case Assumption:
		return "**Assumption**" + by + "\n\n" + e.Text
	case Seams:
		return "**Seams**" + by + "\n\n" + e.Text
	case Size:
		return "**Size**" + by + "\n\n" + e.Text
	case Note:
		if c := e.Completion; c != nil {
			var b strings.Builder
			fmt.Fprintf(&b, "**Implementation evidence**%s\n\nCommit `%s`", by, c.Head)
			for _, key := range slices.Sorted(maps.Keys(c.Items)) {
				item := c.Items[key]
				fmt.Fprintf(&b, "\n- %s %s — %s", key, item.Status, item.Evidence)
			}
			return b.String()
		}
		return "**Note**" + by + "\n\n" + e.Text
	case Comment:
		return "**Comment**" + by + "\n\n" + e.Text + linkLine(e.Link)
	case CI:
		c := e.CI
		s := "**CI failure**" + by + ": " + c.Check + " on `" + c.Commit + "`"
		if c.Rerun {
			s += "; the rerun failed too"
		}
		s += linkLine(c.URL)
		if c.Error != "" {
			s += "\n\nThe log could not be read: " + c.Error
		}
		switch {
		case c.Output == "":
		case c.Cut:
			s += "\n\nThe end of the output, cut to its last part:\n\n" + fence(c.Output)
		default:
			s += "\n\nThe output:\n\n" + fence(c.Output)
		}
		return s
	case Decision:
		d := e.Decision
		var b strings.Builder
		fmt.Fprintf(&b, "**Decision** (%s)%s\n\n**Problem.** %s\n\n**Current state.** %s\n", d.Status, by, d.Problem, d.State)
		for _, o := range d.Options {
			mark := ""
			if o.Letter == d.Recommended {
				mark = " — recommended"
			}
			fmt.Fprintf(&b, "\n**Option %s** (%s)%s: %s\n- Consequences: %s\n- Risks: %s\n- Changes: %s\n", o.Letter, o.Size, mark, o.Gist, o.Consequences, o.Risks, o.Changes)
		}
		fmt.Fprintf(&b, "\n\n**Recommendation.** %s", d.Recommendation)
		if d.Chosen != "" {
			fmt.Fprintf(&b, "\n\n**Chosen:** %s by %s. %s", d.Chosen, d.ChosenBy, d.Comment)
		}
		return b.String()
	case Plan:
		p := e.Plan
		s := "**Plan**" + by + "\n\n" + p.Summary
		if len(p.Slices) > 0 {
			s += "\n\nSlices:" + bullets(p.Slices)
		}
		if len(p.Seams) > 0 {
			s += "\n\nSeams:" + bullets(p.Seams)
		}
		if len(p.Zone) > 0 {
			s += "\n\nChange zone:" + bullets(p.Zone)
		}
		return s
	case Checkpoint:
		c := e.Checkpoint
		s := "**Checkpoint**" + by + "\n\nDone: " + c.Done
		if c.Next != "" {
			s += "\nNext: " + c.Next
		}
		if c.Commit != "" {
			s += "\nCommit: `" + c.Commit + "`"
		}
		if c.Snapshot != "" {
			s += "\nSnapshot: `" + c.Snapshot + "`\nContent: `" + c.Content + "`\nReason: " + c.Reason
		}
		if len(c.Checks) > 0 {
			state := "green"
			for _, result := range c.Checks {
				if result != "green" {
					state = "unknown"
				}
			}
			if c.Red {
				state = "red"
			}
			s += "\nChecks (run by istari): " + state
		}
		for _, n := range c.Notes {
			s += "\n- " + n
		}
		if len(c.Zone) > 0 {
			s += "\n\nZone extended:" + bullets(c.Zone)
		}
		return s
	case Review:
		s := "**Review**" + by + ": " + e.Review.Verdict + "\n\n" + e.Review.Summary
		if e.Review.ID != "" {
			s += "\n\nReport: `" + e.Review.ID + "`. Review task: `" + e.Review.Task + "`."
			s += "\n\nStandards: " + e.Review.Standards + "\n\nSpec: " + e.Review.Spec
		}
		if e.Review.Candidate != "" {
			s += "\n\nBase: `" + e.Review.Base + "`. Candidate: `" + e.Review.Candidate + "`. Round: `" + e.Review.Round + "`."
		}
		if len(e.Review.Findings) > 0 {
			s += "\n\nFindings:" + numbered(e.Review.Findings)
		}
		if len(e.Review.Dropped) > 0 {
			s += "\n\nDropped by istari:" + bullets(e.Review.Dropped)
		}
		return s
	case FindingReply:
		s := fmt.Sprintf("**Reply** to finding %d of review %s%s", e.Reply.Finding, e.Reply.Review, by)
		if e.Reply.ReportID != "" {
			s += "\n\nReport: `" + e.Reply.ReportID + "`. Finding ID: `" + e.Reply.FindingID + "`."
		}
		return s + "\n\n" + e.Text
	case Transition:
		t := e.Transition
		s := "**Transition**" + by + ": `" + t.To + "`"
		if t.From != "" {
			s = "**Transition**" + by + ": `" + t.From + "` → `" + t.To + "`"
		}
		if t.Hold != "" {
			s += " (hold: " + t.Hold + ")"
		}
		return s
	}
	return string(e.Kind)
}

func linkLine(link string) string {
	if link == "" {
		return ""
	}
	return "\n\n" + link
}

// fence puts text in a code block whose fence no line of it closes.
func fence(text string) string {
	f := "```"
	for strings.Contains(text, f) {
		f += "`"
	}
	return f + "\n" + strings.TrimRight(text, "\n") + "\n" + f
}

func bullets(items []string) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString("\n- " + it)
	}
	return b.String()
}

// numbered lists the items from 1, the number a reply names a finding by.
func numbered(items []string) string {
	var b strings.Builder
	for i, it := range items {
		fmt.Fprintf(&b, "\n%d. %s", i+1, it)
	}
	return b.String()
}

// LatestReview returns the last review entry of the entries; ok is false
// when they have none.
func LatestReview(entries []Entry) (r ReviewEntry, ok bool) {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == Review {
			return *entries[i].Review, true
		}
	}
	return ReviewEntry{}, false
}

// Zone returns the ticket's change zone (spec 4.9): the paths of the latest
// plan's zone without the "(new)" mark, then the zone extensions of the
// checkpoints after that plan, each path once; nil without a plan or when
// the zone is empty.
func Zone(entries []Entry) []string {
	var zone []string
	planned := false
	for _, e := range entries {
		switch {
		case e.Kind == Plan && e.Plan != nil:
			planned = true
			zone = nil
			for _, p := range e.Plan.Zone {
				p, _ = strings.CutSuffix(strings.TrimSpace(p), "(new)")
				zone = appendNew(zone, strings.TrimSpace(p))
			}
		case e.Kind == Checkpoint && e.Checkpoint != nil && planned:
			for _, p := range e.Checkpoint.Zone {
				zone = appendNew(zone, p)
			}
		}
	}
	return zone
}

// appendNew appends p to the paths when they do not have it.
func appendNew(paths []string, p string) []string {
	if slices.Contains(paths, p) {
		return paths
	}
	return append(paths, p)
}

// oldSeamsPrefix begins the text of the seams entry in a journal written
// before the seams entry had a kind of its own: it was an assumption.
const oldSeamsPrefix = "Seams agreed by the planner, without a human:"

// IsSeams reports whether entries[i] is the planner's seams entry (spec 4.6,
// 4.8): an entry of kind seams, or an old seams assumption. An old one has
// the old text and comes right after a plan of the same actor, so that an
// agent's assumption with the same text is still an assumption.
func IsSeams(entries []Entry, i int) bool {
	e := entries[i]
	switch {
	case e.Kind == Seams:
		return true
	case e.Kind != Assumption || !strings.HasPrefix(e.Text, oldSeamsPrefix) || i == 0:
		return false
	}
	prev := entries[i-1]
	return prev.Kind == Plan && prev.Actor == e.Actor
}

// oldSize matches the text of a size change in a journal written before the
// size change had a kind of its own: it was an assumption, "Size <from> →
// <to>: <reason>". From is "none" on a ticket that had no size.
var oldSize = regexp.MustCompile(`^Size (` + strings.Join(append(core.Sizes(), "none"), "|") + `) → (` + strings.Join(core.Sizes(), "|") + `):`)

// IsSizeChange reports whether e is a size change of the refiner or the
// planner (spec 4.6, 4.8): an entry of kind size, or an old size assumption.
// An old one has the old text and an actor of the refiner or the planner, so
// that an agent's assumption with the same text is still an assumption.
func IsSizeChange(e Entry) bool {
	switch {
	case e.Kind == Size:
		return true
	case e.Kind != Assumption || !oldSize.MatchString(e.Text):
		return false
	}
	return strings.HasPrefix(e.Actor, "agent:refiner-") || strings.HasPrefix(e.Actor, "agent:planner-")
}

// Assumptions returns the texts of the agents' assumptions in entries, in
// order (spec 4.6, 7.7). The planner's seams entry and a size change, also
// in an old journal's form, are not assumptions.
func Assumptions(entries []Entry) []string {
	var out []string
	for i, e := range entries {
		if e.Kind == Assumption && !IsSeams(entries, i) && !IsSizeChange(e) {
			out = append(out, e.Text)
		}
	}
	return out
}

// WorkState is the "Work state" summary (spec section 4.6).
type WorkState struct {
	Delivery    *core.DeliverySettings
	Publication *PublicationEntry
	TargetCI    *TargetCIEntry
	ApprovedBy  string
	Replies     []string
	Candidate   *CandidateEntry
	Findings    []string
	Verdict     string

	Stage          string
	Hold           string
	Branch         string
	PR             string
	LastCheckpoint string
	OpenQuestions  []string
	Assumptions    []string // the agents' assumptions (istari assume), not the seams entry or a size change
	Next           string
}

// Summarize builds the work state from the entries in order, by their
// fields alone.
func Summarize(entries []Entry) WorkState {
	var w WorkState
	var questions []Entry
	answered := map[string]bool{}
	for _, e := range entries {
		if e.Candidate != nil {
			if old := w.Candidate; old != nil && (old.Candidate != e.Candidate.Candidate || old.Round != e.Candidate.Round || old.Base != e.Candidate.Base) {
				w.Publication, w.TargetCI, w.ApprovedBy = nil, nil, ""

			}
			w.Candidate = e.Candidate
		}
		if e.Delivery != nil {
			w.Delivery = e.Delivery
		}
		if c := w.Candidate; c != nil {
			id := CandidateIdentity{Base: c.Base, Candidate: c.Candidate, Round: c.Round}
			if e.Approval != nil && e.Approval.CandidateIdentity == id {
				w.ApprovedBy = e.Approval.By
			}
			if e.Publication != nil && e.Publication.CandidateIdentity == id {
				w.Publication = e.Publication
				w.ApprovedBy = e.Publication.Approval
			}
			if e.TargetCI != nil && e.TargetCI.CandidateIdentity == id {
				w.TargetCI = e.TargetCI
			}
		}
		if e.Kind == FindingReply && w.DirectTarget() != "" {
			w.Replies = append(w.Replies, e.Text)
		}
		switch e.Kind {
		case Transition:
			w.Stage, w.Hold = e.Transition.To, e.Transition.Hold
		case Checkpoint:
			c := e.Checkpoint
			w.LastCheckpoint, w.Next = c.Done, c.Next
			if c.Commit != "" {
				w.LastCheckpoint += " (" + c.Commit + ")"
			}
			if c.Red {
				w.LastCheckpoint += ", red"
			}
			if c.Branch != "" {
				w.Branch = c.Branch
			}
			if c.PR != "" {
				w.PR = c.PR
			}
		case Plan:
			if len(e.Plan.Slices) > 0 {
				w.Next = e.Plan.Slices[0] // until a checkpoint names the next step
			}
		case Review:
			w.Replies = nil
			w.Findings, w.Verdict = e.Review.Findings, e.Review.Verdict
			if e.Review.PR != "" {
				w.PR = e.Review.PR
			}
		case Question:
			questions = append(questions, e)
		case Answer:
			answered[e.ID] = true
		}
	}
	for _, q := range questions {
		if !answered[q.ID] {
			w.OpenQuestions = append(w.OpenQuestions, q.Text)
		}
	}
	w.Assumptions = Assumptions(entries)
	return w
}

const (
	blockStart = "<!-- istari:work-state:start -->"
	blockEnd   = "<!-- istari:work-state:end -->"
)

// orphan is a marker line left without its partner.
var orphan = regexp.MustCompile(`(?m)^.*(` + regexp.QuoteMeta(blockStart) + `|` + regexp.QuoteMeta(blockEnd) + `).*\n?`)

var markers = regexp.MustCompile(regexp.QuoteMeta(blockStart) + `|` + regexp.QuoteMeta(blockEnd))

// blocks returns the complete blocks of body, each a start marker whose next
// marker is an end marker, with the line break after it; and whether every
// marker in body belongs to one of them.
func blocks(body string) (found [][2]int, clean bool) {
	ms := markers.FindAllStringIndex(body, -1)
	clean = true
	for i := 0; i < len(ms); i++ {
		if body[ms[i][0]:ms[i][1]] == blockStart && i+1 < len(ms) && body[ms[i+1][0]:ms[i+1][1]] == blockEnd {
			stop := ms[i+1][1]
			if stop < len(body) && body[stop] == '\n' {
				stop++
			}
			found = append(found, [2]int{ms[i][0], stop})
			i++
			continue
		}
		clean = false
	}
	return found, clean
}

// DirectStatus gives the same delivery evidence to operators and agents.
func (w WorkState) DirectStatus() []string {
	var lines []string
	if c := w.Candidate; c != nil {
		lines = append(lines, "Base "+c.Base, "Candidate "+c.Candidate)
		if c.Results != nil {
			for _, name := range slices.Sorted(maps.Keys(c.Results.Checks)) {
				lines = append(lines, "Check "+name+" "+c.Results.Checks[name])
			}
		}
	}
	for _, f := range w.Findings {
		lines = append(lines, "Finding "+f)
	}
	for _, r := range w.Replies {
		lines = append(lines, "Reply "+r)
	}
	if w.Verdict != "" {
		lines = append(lines, "Verdict "+w.Verdict)
	}
	if w.ApprovedBy != "" {
		lines = append(lines, "Direct approval by "+w.ApprovedBy)
	}
	if p := w.Publication; p != nil {
		switch {
		case p.Refused != "":
			lines = append(lines, "Publication refused. Check target protection and push permissions. "+p.Refused)
		case p.Published != "":
			lines = append(lines, "Published "+p.Published+" to "+p.Target)
		default:
			lines = append(lines, "Publication unconfirmed. Verify remote history before retrying "+p.Operation)
		}
	}
	if ci := w.TargetCI; ci != nil {
		lines = append(lines, "CI "+ci.Phase+" "+ci.State+" "+ci.SHA)
		if d := ci.Details; d != nil {
			lines = append(lines, strings.TrimSpace(d.Check+" "+d.URL+" "+d.Error))
		}
		if ci.Held {
			lines = append(lines, "Fix or rerun CI for "+ci.SHA+" and wait for success.")
		}
	}
	return lines
}

// DirectTarget returns the selected target even before the first candidate.
func (w WorkState) DirectTarget() string {
	if w.Delivery != nil && w.Delivery.Mode == "direct" {
		return w.Delivery.TargetBranch
	}
	if w.Candidate != nil && w.Candidate.Mode == "direct" {
		return w.Candidate.Target
	}
	return ""
}

// render returns the block, markers included.
func (w WorkState) render() string {
	line := func(name, value string) string {
		if value == "" {
			value = "—"
		}
		return "| " + name + " | " + value + " |\n"
	}
	questions := strings.Join(w.OpenQuestions, "<br>")
	stage := w.Stage
	if w.Hold != "" {
		stage += " (hold: " + w.Hold + ")"
	}
	var delivery string
	if candidate := w.Candidate; candidate != nil {
		delivery = line("Delivery mode", candidate.Mode) + line("Target", candidate.Target) + line("Base", candidate.Base) + line("Candidate", candidate.Candidate) + line("Round", candidate.Round)
		if candidate.Results != nil {
			var results []string
			for _, name := range slices.Sorted(maps.Keys(candidate.Results.Checks)) {
				results = append(results, name+": "+candidate.Results.Checks[name])
			}
			delivery += line("Candidate checks", strings.Join(results, ", "))
		}
	}
	pr := line("PR", w.PR)
	if target := w.DirectTarget(); target != "" {
		pr = ""
		if w.Candidate == nil {
			delivery = line("Delivery mode", "direct") + line("Target", target)
		}
		status := strings.NewReplacer("|", "&#124;", "\n", "<br>").Replace(strings.Join(w.DirectStatus(), "<br>"))
		delivery += line("Delivery status", status)
	}
	return blockStart + "\n### Work state\n\n| | |\n|---|---|\n" +
		line("Stage", stage) + line("Branch", w.Branch) + pr + line("Last checkpoint", w.LastCheckpoint) +
		line("Open questions", questions) + line("Assumptions", strings.Join(w.Assumptions, "<br>")) + line("Next step", w.Next) + delivery +
		line("Findings", strings.Join(w.Findings, "<br>")) + line("Verdict", w.Verdict) +
		"\n_Maintained by istari from the ticket journal._\n" + blockEnd + "\n"
}

// WithWorkState returns body with its work state block replaced by w's,
// keeping everything outside the markers as it is. A body without a block
// gets one at the end. A block a human broke (a marker deleted or copied) is
// not trusted: the stray markers are dropped, the text around them stays,
// and a new block goes at the end.
func WithWorkState(body string, w WorkState) string {
	if found, clean := blocks(body); clean && len(found) > 0 {
		var b strings.Builder
		b.WriteString(body[:found[0][0]])
		b.WriteString(w.render())
		prev := found[0][1]
		for _, loc := range found[1:] { // a copy of the block: only one is kept
			b.WriteString(body[prev:loc[0]])
			prev = loc[1]
		}
		b.WriteString(body[prev:])
		return b.String()
	}
	body = StripWorkState(body)
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + "\n" + w.render()
}

// StripWorkState returns body without its work state blocks and without stray
// markers: the ticket's own text, as the ticket standard reads it.
func StripWorkState(body string) string {
	found, _ := blocks(body)
	var b strings.Builder
	prev := 0
	for _, loc := range found {
		b.WriteString(body[prev:loc[0]])
		prev = loc[1]
	}
	b.WriteString(body[prev:])
	return orphan.ReplaceAllString(b.String(), "")
}

// Tracker is what the journal needs of a ticket tracker.
type Tracker interface {
	Get(ctx context.Context, ref tickets.Ref) (tickets.Ticket, error)
	Comment(ctx context.Context, ref tickets.Ref, body string) (tickets.CommentRef, error)
	Comments(ctx context.Context, ref tickets.Ref) ([]tickets.Comment, error)
	SetBody(ctx context.Context, ref tickets.Ref, body string) error
}

// EventPrefix starts the type of the event that records an entry in istari's
// log, e.g. journal.checkpoint.
const EventPrefix = "journal."

// Journal writes entries to the ticket and to istari's log, and keeps the
// work state block.
type Journal struct {
	mu      sync.Mutex // one entry at a time, so the log and the tracker agree on the order
	tracker Tracker
	store   store.Store
	clock   func() time.Time
}

// New returns a journal. A nil tracker keeps entries in istari's log only.
func New(t Tracker, s store.Store, clock func() time.Time) *Journal {
	if clock == nil {
		clock = time.Now
	}
	return &Journal{tracker: t, store: s, clock: clock}
}

// Append records an entry: as a comment on the ticket, in istari's log, and
// in the work state block of the ticket body.
func (j *Journal) Append(ctx context.Context, ref tickets.Ref, e Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.append(ctx, ref, e)
}

// append is Append with the journal locked.
func (j *Journal) append(ctx context.Context, ref tickets.Ref, e Entry) error {
	alreadyStored := false
	if e.Checkpoint != nil && e.Checkpoint.Snapshot != "" {
		stored, err := j.Stored(ctx, ref)
		if err != nil {
			return err
		}
		for _, prior := range stored {
			if prior.Checkpoint != nil && prior.Checkpoint.Snapshot == e.Checkpoint.Snapshot {
				e, alreadyStored = prior, true
				break
			}
		}
		if j.tracker == nil && alreadyStored {
			return nil
		}
		if j.tracker != nil {
			remote, err := j.Read(ctx, ref)
			if err != nil {
				return err
			}
			for _, prior := range remote {
				if prior.Checkpoint != nil && prior.Checkpoint.Snapshot == e.Checkpoint.Snapshot {
					if !alreadyStored {
						if err := j.appendStored(ctx, ref, prior); err != nil {
							return err
						}
					}
					return j.updateWorkState(ctx, ref)
				}
			}
		}
	}
	if e.At.IsZero() {
		e.At = j.clock().UTC()
	}
	body, err := Render(e)
	if err != nil {
		return err
	}
	if j.tracker != nil {
		posted, err := j.tracker.Comment(ctx, ref, body)
		if err != nil {
			return err
		}
		e.Comment = posted.ID
	}
	if !alreadyStored {
		if err := j.appendStored(ctx, ref, e); err != nil {
			return err
		}
	}
	return j.updateWorkState(ctx, ref)
}

func (j *Journal) appendStored(ctx context.Context, ref tickets.Ref, e Entry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	var changes []store.Change
	if e.Checkpoint != nil && e.Checkpoint.Snapshot != "" {
		changes = append(changes, store.Change{Kind: "recovery_checkpoint", ID: ref.String() + "/" + e.Checkpoint.Snapshot, Data: data})
	}
	_, err = j.store.Append(ctx, store.Event{Type: EventPrefix + string(e.Kind), At: e.At, Actor: e.Actor, Ticket: ref.String(), Payload: data}, changes...)
	if len(changes) > 0 && errors.Is(err, store.ErrConflict) {
		return nil // the same immutable snapshot was stored by another recovery reader
	}
	return err
}

func (j *Journal) updateWorkState(ctx context.Context, ref tickets.Ref) error {
	if j.tracker == nil {
		return nil // no tracker: istari's log only
	}
	entries, err := j.Stored(ctx, ref)
	if err != nil {
		return err
	}
	t, err := j.tracker.Get(ctx, ref)
	if err != nil {
		return err
	}
	if next := WithWorkState(t.Body, Summarize(entries)); next != t.Body {
		return j.tracker.SetBody(ctx, ref, next)
	}
	return nil
}

// Stored returns the ticket's journal as istari's log has it.
func (j *Journal) Stored(ctx context.Context, ref tickets.Ref) ([]Entry, error) {
	events, err := j.store.Read(ctx, "", store.Filter{Ticket: ref.String(), TypePrefix: EventPrefix}, 0)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(events))
	for _, ev := range events {
		var e Entry
		if err := json.Unmarshal(ev.Payload, &e); err != nil {
			return nil, fmt.Errorf("journal: event %s: %w", ev.Cursor, err)
		}
		out = append(out, e)
	}
	return out, nil
}

// Restore puts the entries of the ticket's comments that istari's log lacks
// into the log, in order, without writing to the ticket: istari recover
// after the database was lost (spec section 4.6).
func (j *Journal) Restore(ctx context.Context, ref tickets.Ref) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	entries, err := j.Read(ctx, ref)
	if err != nil {
		return err
	}
	stored, err := j.Stored(ctx, ref)
	if err != nil {
		return err
	}
	for i, e := range entries {
		if i < len(stored) {
			continue // the log has the entries up to here
		}
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := j.store.Append(ctx, store.Event{Type: EventPrefix + string(e.Kind), At: e.At, Actor: e.Actor, Ticket: ref.String(), Payload: data}); err != nil {
			return err
		}
	}
	return nil
}

// Read rebuilds the ticket's journal from its comments alone: istari's own
// marked comments, in order. A human's comment that imitates a marker is not
// an entry.
func (j *Journal) Read(ctx context.Context, ref tickets.Ref) ([]Entry, error) {
	comments, err := j.tracker.Comments(ctx, ref)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	var errs []error
	for _, c := range comments {
		if !c.Own {
			continue
		}
		e, ok, err := Parse(c.Body)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			e.Comment = c.ID
			out = append(out, e)
		}
	}
	return out, errors.Join(errs...)
}

// CompletionRecord binds an implementer's progress to one task and commit.
type CompletionRecord struct {
	Task         string            `json:"task"`
	Requirements map[string]string `json:"requirements"`
	CompletionEvidence
}

// CompletionEvidence is the implementer's submission for a PR head.
type CompletionEvidence struct {
	Head  string                  `json:"head"`
	Items map[string]ItemEvidence `json:"items"`
}

// ItemEvidence records the status and evidence for one required item.
type ItemEvidence struct {
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
}

// Diagnostics returns results for the current plan in its declared order.
func Diagnostics(entries []Entry) ([]string, map[string]string) {
	var ids []string
	results := map[string]string{}
	for _, e := range entries {
		if e.Kind == Plan && e.Plan != nil {
			ids = e.Plan.Variants
			clear(results)
		}
		if e.Kind == Note {
			if e.Cases != nil {
				maps.Copy(results, *e.Cases)
			}
		}
	}
	return ids, results
}
