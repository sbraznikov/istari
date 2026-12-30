package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tickets/standard"
)

// Seam is a public boundary a test observes, agreed before the first test:
// what it catches and what it misses (spec section 7.6).
type Seam struct {
	Name    string `yaml:"name" json:"name"`
	Catches string `yaml:"catches" json:"catches"`
	Misses  string `yaml:"misses" json:"misses"`
}

// PlanResult is the planner's structured plan (spec section 4.9:
// istari plan submit): slices, seams, change zone, and a split when the
// ticket is too large.
type PlanResult struct {
	Variants   []string      `yaml:"variants" json:"variants,omitempty"`
	Summary    string        `yaml:"summary" json:"summary"`
	Slices     []string      `yaml:"slices" json:"slices"`
	Seams      []Seam        `yaml:"seams" json:"seams"`
	Zone       []string      `yaml:"zone" json:"zone"` // paths; "path (new)" for a file the change creates
	Size       string        `yaml:"size" json:"size,omitempty"`
	SizeReason string        `yaml:"size_reason" json:"size_reason,omitempty"`
	Split      *tickets.Plan `yaml:"split" json:"split,omitempty"`
	// SpecChange is a spec change the owner approves before the code (spec
	// 4.3); blank text is none.
	SpecChange string `yaml:"spec_change" json:"spec_change,omitempty"`
}

// ParsePlanResult reads and validates a plan against its schema.
func ParsePlanResult(data []byte) (PlanResult, error) {
	var r PlanResult
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return PlanResult{}, yamlError("plan", data, err)
	}
	if strings.TrimSpace(r.SpecChange) == "" {
		r.SpecChange = ""
	}
	bad := func(format string, args ...any) error { return fmt.Errorf("plan: "+format, args...) }
	switch {
	case r.Summary == "":
		return PlanResult{}, bad("a summary is needed")
	case len(r.Slices) == 0:
		return PlanResult{}, bad("slices are needed: one test and the minimum code each")
	case len(r.Seams) == 0:
		return PlanResult{}, bad("seams are needed: the boundaries tests observe")
	case len(r.Zone) == 0:
		return PlanResult{}, bad("a change zone is needed: the paths the change touches")
	case r.Size != "" && !slices.Contains(core.Sizes(), r.Size):
		return PlanResult{}, bad("size %q is not one of %s", r.Size, strings.Join(core.Sizes(), ", "))
	}
	seen := map[string]bool{}
	for _, v := range r.Variants {
		if v == "" || strings.TrimSpace(v) != v || strings.ContainsAny(v, "=\r\n") || seen[v] {
			return PlanResult{}, bad("use distinct nonempty variant IDs without = or line breaks")
		}
		seen[v] = true
	}
	for _, s := range r.Seams {
		if s.Name == "" || s.Catches == "" || s.Misses == "" {
			return PlanResult{}, bad("seam %q needs what it catches and what it misses", s.Name)
		}
	}
	return r, nil
}

// zoneFiles is how many files of the change zone each size allows.
var zoneFiles = map[string]int{"XS": 2, "S": 5, "M": 12, "L": 25}

// PlanSettings are the pipeline's values a plan is checked against.
type PlanSettings struct {
	MaxSize string
	Gate    bool // plan_gate: a human approves the plan with its seams
	// DefaultPriority is [defaults] priority, a split child's priority when
	// its parent has none; "" means core.DefaultPriority.
	DefaultPriority string
}

// Plans checks and records plans; code, not the planner, does the writing.
type Plans struct {
	mu      sync.Mutex // serializes pending split resolution
	ws      *Workspaces
	journal *journal.Journal
	tickets *core.Tickets
	sizer   Sizer
	tasks   *core.Tasks
	creator tickets.Creator
	created func(ctx context.Context, actor string, refs []tickets.Ref, budgetOf string) error
}

// Sizer writes a ticket's size label to its tracker.
type Sizer interface {
	SetSize(ctx context.Context, ref tickets.Ref, size string) error
}

