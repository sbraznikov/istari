// Package slack connects to Slack: Socket Mode, Block Kit and thread sync (spec section 13).
// It holds the app manifest, a small Slack Web API client and the system secret store
// for the tokens that istari slack setup uses (spec section 6). Gateway keeps the
// Socket Mode connection and connects again after it drops; Outbox is the send
// queue, where messages wait while Slack is unavailable (spec section 6).
package slack
