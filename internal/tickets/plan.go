package tickets

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/sbraznikov/istari/internal/core"
)

// Plan is a set of linked tickets created in one call (spec section 4.9:
// istari ticket create --file plan.yaml). Every ticket has a key; needs and
// parent name keys of the plan or existing tickets.
type Plan struct {
	Repo    string       `yaml:"repo" json:"repo,omitempty"`
	Tickets []PlanTicket `yaml:"tickets" json:"tickets"`
}

// PlanTicket is one ticket of a plan.
type PlanTicket struct {
	Key       string   `yaml:"key" json:"key"`
	Title     string   `yaml:"title" json:"title"`
	Body      string   `yaml:"body" json:"body,omitempty"`
	Labels    []string `yaml:"labels" json:"labels,omitempty"`
	SoftNeeds []string `yaml:"soft_needs,omitempty" json:"soft_needs,omitempty"`
	Needs     []string `yaml:"needs" json:"needs,omitempty"`
	Parent    string   `yaml:"parent" json:"parent,omitempty"`
	// Type and Size are a split child's (spec 7.6): code writes them into the
	// table of its body.
	Type string `yaml:"type" json:"type,omitempty"`
	Size string `yaml:"size" json:"size,omitempty"`
	// Repo is the ticket's repository when it is not the plan's (spec 4.4).
	Repo string `yaml:"repo" json:"repo,omitempty"`
}

// ParsePlan reads a plan file.
func ParsePlan(data []byte) (Plan, error) {
	var p Plan
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return Plan{}, fmt.Errorf("plan: %w", err)
	}
	if len(p.Tickets) == 0 {
		return Plan{}, errors.New("plan: no tickets")
	}
	return p, nil
}

var planKey = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// CheckPlan validates keys, references and the dependency graph without
// creating tickets (spec sections 4.3 and 7.7).
func CheckPlan(ctx context.Context, t Creator, p Plan) error {
	_, err := validatePlan(ctx, t, p)
	return err
}

// Creator is what creating a plan needs of a tracker.
type Creator interface {
	Get(ctx context.Context, ref Ref) (Ticket, error)
	Create(ctx context.Context, d Draft) (Ticket, error)
	Link(ctx context.Context, ref Ref, l Link) error
	SetState(ctx context.Context, ref Ref, s State) error
}

// CreatePlan validates the whole plan before it writes anything, then creates
// its tickets so that a ticket's needs and parent exist before it: keys in
// the bodies become references, the needs and the parent are written to the
// Dependencies section, and children are linked to their parent. The Needs
// line is written from needs; it replaces the body's own Needs line and keeps
// that line's ticket references, so a bare key there cannot hide a need (spec
// 7.6); a ticket is named once, in its first form. If a write fails, the
// tickets already created are canceled: all or nothing.
func CreatePlan(ctx context.Context, t Creator, p Plan, defaultRepo string) (map[string]Ref, error) {
	return createPlan(ctx, t, p, defaultRepo, "", nil, nil)
}

// ResumePlan resumes a checked split without canceling created children on
// failure. The identity and child key persist in each body so recovery can
// find a creation whose reference was not yet saved (spec section 4.6).
// save records the references before linking or creating the next child.
func ResumePlan(ctx context.Context, t Provider, p Plan, identity string, known map[string]Ref, save func(map[string]Ref) error) (map[string]Ref, error) {
	if known == nil {
		known = map[string]Ref{}
	}
	repos := []string{p.Repo}
	for _, pt := range p.Tickets {
		if pt.Repo != "" && !slices.Contains(repos, pt.Repo) {
			repos = append(repos, pt.Repo)
		}
	}
	for _, repo := range repos {
		all, err := t.List(ctx, Query{Repo: repo, Closed: true})
		if err != nil {
			return nil, err
		}
		for _, tk := range all {
			for _, pt := range p.Tickets {
				if !strings.Contains(tk.Body, splitMarker(identity, pt.Key)) {
					continue
				}
				if prior, ok := known[pt.Key]; ok && prior != tk.Ref {
					return nil, fmt.Errorf("plan: child %s has two tracker references; ask a human to resolve them", pt.Key)
				}
				known[pt.Key] = tk.Ref
			}
		}
	}
	return createPlan(ctx, t, p, p.Repo, identity, known, save)
}

func splitMarker(identity, key string) string {
	return "<!-- istari:split:" + identity + ":" + key + " -->"
}