// NewPlans returns the plan checker; sizer writes the size label (nil: istari only).
func NewPlans(ws *Workspaces, j *journal.Journal, k *core.Tickets, sizer Sizer) *Plans {
	return &Plans{ws: ws, journal: j, tickets: k, sizer: sizer}
}

// Check validates a plan against the repository and the ticket (spec 4.9):
// the zone's paths exist on the main branch or are marked new; the number of
// files matches the size, else the size is revised; a ticket larger than
// max_size must be split. A split's children get the table of the standard
// and must meet it before any is created (spec 4.3).
func (p *Plans) Check(ctx context.Context, run Run, res PlanResult, s PlanSettings) (PlanResult, error) {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return PlanResult{}, err
	}
	for _, entry := range res.Zone {
		path, isNew := strings.CutSuffix(strings.TrimSpace(entry), "(new)")
		path = strings.TrimSpace(path)
		if isNew {
			continue
		}
		kind, err := p.ws.MainHas(ctx, ref.Repo, path)
		if err != nil {
			return PlanResult{}, err
		}
		if kind == "tree" {
			return PlanResult{}, fmt.Errorf("plan: the zone's %s is a directory; list the files the change touches", path)
		}
		if kind == "" {
			return PlanResult{}, fmt.Errorf("plan: the zone's path %s does not exist on the main branch; mark it \"%s (new)\" if the change creates it", path, path)
		}
	}
	tk, err := p.tickets.Get(ctx, run.Ticket)
	if err != nil {
		return PlanResult{}, err
	}
	size := res.Size
	if size == "" {
		size = tk.Size
	}
	if size != "" && size != "XL" && len(res.Zone) > zoneFiles[size] {
		for _, bigger := range core.Sizes()[slices.Index(core.Sizes(), size)+1:] {
			if n, ok := zoneFiles[bigger]; !ok || len(res.Zone) <= n {
				res.SizeReason = strings.TrimSpace(fmt.Sprintf("%s the change zone has %d files, more than %s allows (%d)", res.SizeReason, len(res.Zone), size, zoneFiles[size]))
				size = bigger
				break
			}
		}
	}
	res.Size = size
	if size != "" && s.MaxSize != "" && slices.Index(core.Sizes(), size) > slices.Index(core.Sizes(), s.MaxSize) && (res.Split == nil || len(res.Split.Tickets) == 0) {
		return PlanResult{}, fmt.Errorf("plan: the ticket is %s, larger than max_size %s: it must be split into child tickets (split:)", size, s.MaxSize)
	}
	if res.Split != nil {
		split := *res.Split
		split.Repo = ref.Repo
		split.Tickets = slices.Clone(split.Tickets)
		priority := tk.Priority
		if priority == "" {
			priority = s.DefaultPriority
		}
		if priority == "" {
			priority = core.DefaultPriority
		}
		std, err := standardOf(run.Dir)
		if err != nil {
			return PlanResult{}, err
		}
		for i, pt := range split.Tickets {
			if pt.Parent == "" {
				split.Tickets[i].Parent = run.Ticket
			}
			repo := ref.Repo
			if pt.Repo != "" {
				repo = pt.Repo
			}
			split.Tickets[i].Body = withTable(pt, priority, repo)
			root := "" // the run's checkout is of the parent's repository
			if strings.EqualFold(repo, ref.Repo) {
				root = run.Dir
			}
			if err := checkChild(ctx, standard.Checker{Standard: std, Repo: repo, Root: root}, split.Tickets[i]); err != nil {
				return PlanResult{}, err
			}
		}
		res.Split = &split
	}
	return res, nil
}

// standardOf is the ticket standard of the checkout in dir: its
// .istari/ticket-standard.toml, else the default.
func standardOf(dir string) (standard.Standard, error) {
	if dir == "" {
		return standard.Default(), nil
	}
	path := filepath.Join(dir, ".istari", "ticket-standard.toml")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return standard.Default(), nil
	}
	return standard.Load(path)
}

