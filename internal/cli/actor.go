package cli

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/tickets/github"
)

// actor is who acts in a request of cmd (spec section 2): --actor, then
// ISTARI_ACTOR, then human:<tracker login>. An agent's run (ISTARI_TOKEN)
// needs no login: the daemon puts the run's agent in the actor field. The
// lookup runs only for a command that sends an actor, and never falls back
// to the local user name: trust is a list of tracker logins (spec 4.5).
func (o *Options) actor(cmd *cobra.Command) (string, error) {
	return o.actorOf(cmd.Context(), cmd.Flags().Changed("actor"))
}

// actorOf is actor for a request outside a command, such as a decision in
// istari top; flagged reports whether --actor was given.
func (o *Options) actorOf(ctx context.Context, flagged bool) (string, error) {
	if flagged {
		return o.Actor, nil
	}
	if a := os.Getenv("ISTARI_ACTOR"); a != "" {
		return a, nil
	}
	if os.Getenv("ISTARI_TOKEN") != "" {
		return "", nil
	}
	login, err := github.Login(ctx)
	if err != nil {
		return "", fmt.Errorf("actor: no tracker login to act as; run `gh auth login`, pass --actor human:<login> or set ISTARI_ACTOR: %v", err)
	}
	return "human:" + login, nil
}
