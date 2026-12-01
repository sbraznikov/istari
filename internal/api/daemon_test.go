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

	// The daemon logs that it serves after its start: canceled before, the
	// start fails.
	want := "istari: the daemon serves on " + filepath.Join(dataDir, api.SocketName)
	logged := func() string {
		got, _ := os.ReadFile(filepath.Join(dataDir, "daemon.log")) // no file yet: nothing logged
		return string(got)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logged(), want); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("daemon.log = %q after 10s, want a line with %q; the daemon returned %v", logged(), want, <-done)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
