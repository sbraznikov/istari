package slack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// The accounts the Slack tokens have in the secret store, under the service
// Service (spec section 6, step 4).
const (
	Service         = "istari"
	AccountAppToken = "slack-app-token"
	AccountBotToken = "slack-bot-token"
)

// ErrNoSecret is the error of Keychain.Get when the secret store holds no
// secret for the account.
var ErrNoSecret = errors.New("slack: no token in the secret store")

// Keychain is the system secret store (spec sections 6 and 11): the macOS
// keychain through the security tool, the Linux Secret Service through
// secret-tool. A secret goes to the tool on stdin and never on the command
// line, where other users of the machine could see it.
type Keychain struct {
	GOOS string // the system whose tool to call; "": runtime.GOOS
}

// Set stores secret for account, in place of a secret stored before.
func (k Keychain) Set(ctx context.Context, account, secret string) error {
	switch k.goos() {
	case "darwin":
		// security -i reads its commands from stdin. A quote, a backslash or a
		// line break would end the quoted password early; Slack tokens have none.
		if strings.ContainsAny(secret, "\"\\\n\r") {
			return fmt.Errorf("slack: store %s: the token has a quote, a backslash or a line break; copy the token from Slack again", account)
		}
		cmd := fmt.Sprintf("add-generic-password -U -s %q -a %q -l %q -w \"%s\"\n", Service, account, Service+" "+account, secret)
		if _, err := run(ctx, cmd, "security", "-i"); err != nil {
			// Not the tool's stderr: it can echo the command line, which holds the token.
			return fmt.Errorf("slack: store %s: security -i failed; check that the login keychain is unlocked", account)
		}
		// security -i can exit 0 when a command in it fails: read the secret back.
		got, err := k.Get(ctx, account)
		if err != nil {
			return err
		}
		if got != secret {
			return fmt.Errorf("slack: store %s: the keychain did not keep the token; check that the login keychain is unlocked", account)
		}
		return nil
	case "linux":
		_, err := run(ctx, secret, "secret-tool", "store", "--label="+Service+" "+account, "service", Service, "account", account)
		return err
	default:
		return k.unsupported()
	}
}

// Get returns the secret stored for account, or ErrNoSecret.
func (k Keychain) Get(ctx context.Context, account string) (string, error) {
	var out []byte
	var err error
	var exit *exec.ExitError
	switch k.goos() {
	case "darwin":
		out, err = run(ctx, "", "security", "find-generic-password", "-s", Service, "-a", account, "-w")
		if errors.As(err, &exit) && exit.ExitCode() == 44 { // errSecItemNotFound
			return "", ErrNoSecret
		}
	case "linux":
		out, err = run(ctx, "", "secret-tool", "lookup", "service", Service, "account", account)
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
			return "", ErrNoSecret
		}
	default:
		return "", k.unsupported()
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

// Token resolves a token value of [slack] (spec section 12): "env:NAME" reads
// the environment variable NAME, an empty value reads the secret store under
// account, any other value is the token itself.
func Token(ctx context.Context, value, account string, k Keychain) (string, error) {
	if name, ok := strings.CutPrefix(value, "env:"); ok {
		if v := os.Getenv(name); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("slack: %s: the environment variable %s is empty; set it, or leave the token empty in [slack] to read the secret store", account, name)
	}
	if value != "" {
		return value, nil
	}
	secret, err := k.Get(ctx, account)
	if errors.Is(err, ErrNoSecret) {
		return "", fmt.Errorf("slack: %s: run istari slack setup: %w", account, err)
	}
	return secret, err
}

func (k Keychain) goos() string {
	if k.GOOS == "" {
		return runtime.GOOS
	}
	return k.GOOS
}

func (k Keychain) unsupported() error {
	return fmt.Errorf("slack: no secret store on %s; set app_token and bot_token in [slack] as env:NAME", k.goos())
}

// run starts the tool with stdin and returns its stdout. The error holds the
// tool's stderr, but not stdin.
func run(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("slack: %s %s: %s: %w", name, args[0], strings.TrimSpace(stderr.String()), err)
	}
	return stdout.Bytes(), nil
}
