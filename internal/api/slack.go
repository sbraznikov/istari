package api

import (
	"context"
	"log"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/store"
)

// SlackOptions turn on the ticket threads in Slack (spec section 6).
type SlackOptions struct {
	Client   *slack.Client
	BotToken string
	// Projects are the channel names of each project by its name.
	Projects map[string]slack.ProjectChannels
}

// slackLoop runs the ticket threads: Threads queues the messages of new
// events, and the Outbox posts them.
type slackLoop struct {
	opts    SlackOptions
	store   store.Store
	outbox  *slack.Outbox
	threads *slack.Threads // nil until the channel ids are known
}

func newSlackLoop(st store.Store, opts SlackOptions) *slackLoop {
	return &slackLoop{opts: opts, store: st, outbox: slack.NewOutbox(slack.OutboxOptions{Store: st, Client: opts.Client, BotToken: opts.BotToken})}
}

// pass is one pass: it finds the channel ids once, then queues and posts. The
// daemon starts while Slack is unavailable: the next pass tries again.
func (l *slackLoop) pass(ctx context.Context) error {
	if l.threads == nil {
		ids, err := slack.ResolveChannels(ctx, l.opts.Client, l.opts.BotToken, l.opts.Projects)
		if err != nil {
			return err
		}
		l.threads = slack.NewThreads(slack.ThreadsOptions{Store: l.store, Outbox: l.outbox, Projects: ids})
	}
	if err := l.threads.Step(ctx); err != nil {
		return err
	}
	return l.outbox.Flush(ctx)
}

// slackInterval is the time between two passes of the Slack loop.
const slackInterval = 2 * time.Second

// RunSlack runs the Slack loop until ctx is canceled; a stepped daemon does
// not run it. It logs an error once, until the error changes or a pass
// succeeds.
func (s *Server) RunSlack(ctx context.Context) {
	if s.slack == nil {
		return
	}
	logged := ""
	t := time.NewTicker(slackInterval)
	defer t.Stop()
	for {
		err := s.slack.pass(ctx)
		switch {
		case err == nil:
			logged = ""
		case err.Error() != logged && ctx.Err() == nil:
			logged = err.Error()
			log.Printf("istari: slack: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) stepSlack(ctx context.Context) error {
	if s.slack == nil {
		return &core.Error{Code: core.CodeInvalidState, Message: "no Slack to step: Slack is off"}
	}
	return s.slack.pass(ctx)
}