// checkChild checks a split child with its table against the structural
// standard, as istari ticket check does (spec 4.3 and 4.5).
func checkChild(ctx context.Context, checker standard.Checker, pt tickets.PlanTicket) error {
	got, err := checker.Check(ctx, standard.Draft{Title: pt.Title, Body: pt.Body, Labels: pt.Labels})
	if err != nil {
		return err
	}
	if got.OK() {
		return nil
	}
	var deviations []string
	for _, d := range got.Deviations {
		deviations = append(deviations, d.Message)
	}
	return fmt.Errorf("plan: child %s does not meet the ticket standard: %s: %w", pt.Key, strings.Join(deviations, "; "), ErrChildStandard)
}

// ErrChildStandard is a split refused for a child that misses the ticket
// standard: the planner fixes it and submits again in the same run.
var ErrChildStandard = errors.New("fix the child and submit the plan again")

// withTable is a split child's body with the table of the ticket standard
// at its end (spec 4.3): its type and size, the parent's priority and its
// repository.
func withTable(pt tickets.PlanTicket, priority, repo string) string {
	return strings.TrimRight(pt.Body, "\n") + "\n\n---\n\n| Type | Size | Priority | Repository |\n|---|---|---|---|\n" +
		fmt.Sprintf("| %s | %s | %s | `%s` |\n", pt.Type, pt.Size, priority, repo)
}

// Record writes a checked plan: the plan entry, its seams as a seams entry
// when no human approves them (spec 7.6), a revised size, and for a spec
// change the question "spec approval" with the hold needs_input (spec 4.3).
func (p *Plans) Record(ctx context.Context, run Run, res PlanResult, s PlanSettings) error {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return err
	}
	var seams []string
	for _, sm := range res.Seams {
		seams = append(seams, fmt.Sprintf("%s — catches %s; misses %s", sm.Name, sm.Catches, sm.Misses))
	}
	plan := journal.Entry{Kind: journal.Plan, Actor: run.Agent(), Plan: &journal.PlanEntry{Variants: res.Variants, Summary: res.Summary, Slices: res.Slices, Seams: seams, Zone: res.Zone, SpecChange: res.SpecChange}}
	if res.SpecChange != "" && res.Split != nil && len(res.Split.Tickets) > 0 {
		plan.Plan.Split = res.Split
		plan.Plan.ApprovalQuestion = run.ID + "-spec"
		plan.Plan.PlannerRun = run.ID
		plan.Plan.PlannerTask = run.Task
	}
	if err := p.journal.Append(ctx, ref, plan); err != nil {
		return err
	}
	if !s.Gate {
		e := journal.Entry{Kind: journal.Seams, Actor: run.Agent(), Text: "Seams agreed by the planner, without a human: " + strings.Join(seams, "; ")}
		if err := p.journal.Append(ctx, ref, e); err != nil {
			return err
		}
	}
	if err := p.resize(ctx, run, ref, res); err != nil {
		return err
	}
	if res.SpecChange == "" {
		return nil
	}
	return p.askSpecApproval(ctx, run, ref, res.SpecChange)
}

// askSpecApproval raises the question "spec approval" for the owner and
// holds the ticket needs_input until a human answers it (spec 4.3).
func (p *Plans) askSpecApproval(ctx context.Context, run Run, ref tickets.Ref, change string) error {
	q := journal.Entry{Kind: journal.Question, Actor: run.Agent(), ID: run.ID + "-spec", Text: journal.SpecApproval + change}
	if err := p.journal.Append(ctx, ref, q); err != nil {
		return err
	}
	_, err := p.tickets.SetHold(ctx, run.Agent(), run.Ticket, "needs_input")
	var ce *core.Error
	if errors.As(err, &ce) && ce.Code == core.CodeTicketHeld {
		return nil
	}
	return err
}

