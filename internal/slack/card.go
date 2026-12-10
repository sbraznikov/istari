package slack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
	pr     vcs.Tracked // Number 0: no pull request yet
	cost   float64     // USD, of the ticket's runs
}

// readCard reads what the card of ticket ref shows from the records of the store.
func readCard(ctx context.Context, st store.Store, ref string) (card, error) {
	var c card
	var err error
	if c.ticket, err = core.NewTickets(st, core.TicketOptions{}).Get(ctx, ref); err != nil {
		return card{}, err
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
	return b.String()
}

// link is a Slack mrkdwn link; without url it is the text alone.
func link(url, text string) string {
	if url == "" {
		return text
	}
	return "<" + url + "|" + text + ">"
}