func createPlan(ctx context.Context, t Creator, p Plan, defaultRepo, identity string, refs map[string]Ref, save func(map[string]Ref) error) (map[string]Ref, error) {
	repo := p.Repo
	if repo == "" {
		repo = defaultRepo
	}
	order, err := validatePlan(ctx, t, p)
	if err != nil {
		return nil, err
	}
	if refs == nil {
		refs = map[string]Ref{}
	}
	var created []Ref
	undo := func(cause error) error {
		if identity != "" {
			return cause // the durable split resumes these children
		}
		errs := []error{cause}
		for _, r := range created {
			if err := t.SetState(context.WithoutCancel(ctx), r, State{State: core.TicketCanceled}); err != nil {
				errs = append(errs, fmt.Errorf("canceling %s: %w", r, err))
			}
		}
		return fmt.Errorf("plan: %w; the %d tickets created before were canceled", errors.Join(errs...), len(created))
	}
	for _, i := range order {
		pt := p.Tickets[i]
		in := repo // the ticket's repository
		if pt.Repo != "" {
			in = pt.Repo
		}
		written := func(name string) string { // a key or a ref, as the ticket's repository writes it
			r, ok := refs[name]
			if !ok {
				r, _ = ParseRef(name)
			}
			if r.Provider == "gh" && r.Repo == in {
				return "#" + strconv.Itoa(r.Number)
			}
			return r.String()
		}
		body := replaceKeys(pt.Body, func(key string) (string, bool) {
			if _, ok := refs[key]; ok {
				return written(key), true
			}
			return "", false
		})
		var deps []string
		for _, group := range pt.dependencies() {
			if len(group.keys) == 0 {
				continue
			}
			var needs []string
			for _, n := range group.keys {
				needs = append(needs, written(n))
			}
			own, at, found := dependencyLine(body, group.prefix)
			for _, item := range own {
				if isTicketRef(item) {
					needs = append(needs, item)
				}
			}
			line := group.prefix + " " + strings.Join(oncePerTicket(needs, in), ", ")
			if found {
				lines := strings.Split(body, "\n")
				lines[at] = line
				body = strings.Join(lines, "\n")
			} else {
				deps = append(deps, line)
			}
		}
		if pt.Parent != "" && !strings.Contains(body, "- Parent:") {
			deps = append(deps, "- Parent: "+written(pt.Parent))
		}
		if len(deps) > 0 {
			body = withDependencies(body, deps)
		}
		child, exists := refs[pt.Key]
		if !exists {
			if identity != "" {
				body += "\n" + splitMarker(identity, pt.Key) + "\n"
			}
			tk, err := t.Create(ctx, Draft{Repo: in, Title: pt.Title, Body: body, Labels: pt.Labels})
			if err != nil {
				return nil, undo(err)
			}
			child = tk.Ref
			refs[pt.Key], created = child, append(created, child)
		}
		if save != nil {
			if err := save(refs); err != nil {
				return nil, err
			}
		}
		if pt.Parent != "" {
			parent := refs[pt.Parent]
			if parent.Provider == "" {
				parent, _ = ParseRef(pt.Parent)
			}
			if err := t.Link(ctx, parent, Link{Kind: LinkChild, Child: child}); err != nil {
				return nil, undo(err)
			}
		}
	}
	return refs, nil
}

// planKeyRef is a #key outside a word: not followed by a letter, digit, _ or -.
var planKeyRef = regexp.MustCompile(`#([a-z][a-z0-9-]*)([^A-Za-z0-9_-]|$)`)

// replaceKeys replaces each #key that with knows, outside fenced code blocks.
func replaceKeys(body string, with func(key string) (string, bool)) string {
	parts := strings.Split(body, "```")
	for i := 0; i < len(parts); i += 2 { // even parts are outside the fences
		parts[i] = planKeyRef.ReplaceAllStringFunc(parts[i], func(m string) string {
			sub := planKeyRef.FindStringSubmatch(m)
			if ref, ok := with(sub[1]); ok {
				return ref + sub[2]
			}
			return m
		})
	}
	return strings.Join(parts, "```")
}

type planDependency struct {
	prefix string
	keys   []string
}

func (pt PlanTicket) dependencies() []planDependency {
	return []planDependency{{"- Needs:", pt.Needs}, {"- Soft needs:", pt.SoftNeeds}}
}

// dependencyLine finds the first dependency list outside code blocks.
func dependencyLine(body, prefix string) (items []string, at int, found bool) {
	fenced := false
	for i, line := range strings.Split(body, "\n") {
		text := strings.TrimSpace(line)
		if strings.HasPrefix(text, "```") {
			fenced = !fenced
			continue
		}
		rest, ok := strings.CutPrefix(text, prefix)
		if fenced || !ok {
			continue
		}
		for _, item := range strings.Split(rest, ",") {
			if item = strings.TrimSpace(item); item != "" {
				items = append(items, item)
			}
		}
		return items, i, true
	}
	return nil, 0, false
}

// isTicketRef reports whether a Needs item is a ticket reference.
func isTicketRef(item string) bool {
	if ghItem.MatchString(item) {
		return true
	}
	_, err := ParseRef(item) // lin:KEY-n, jira:KEY-n
	return err == nil
}

// oncePerTicket returns the items in their first order, without an item that
// names the same ticket as an item before it, in whatever form.
func oncePerTicket(items []string, repo string) []string {
	var out, seen []string
	for _, item := range items {
		if t := resolved(item, repo); !slices.Contains(seen, t) {
			out, seen = append(out, item), append(seen, t)
		}
	}
	return out
}

// ghItem is a GitHub ticket reference as a Needs line writes it: #n, repo#n,
// owner/repo#n or gh:owner/repo#n.
var ghItem = regexp.MustCompile(`^(?:gh:)?(?:(?:([A-Za-z0-9-]+)/)?([A-Za-z0-9._-]+))?#(\d+)$`)