// resize records the plan's revised size, when it differs from the ticket's.
func (p *Plans) resize(ctx context.Context, run Run, ref tickets.Ref, res PlanResult) error {
	tk, err := p.tickets.Get(ctx, run.Ticket)
	if err != nil {
		return err
	}
	if res.Size == "" || res.Size == tk.Size {
		return nil
	}
	from := tk.Size
	if from == "" {
		from = "none"
	}
	if _, err := p.tickets.SetSize(ctx, run.Agent(), run.Ticket, res.Size); err != nil {
		return err
	}
	if p.sizer != nil {
		if err := p.sizer.SetSize(ctx, ref, res.Size); err != nil {
			return err
		}
	}
	return p.journal.Append(ctx, ref, journal.Entry{Kind: journal.Size, Actor: run.Agent(), Text: fmt.Sprintf("Size %s → %s: %s", from, res.Size, res.SizeReason)})
}

// WithSplit lets the plans split tickets: tasks to end the parent's own,
// creator to make the children in the tracker, and created to mirror them
// into istari with the parent's admission, created by the run's agent. Each
// child has a budget of its own size (spec section 4.5).
func (p *Plans) WithSplit(tasks *core.Tasks, creator tickets.Creator, created func(ctx context.Context, actor string, refs []tickets.Ref, budgetOf string) error) *Plans {
	p.tasks, p.creator, p.created = tasks, creator, created
	return p
}

// Split splits the run's ticket into child tickets (T5, spec sections 4.3 and
// 4.9): they are created as a plan with the ticket as their parent, admitted
// by inheritance, recorded as its children; the parent moves to in_progress
// and its own open tasks end, as a parent has none.
func (p *Plans) Split(ctx context.Context, run Run, plan tickets.Plan) ([]string, error) {
	return p.split(ctx, run, plan, false)
}

func (p *Plans) split(ctx context.Context, run Run, plan tickets.Plan, approved bool) ([]string, error) {
	if p.creator == nil || p.created == nil || p.tasks == nil {
		return nil, fmt.Errorf("plan: splitting needs the ticket tracker")
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return nil, err
	}
	for i := range plan.Tickets {
		if plan.Tickets[i].Parent == "" {
			plan.Tickets[i].Parent = run.Ticket
		}
	}
	refs, err := tickets.CreatePlan(ctx, p.creator, plan, ref.Repo)
	if err != nil {
		return nil, err
	}
	var children []string
	var list []tickets.Ref
	for _, pt := range plan.Tickets {
		children = append(children, refs[pt.Key].String())
		list = append(list, refs[pt.Key])
	}
	return children, p.finishSplit(ctx, run, children, list, approved)
}

func (p *Plans) finishSplit(ctx context.Context, run Run, children []string, list []tickets.Ref, approved bool) error {
	if err := p.created(ctx, run.Agent(), list, run.Ticket); err != nil {
		return err
	}
	if _, err := p.tickets.SetChildren(ctx, run.Agent(), run.Ticket, children); err != nil {
		return err
	}
	all, err := p.tasks.List(ctx)
	if err != nil {
		return err
	}
	for _, t := range all {
		if t.Ticket != run.Ticket || t.ID == run.Task || t.State == core.TaskCompleted || t.State == core.TaskFailed || t.State == core.TaskCanceled {
			continue
		}
		if err := p.tasks.Cancel(ctx, run.Agent(), t.ID); err != nil {
			return err
		}
	}
	tk, err := p.tickets.Get(ctx, run.Ticket)
	if err != nil {
		return err
	}
	if approved && tk.Hold == "needs_input" {
		if _, err := p.tickets.ClearHold(ctx, run.Agent(), run.Ticket, "needs_input"); err != nil {
			return err
		}
	}
	if tk.State == core.TicketPlanning {
		_, err = p.tickets.Fire(ctx, run.Agent(), run.Ticket, "split")
		return err
	}
	return nil
}
