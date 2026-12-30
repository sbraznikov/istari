package journal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
)

// Reply is an answer to one of a ticket's open questions (spec section 4.6).
type Reply struct {
	Status         string
	FormatRecovery bool
	// Question is the id of the question it answers. Empty: the open
	// question whose id the text names, else the oldest open one.
	Question string
	Actor    string // who answered
	Text     string // the answer verbatim
	Link     string // where it was given
	// Comment is the tracker comment it was given in: it answers only a
	// question posted before it. 0: not a comment, any open question.
	Comment int64
	// Rejected marks a rejection of the spec change that the question asks
	// to approve; Text is the reason (spec 4.3). A rejection does not lift
	// the hold: the caller starts the replan first.
	Rejected bool
}

// SpecApproval begins the text of the question that asks the owner to
// approve the spec change of a plan (spec 4.3).
const SpecApproval = "spec approval: "

// ErrNoOpenQuestion is the answer to a ticket that has no open question.
var ErrNoOpenQuestion = errors.New("journal: the ticket has no open question")

// Answer records r as the answer entry of one of the ticket's open
// questions and returns the entry. The answer to the last open question
// lifts a needs_input hold in holds.
func (j *Journal) Answer(ctx context.Context, holds *core.Tickets, ref tickets.Ref, r Reply) (Entry, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entries, err := j.Stored(ctx, ref)
	if err != nil {
		return Entry{}, err
	}
	all := openQuestions(entries, 0)
	open := openQuestions(entries, r.Comment)
	if len(open) == 0 {
		return Entry{}, ErrNoOpenQuestion
	}
	id := r.Question
	switch {
	case id != "":
		if !slices.Contains(open, id) {
			return Entry{}, &core.Error{Code: core.CodeInvalidState, Message: fmt.Sprintf("%s is not an open question of %s; open: %s", id, ref, strings.Join(open, ", "))}
		}
	default:
		id = open[0]
		for _, q := range open {
			if names(r.Text, q) {
				id = q
				break
			}
		}
	}
	for _, q := range entries {
		if q.Kind != Question || q.ID != id {
			continue
		}
		if q.Route != "" && r.Actor != "human:"+q.Recipient && (q.Route != "format" || r.Actor != "system" || !r.FormatRecovery) {
			return Entry{}, &core.Error{Code: core.CodeInvalidState, Message: "only the assigned recipient can answer this request"}
		}
		if q.Cases != nil && (r.Status == "" || r.Status == "decision") {
			if err := checkDecisions(*q.Cases, r.Text); err != nil {
				if r.Comment != 0 {
					return Entry{}, ErrNoOpenQuestion
				}
				return Entry{}, err
			}
		}
	}
	switch r.Status {
	case "", "decision":
	case "interim", "proposal":
		if r.Rejected {
			return Entry{}, fmt.Errorf("a rejection must be final")
		}
		e := Entry{Kind: Note, Actor: r.Actor, Text: fmt.Sprintf("[%s] %s — %s", r.Status, id, r.Text)}
		return e, j.append(ctx, ref, e)
	default:
		return Entry{}, fmt.Errorf("unknown reply status")
	}
	if r.Rejected && !specApproval(entries, id) {
		return Entry{}, &core.Error{Code: core.CodeInvalidState, Message: fmt.Sprintf("%s of %s is not a spec approval: --reject rejects only a spec change; answer the question with a text instead", id, ref)}
	}
	e := Entry{Kind: Answer, Actor: r.Actor, ID: id, Text: r.Text, Link: r.Link, Rejected: r.Rejected}
	if err := j.append(ctx, ref, e); err != nil {
		return Entry{}, err
	}
	if len(all) > 1 || r.Rejected {
		return e, nil
	}
	if pending := PendingSplit(entries); pending != nil {
		tk, err := holds.Get(ctx, ref.String())
		if err != nil {
			return e, err
		}
		if !pending.At.Before(tk.ReopenedAt) {
			return e, nil
		}
	}
	return e, liftNeedsInput(ctx, holds, r.Actor, ref.String())
}

// liftNeedsInput clears the ticket's hold when it is needs_input: the last
// open question has its answer (spec section 4.6). A hold of another reason
// stays.
func liftNeedsInput(ctx context.Context, holds *core.Tickets, actor, ref string) error {
	tk, err := holds.Get(ctx, ref)
	if err != nil || tk.Hold != needsInput {
		return err
	}
	_, err = holds.ClearHold(ctx, actor, ref, needsInput)
	var ce *core.Error
	if errors.As(err, &ce) && ce.Code == core.CodeInvalidState {
		return nil // lifted, or held for another reason, since it was read
	}
	return err
}

const needsInput = "needs_input"

// AnswerComment takes a trusted member's comment on the ticket as the answer
// to an open question (SyncOptions.Answer) and tells whether it did. A
// comment with a journal marker is istari's, or a copy of it: never an
// answer.
func (j *Journal) AnswerComment(ctx context.Context, holds *core.Tickets, ref tickets.Ref, c tickets.Comment) (bool, error) {
	if c.Own || strings.Contains(c.Body, markerStart) {
		return false, nil
	}
	_, err := j.Answer(ctx, holds, ref, Reply{Actor: "human:" + c.Author, Text: c.Body, Link: c.URL, Comment: c.ID})
	if errors.Is(err, ErrNoOpenQuestion) {
		return false, nil
	}
	return err == nil, err
}

// openQuestions returns the ids of the questions without an answer, oldest
// first; with before set, only those posted as a comment older than it.
func openQuestions(entries []Entry, before int64) []string {
	answered := map[string]bool{}
	for _, e := range entries {
		if e.Kind == Answer {
			answered[e.ID] = true
		}
	}
	var open []string
	for _, e := range entries {
		if e.Kind == Question && !answered[e.ID] && !slices.Contains(open, e.ID) && (before == 0 || e.Comment < before) {
			open = append(open, e.ID)
		}
	}
	return open
}

// specApproval tells whether the question id asks for the spec approval.
func specApproval(entries []Entry, id string) bool {
	return slices.ContainsFunc(entries, func(e Entry) bool {
		return e.Kind == Question && e.ID == id && strings.HasPrefix(e.Text, SpecApproval)
	})
}

// names tells whether text names the id as a word of its own: r_1-q1 is not
// named by r_1-q10.
func names(text, id string) bool {
	for i := 0; ; {
		k := strings.Index(text[i:], id)
		if k < 0 {
			return false
		}
		start, end := i+k, i+k+len(id)
		if (start == 0 || !idByte(text[start-1])) && (end == len(text) || !idByte(text[end])) {
			return true
		}
		i = start + 1
	}
}

func idByte(b byte) bool {
	return b == '_' || b == '-' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// checkDecisions requires one explicit answer for each blocked variant.
func checkDecisions(cases map[string]string, text string) error {
	seen := map[string]bool{}
	for line := range strings.SplitSeq(text, "\n") {
		id, decision, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || cases[id] == "" {
			continue
		}
		if seen[id] || strings.TrimSpace(decision) == "" {
			return &core.Error{Code: core.CodeInvalidState, Message: "write one ID=decision per line for " + id}
		}
		seen[id] = true
	}
	for id := range cases {
		if !seen[id] {
			return &core.Error{Code: core.CodeInvalidState, Message: "missing ID=decision for " + id}
		}
	}
	return nil
}
