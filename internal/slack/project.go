package slack

import (
	"context"
	"fmt"
	"strings"
)

// ProjectChannels are the Slack channels and the owner of a project, as in
// the slack table of a [[project]] (spec section 12). Names may start with "#",
// the owner with "@".
type ProjectChannels struct {
	Project   string // the project name, for the descriptions
	Work      string // the work channel; "": none
	Decisions string // the decisions channel; "": none
	Owner     string // the Slack handle of the project owner; "": none
}

// ChannelSetup is what SetupProject did with one channel.
type ChannelSetup struct {
	Name    string `json:"name"` // with "#"
	ID      string `json:"id"`
	Created bool   `json:"created"` // false: the channel existed, and the app only joined it
}

// SetupProject connects the work and decisions channels of a project (spec
// section 6, "Who creates this and when"). A missing channel is created: it
// gets its description and the owner, and the work channel gets a short help
// message. An existing channel is joined and changes in no other way.
func SetupProject(ctx context.Context, c *Client, token string, p ProjectChannels) ([]ChannelSetup, error) {
	var done []ChannelSetup
	ownerID := ""
	for _, ch := range []struct{ name, purpose, help string }{
		{p.Work, fmt.Sprintf("Work of project %s: one thread per ticket, with its card and the results of its agents.", p.Project), workHelp},
		{p.Decisions, fmt.Sprintf("Decisions of project %s: what is waiting for a human, and the morning report.", p.Project), ""},
	} {
		name := "#" + strings.TrimPrefix(ch.name, "#")
		if ch.name == "" || (len(done) > 0 && done[0].Name == name) {
			continue
		}
		id, created, err := c.EnsureChannel(ctx, token, name)
		if err != nil {
			return done, fmt.Errorf("channel %s: %w", name, err)
		}
		done = append(done, ChannelSetup{Name: name, ID: id, Created: created})
		if !created {
			continue
		}
		if err := c.SetPurpose(ctx, token, id, ch.purpose); err != nil {
			return done, fmt.Errorf("channel %s: %w", name, err)
		}
		if p.Owner != "" && ownerID == "" {
			if ownerID, err = owner(ctx, c, token, p.Owner); err != nil {
				return done, err
			}
		}
		if ownerID != "" {
			if err := c.Invite(ctx, token, id, ownerID); err != nil {
				return done, fmt.Errorf("channel %s: invite the owner %s: %w", name, p.Owner, err)
			}
		}
		if ch.help != "" {
			if _, err := c.PostMessage(ctx, token, Message{Channel: id, Text: ch.help}); err != nil {
				return done, fmt.Errorf("channel %s: %w", name, err)
			}
		}
	}
	return done, nil
}

// owner returns the Slack user id of the owner handle.
func owner(ctx context.Context, c *Client, token, handle string) (string, error) {
	id, found, err := c.UserID(ctx, token, handle)
	if err != nil {
		return "", fmt.Errorf("owner %s: %w", handle, err)
	}
	if !found {
		return "", fmt.Errorf("owner %s: no user of the Slack workspace has this name; correct owner in the slack table of the project", handle)
	}
	return id, nil
}

// workHelp is the help message of a new work channel.
const workHelp = "This is the work channel of istari. Each ticket has one thread here: " +
	"its card is the root message, and the stage changes, the plan and the review result are the replies. " +
	"Reply in a thread to talk to the agents of that ticket. Write `@istari <assignment>` to give a new assignment."
