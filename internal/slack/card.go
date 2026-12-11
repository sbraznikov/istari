package slack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/vcs"
)

// card is the ticket card, the root message of the ticket thread (spec
// section 6, "What goes where"): stage, size, priority, PR, CI and cost.
type card struct {
	ticket core.Ticket
	parent string      // the ticket a split made this one of; "": none
	pr     vcs.Tracked // Number 0: no pull request yet
	cost   float64     // USD, of the ticket's runs
}

// readCard reads what the card of ticket ref shows from the records of the store.
func readCard(ctx context.Context, st store.Store, ref string) (card, error) {
	var c card
	var err error
	machine := core.NewTickets(st, core.TicketOptions{})
	if c.ticket, err = machine.Get(ctx, ref); err != nil {
		return card{}, err
	}
	all, err := machine.List(ctx)
	if err != nil {
		return card{}, err
	}
	for _, t := range all {
		if slices.Contains(t.Children, ref) {
			c.parent = t.Ref
		}
	}
	c.pr, err = vcs.NewWatcher(nil, st, vcs.WatcherOptions{}).PullRequestOf(ctx, ref)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return card{}, err
	}
	runs, err := runner.NewRuns(st, nil, nil).List(ctx)
	if err != nil {
		return card{}, err
	}
	for _, r := range runs {
		if r.Ticket == ref {
			// A run that still goes on has only its estimate (as in istari top).
			c.cost += cmp.Or(r.Usage.CostUSD, r.Estimate.CostUSD)
		}
	}
	return c, nil
}

// text is the card in Slack mrkdwn.
func (c card) text() string {
	t := c.ticket
	var b strings.Builder
	title := t.Ref
	if t.URL != "" {
		title = link(t.URL, t.Ref)
	}
	fmt.Fprintf(&b, "*%s* %s\n", title, t.Title)
	stage := string(t.State)
	if t.Hold != "" {
		stage += " (on hold: " + t.Hold + ")"
	}
	fmt.Fprintf(&b, "Stage: %s · Size: %s · Priority: %s\n", stage, cmp.Or(t.Size, "—"), cmp.Or(t.Priority, core.DefaultPriority))
	pr, ci := "—", "—"
	if c.pr.Number != 0 {
		pr = link(c.pr.URL, fmt.Sprintf("#%d", c.pr.Number))
		ci = cmp.Or(c.pr.Checks, "—")
	}
	fmt.Fprintf(&b, "PR: %s · CI: %s · Cost: $%.2f", pr, ci, c.cost)
	// A finished ticket's card gets the outcome; the thread stays as the archive (spec section 6, Rules).
	switch {
	case t.State == core.TicketDone && c.pr.Number != 0:
		fmt.Fprintf(&b, "\nOutcome: done, merged %s", pr)
	case t.State.Finished():
		fmt.Fprintf(&b, "\nOutcome: %s", t.State)
	}
	if c.parent != "" {
		fmt.Fprintf(&b, "\nParent: %s", ThreadLink(c.parent))
	}
	if len(t.Children) > 0 {
		var links []string
		for _, child := range t.Children {
			links = append(links, ThreadLink(child))
		}
		fmt.Fprintf(&b, "\nChildren: %s", strings.Join(links, ", "))
	}
	return b.String()
}

// links are the threads the card links to: its parent and its children.
func (c card) links() []string {
	var links []string
	if c.parent != "" {
		links = append(links, c.parent)
	}
	return append(links, c.ticket.Children...)
}

// link is a Slack mrkdwn link; without url it is the text alone.
func link(url, text string) string {
	if url == "" {
		return text
	}
	return "<" + url + "|" + text + ">"
}
