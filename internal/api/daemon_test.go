package api_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
)

// Not parallel: RunDaemon sends the standard logger to its log file while it
// runs.
func TestTheDaemonWritesItsLogToDaemonLogInTheDataDir(t *testing.T) {
	// A short path: the socket's path has a limit (api.SocketPath).
	dataDir, err := os.MkdirTemp("", "istari")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dataDir) }) //nolint:errcheck // a temp dir left behind does no harm
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- api.RunDaemon(ctx, api.DaemonOptions{DataDir: dataDir, Stepped: true}) }()
	socket := filepath.Join(dataDir, api.SocketName)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("no socket %s after 10s: %v", socket, <-done)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dataDir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "istari: the daemon serves on " + socket; !strings.Contains(string(got), want) {
		t.Errorf("daemon.log = %q, want a line with %q", got, want)
	}
}