// resolved returns the ticket a Needs item names, resolved against repo as
// the standard reads a Needs line; an item it cannot resolve is its own.
func resolved(item, repo string) string {
	m := ghItem.FindStringSubmatch(item)
	if m == nil {
		return item // lin:KEY-n and jira:KEY-n name one ticket in one form
	}
	owner, name, n := m[1], m[2], m[3]
	ownOwner, ownName, _ := strings.Cut(repo, "/")
	if name == "" {
		name = ownName
	}
	if owner == "" {
		owner = ownOwner
	}
	return "gh:" + owner + "/" + name + "#" + n
}

// withDependencies adds lines to the body's Dependencies section, which is
// added when there is none.
func withDependencies(body string, lines []string) string {
	body = strings.TrimRight(body, "\n")
	const heading = "## Dependencies"
	if i := strings.Index(body, heading); i >= 0 {
		at := i + len(heading)
		return body[:at] + "\n\n" + strings.Join(lines, "\n") + body[at:] + "\n"
	}
	return body + "\n\n" + heading + "\n\n" + strings.Join(lines, "\n") + "\n"
}

// validatePlan checks keys, needs and parents, and returns the order to
// create the tickets in: each after what it needs and its parent.
func validatePlan(ctx context.Context, t Creator, p Plan) ([]int, error) {
	index := map[string]int{}
	for i, pt := range p.Tickets {
		switch {
		case !planKey.MatchString(pt.Key):
			return nil, fmt.Errorf("plan: ticket %d: the key %q is not lower-case letters, digits and dashes", i+1, pt.Key)
		case pt.Title == "":
			return nil, fmt.Errorf("plan: %s has no title", pt.Key)
		}
		if _, dup := index[pt.Key]; dup {
			return nil, fmt.Errorf("plan: the key %s is used twice", pt.Key)
		}
		index[pt.Key] = i
	}
	after := make([][]int, len(p.Tickets)) // ticket → the plan's tickets it comes after
	for i, pt := range p.Tickets {
		for _, group := range pt.dependencies() {
			own, _, _ := dependencyLine(pt.Body, group.prefix)
			for _, item := range own {
				key, isKey := strings.CutPrefix(item, "#")
				_, inPlan := index[key]
				if item == "none" || isKey && inPlan || isTicketRef(item) || slices.Contains(group.keys, item) {
					continue
				}
				return nil, fmt.Errorf("plan: the %s line of %s names %q, which is no #key of the plan and no ticket: write it as #key or name it in needs", strings.TrimSuffix(strings.TrimPrefix(group.prefix, "- "), ":"), pt.Key, item)
			}
		}
		names := slices.Concat(pt.Needs, pt.SoftNeeds)
		if pt.Parent != "" {
			names = append(names, pt.Parent)
		}
		for _, name := range names {
			if j, ok := index[name]; ok {
				after[i] = append(after[i], j)
				continue
			}
			ref, err := ParseRef(name)
			if err != nil {
				return nil, fmt.Errorf("plan: %s names %q, which is no key of the plan and no ticket", pt.Key, name)
			}
			existing, err := t.Get(ctx, ref)
			if errors.Is(err, ErrNotFound) {
				return nil, fmt.Errorf("plan: %s names %s, which does not exist", pt.Key, ref)
			}
			if err != nil {
				return nil, err
			}
			if existing.State.State == core.TicketCanceled || existing.ClosedAs == "not_planned" {
				return nil, fmt.Errorf("plan: %s names %s, which is canceled", pt.Key, ref)
			}
		}
	}
	order, err := createOrder(p, after)
	if err != nil {
		return nil, err
	}
	// A body may name only keys created before it: their refs are known then.
	pos := map[string]int{}
	for at, i := range order {
		pos[p.Tickets[i].Key] = at
	}
	for at, i := range order {
		var bad error
		replaceKeys(p.Tickets[i].Body, func(key string) (string, bool) {
			if j, ok := pos[key]; ok && j >= at && bad == nil {
				bad = fmt.Errorf("plan: %s mentions #%s, which is created after it: make it a need", p.Tickets[i].Key, key)
			}
			return "", false
		})
		if bad != nil {
			return nil, bad
		}
	}
	return order, nil
}

// createOrder orders the tickets after what they need and their parent.
func createOrder(p Plan, after [][]int) ([]int, error) {
	var order []int
	mark := make([]int, len(p.Tickets)) // 1 visiting, 2 done
	var visit func(i int, path []string) error
	visit = func(i int, path []string) error {
		switch mark[i] {
		case 1:
			return fmt.Errorf("plan: a cycle: %s", strings.Join(append(path, p.Tickets[i].Key), " → "))
		case 2:
			return nil
		}
		mark[i] = 1
		for _, j := range after[i] {
			if err := visit(j, append(path, p.Tickets[i].Key)); err != nil {
				return err
			}
		}
		mark[i] = 2
		order = append(order, i)
		return nil
	}
	for i := range p.Tickets {
		if err := visit(i, nil); err != nil {
			return nil, err
		}
	}
	return order, nil
}
