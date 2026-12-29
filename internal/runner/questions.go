package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// Questions writes an agent's questions and assumptions to the ticket
// journal (spec 4.6, 7.1): istari ask and istari assume.
type Questions struct {
	routing sync.Mutex
	journal *journal.Journal
	tickets *core.Tickets
}

// NewQuestions returns the writer of the agents' questions and assumptions.
func NewQuestions(j *journal.Journal, k *core.Tickets) *Questions {
	return &Questions{journal: j, tickets: k}
}

// Ask writes the agent's question verbatim with the id <run>-q<n> and holds
// the ticket needs_input until a human answers it. The caller ends the run.
func (q *Questions) Ask(ctx context.Context, run Run, text string) (journal.Entry, error) {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return journal.Entry{}, err
	}
	entries, err := q.journal.Stored(ctx, ref)
	if err != nil {
		return journal.Entry{}, err
	}
	return q.ask(ctx, run, ref, entries, text, journal.Entry{})
}

// QuestionSettings are the repository's [limits] for agent questions (spec
// 7.1, 7.7).
type QuestionSettings struct {
	Mode           string // decide or hold
	MaxAssumptions int    // assumptions per ticket; the next one leads to a hold
}

// Assume writes the agent's assumption verbatim (spec 7.1). In the
// questions mode hold an agent does not decide on its own: it asks.
func (q *Questions) Assume(ctx context.Context, run Run, text string, s QuestionSettings) (journal.Entry, error) {
	if s.Mode == "hold" {
		return journal.Entry{}, &core.Error{Code: core.CodeInvalidState, Message: "the questions mode of this repository is hold: an agent does not record assumptions; ask a human with istari ask instead"}
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return journal.Entry{}, err
	}
	entries, err := q.journal.Stored(ctx, ref)
	if err != nil {
		return journal.Entry{}, err
	}
	if len(journal.Assumptions(entries)) >= s.MaxAssumptions {
		// Beyond the limit a human decides, whatever the mode (spec 7.1).
		question := fmt.Sprintf("The ticket has the limit of assumptions (max_assumptions = %d): a human decides. Is this assumption correct? %s", s.MaxAssumptions, text)
		return q.ask(ctx, run, ref, entries, question, journal.Entry{})
	}
	e := journal.Entry{Kind: journal.Assumption, Actor: run.Agent(), Text: text}
	if err := q.journal.Append(ctx, ref, e); err != nil {
		return journal.Entry{}, err
	}
	return e, nil
}

// ask writes the question with the next id of the run and holds the ticket.
func (q *Questions) ask(ctx context.Context, run Run, ref tickets.Ref, entries []journal.Entry, text string, e journal.Entry) (journal.Entry, error) {
	prefix := run.ID + "-q"
	n := 1
	for _, e := range entries {
		if e.Kind == journal.Question && strings.HasPrefix(e.ID, prefix) {
			n++
		}
	}
	e.Kind, e.Actor, e.ID, e.Text = journal.Question, run.Agent(), fmt.Sprintf("%s%d", prefix, n), text
	if err := q.journal.Append(ctx, ref, e); err != nil {
		return journal.Entry{}, err
	}
	// A ticket held already keeps its hold: the question waits with it.
	_, err := q.tickets.SetHold(ctx, run.Agent(), run.Ticket, "needs_input")
	var ce *core.Error
	if errors.As(err, &ce) && ce.Code == core.CodeTicketHeld {
		err = nil
	}
	return e, err
}

// Route records one addressed question and keeps the original routing on retries.
func (q *Questions) Route(ctx context.Context, run Run, e journal.Entry) (journal.Entry, error) {
	q.routing.Lock()
	defer q.routing.Unlock()
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return journal.Entry{}, err
	}
	entries, err := q.journal.Stored(ctx, ref)
	if err != nil {
		return journal.Entry{}, err
	}
	for _, old := range entries {
		if old.Kind == journal.Question && strings.HasPrefix(old.ID, run.ID+"-q") && old.Route == e.Route && old.Text == e.Text && old.Evidence == e.Evidence {
			return old, nil
		}
	}
	return q.ask(ctx, run, ref, entries, e.Text, e)
}
