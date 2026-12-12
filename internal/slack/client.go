package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// DefaultBaseURL is the address of the Slack Web API.
const DefaultBaseURL = "https://slack.com/api"

// Options configure a Client.
type Options struct {
	BaseURL    string       // "": DefaultBaseURL
	HTTPClient *http.Client // nil: http.DefaultClient
}

// Client is a small Slack Web API client: the methods istari slack setup
// needs (spec section 6). Each call takes the token it acts with, because
// setup checks two tokens.
type Client struct {
	base string
	http *http.Client
}

// New returns a client; it fills the defaults of opts.
func New(opts Options) *Client {
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultBaseURL
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	return &Client{base: strings.TrimSuffix(opts.BaseURL, "/"), http: opts.HTTPClient}
}

// Error is an answer of Slack with "ok": false. Code is Slack's error code,
// for example invalid_auth. It never holds the token.
type Error struct {
	Method string
	Code   string
}

func (e *Error) Error() string {
	return fmt.Sprintf("slack: %s: %s", e.Method, e.Code)
}

// Identity is what auth.test says about a token.
type Identity struct {
	Team   string
	TeamID string
	User   string
	UserID string
	Scopes []string // the scopes Slack granted to the token, from X-OAuth-Scopes
}

// AuthTest checks token with auth.test (spec section 6, step 4).
func (c *Client) AuthTest(ctx context.Context, token string) (Identity, error) {
	var out struct {
		Team   string `json:"team"`
		TeamID string `json:"team_id"`
		User   string `json:"user"`
		UserID string `json:"user_id"`
	}
	header, err := c.do(ctx, token, "auth.test", nil, &out)
	if err != nil {
		return Identity{}, err
	}
	var scopes []string
	for s := range strings.SplitSeq(header.Get("X-OAuth-Scopes"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	return Identity{Team: out.Team, TeamID: out.TeamID, User: out.User, UserID: out.UserID, Scopes: scopes}, nil
}

// ConnectionsOpen asks apps.connections.open for a Socket Mode address: only
// an app token with connections:write gets one. The address is single-use and
// holds a ticket that opens the connection, so it is a secret like the token.
func (c *Client) ConnectionsOpen(ctx context.Context, appToken string) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, appToken, "apps.connections.open", nil, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// PostMessage posts m with chat.postMessage and returns the ts Slack gave it.
// A set m.ThreadTS makes it a reply in that thread; a set m.Username posts it
// under that name (chat:write.customize, spec section 6). m.TS is not used.
func (c *Client) PostMessage(ctx context.Context, token string, m Message) (string, error) {
	form := url.Values{"channel": {m.Channel}, "text": {m.Text}}
	if m.ClientID != "" {
		form.Set("client_msg_id", m.ClientID)
	}
	if m.ThreadTS != "" {
		form.Set("thread_ts", m.ThreadTS)
	}
	if m.Username != "" {
		form.Set("username", m.Username)
	}
	var out struct {
		TS string `json:"ts"`
	}
	if err := c.call(ctx, token, "chat.postMessage", form, &out); err != nil {
		return "", err
	}
	return out.TS, nil
}

// FindMessage recovers the timestamp of a post with m.ClientID after an
// uncertain send. It reads all pages; an unavailable history stops the send.
func (c *Client) FindMessage(ctx context.Context, token string, m Message) (string, error) {
	form := url.Values{"channel": {m.Channel}, "limit": {"100"}}
	for {
		var out struct {
			Messages []struct {
				ClientID string `json:"client_msg_id"`
				TS       string `json:"ts"`
			} `json:"messages"`
			Meta struct {
				Next string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.call(ctx, token, "conversations.history", form, &out); err != nil {
			return "", err
		}
		for _, posted := range out.Messages {
			if posted.ClientID == m.ClientID {
				return posted.TS, nil
			}
		}
		if out.Meta.Next == "" {
			return "", nil
		}
		form.Set("cursor", out.Meta.Next)
	}
}

// UpdateMessage replaces the text of the message m.TS in m.Channel with
// chat.update: istari edits a ticket card in place (spec section 6).
func (c *Client) UpdateMessage(ctx context.Context, token string, m Message) error {
	var out struct{}
	return c.call(ctx, token, "chat.update", url.Values{"channel": {m.Channel}, "ts": {m.TS}, "text": {m.Text}}, &out)
}

// Permalink returns the link to the message ts in channel, from chat.getPermalink.
func (c *Client) Permalink(ctx context.Context, token, channel, ts string) (string, error) {
	var out struct {
		Permalink string `json:"permalink"`
	}
	if err := c.call(ctx, token, "chat.getPermalink", url.Values{"channel": {channel}, "message_ts": {ts}}, &out); err != nil {
		return "", err
	}
	return out.Permalink, nil
}

// EnsureChannel makes the bot a member of the public channel name: it creates
// the channel, or joins it when the name is taken (spec section 6, "Who creates
// this and when"). A leading "#" is dropped. created reports whether the
// channel is new. A private channel the app is not a member of cannot be
// joined: the error tells the person to invite the app.
func (c *Client) EnsureChannel(ctx context.Context, token, name string) (id string, created bool, err error) {
	name = strings.TrimPrefix(name, "#")
	var made struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	err = c.call(ctx, token, "conversations.create", url.Values{"name": {name}, "is_private": {"false"}}, &made)
	if err == nil {
		return made.Channel.ID, true, nil
	}
	if se := (*Error)(nil); !errors.As(err, &se) || se.Code != "name_taken" {
		return "", false, err
	}
	ch, found, err := c.Channel(ctx, token, name)
	if err != nil {
		return "", false, err
	}
	if !found {
		return "", false, fmt.Errorf("slack: channel #%s exists, but the app cannot see it: it is private; invite the app to #%s in Slack and run istari slack setup again", name, name)
	}
	if ch.IsMember {
		return ch.ID, false, nil
	}
	var joined struct{}
	if err := c.call(ctx, token, "conversations.join", url.Values{"channel": {ch.ID}}, &joined); err != nil {
		return "", false, err
	}
	return ch.ID, false, nil
}

// Channel is a channel the bot can see, from conversations.list.
type Channel struct {
	ID       string `json:"id"`
	Name     string `json:"name"` // without "#"
	IsMember bool   `json:"is_member"`
}

// Channel looks for the channel name among the channels the bot can see,
// page by page; a leading "#" is dropped. found is false when the bot cannot
// see the channel: it does not exist, or it is private and the app is not in it.
func (c *Client) Channel(ctx context.Context, token, name string) (ch Channel, found bool, err error) {
	name = strings.TrimPrefix(name, "#")
	cursor := ""
	for {
		var page struct {
			Channels []Channel `json:"channels"`
			Meta     struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		form := url.Values{"types": {"public_channel,private_channel"}, "exclude_archived": {"true"}, "limit": {"200"}}
		if cursor != "" {
			form.Set("cursor", cursor)
		}
		if err := c.call(ctx, token, "conversations.list", form, &page); err != nil {
			return Channel{}, false, err
		}
		if i := slices.IndexFunc(page.Channels, func(ch Channel) bool { return ch.Name == name }); i >= 0 {
			return page.Channels[i], true, nil
		}
		if page.Meta.NextCursor == "" {
			return Channel{}, false, nil
		}
		cursor = page.Meta.NextCursor
	}
}

// SetPurpose sets the description of the channel id with conversations.setPurpose.
func (c *Client) SetPurpose(ctx context.Context, token, id, purpose string) error {
	var out struct{}
	return c.call(ctx, token, "conversations.setPurpose", url.Values{"channel": {id}, "purpose": {purpose}}, &out)
}

// Invite invites the user userID to the channel id with conversations.invite.
// A user who is in the channel already is not an error.
func (c *Client) Invite(ctx context.Context, token, id, userID string) error {
	var out struct{}
	err := c.call(ctx, token, "conversations.invite", url.Values{"channel": {id}, "users": {userID}}, &out)
	if se := (*Error)(nil); errors.As(err, &se) && se.Code == "already_in_channel" {
		return nil
	}
	return err
}

// UserID looks for the user handle among the users of the Slack workspace,
// page by page with users.list; a leading "@" is dropped. The handle matches
// the user name or the display name. found is false when no user has it.
func (c *Client) UserID(ctx context.Context, token, handle string) (id string, found bool, err error) {
	handle = strings.TrimPrefix(handle, "@")
	cursor := ""
	for {
		var page struct {
			Members []struct {
				ID      string `json:"id"`
				Name    string `json:"name"`
				Profile struct {
					DisplayName string `json:"display_name"`
				} `json:"profile"`
			} `json:"members"`
			Meta struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		form := url.Values{"limit": {"200"}}
		if cursor != "" {
			form.Set("cursor", cursor)
		}
		if err := c.call(ctx, token, "users.list", form, &page); err != nil {
			return "", false, err
		}
		for _, m := range page.Members {
			if m.Name == handle || m.Profile.DisplayName == handle {
				return m.ID, true, nil
			}
		}
		if page.Meta.NextCursor == "" {
			return "", false, nil
		}
		cursor = page.Meta.NextCursor
	}
}

// call posts form to the Web API method and decodes the answer into out. An
// answer with "ok": false is an *Error. No error text holds the token.
func (c *Client) call(ctx context.Context, token, method string, form url.Values, out any) error {
	_, err := c.do(ctx, token, method, form, out)
	return err
}

// do is call that also returns the HTTP header of Slack's answer.
func (c *Client) do(ctx context.Context, token, method string, form url.Values, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/"+method, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("slack: %s: %v", method, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("slack: %s: %v", method, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("slack: %s: HTTP %d", method, res.StatusCode)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("slack: %s: decode answer: %v", method, err)
	}
	var status struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, fmt.Errorf("slack: %s: decode answer: %v", method, err)
	}
	if !status.OK {
		return nil, &Error{Method: method, Code: status.Error}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("slack: %s: decode answer: %v", method, err)
	}
	return res.Header, nil
}
