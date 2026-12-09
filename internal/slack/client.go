package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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
}

// AuthTest checks token with auth.test (spec section 6, step 4).
func (c *Client) AuthTest(ctx context.Context, token string) (Identity, error) {
	var out struct {
		Team   string `json:"team"`
		TeamID string `json:"team_id"`
		User   string `json:"user"`
		UserID string `json:"user_id"`
	}
	if err := c.call(ctx, token, "auth.test", nil, &out); err != nil {
		return Identity{}, err
	}
	return Identity{Team: out.Team, TeamID: out.TeamID, User: out.User, UserID: out.UserID}, nil
}

// ConnectionsOpen checks the app-level token with apps.connections.open: only
// an app token with connections:write gets a Socket Mode address. The address
// is not dialled here; the Socket Mode connection is the daemon's.
func (c *Client) ConnectionsOpen(ctx context.Context, appToken string) error {
	var out struct{}
	return c.call(ctx, appToken, "apps.connections.open", nil, &out)
}

// call posts form to the Web API method and decodes the answer into out. An
// answer with "ok": false is an *Error. No error text holds the token.
func (c *Client) call(ctx context.Context, token, method string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/"+method, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("slack: %s: %v", method, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("slack: %s: %v", method, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("slack: %s: HTTP %d", method, res.StatusCode)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil {
		return fmt.Errorf("slack: %s: decode answer: %v", method, err)
	}
	var status struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("slack: %s: decode answer: %v", method, err)
	}
	if !status.OK {
		return &Error{Method: method, Code: status.Error}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("slack: %s: decode answer: %v", method, err)
	}
	return nil
}
