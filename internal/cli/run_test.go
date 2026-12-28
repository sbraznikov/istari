package cli_test

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestCheckpointHelpDescribesALocalRecoverySave(t *testing.T) {
	t.Parallel()
	code, out, errOut := run(t, "checkpoint", "--help")
	if code != cli.ExitOK || !strings.Contains(out, "local recovery snapshot") {
		t.Fatalf("checkpoint help = %d, %q, %q, want local recovery snapshot", code, out, errOut)
	}
}

func TestCycleCommandsSendPhaseIntentAndRenderIdentity(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and ISTARI_TOKEN.
	dir, err := os.MkdirTemp("", "icycle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(dir, "api.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request api.CycleRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		phase := strings.TrimPrefix(r.URL.Path, "/v1/cycle.")
		if request.Actor != "agent:implementer-1" || (phase == "green" && request.Cycle != "cycle-1") || r.Header.Get("Authorization") != "Bearer cycle-token" || r.Header.Get("Idempotency-Key") == "" {
			t.Errorf("cycle request = %+v, path %s, headers %v", request, r.URL.Path, r.Header)
		}
		if err := json.NewEncoder(w).Encode(journal.CycleEntry{Cycle: "cycle-1", Attempt: "attempt-1", Phase: phase, Baseline: "base-tree", Content: "test-tree", Result: "verified_red"}); err != nil {
			t.Error(err)
		}
	})}
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
		wg.Wait()
	})
	t.Setenv("ISTARI_SOCKET", socket)
	t.Setenv("ISTARI_TOKEN", "cycle-token")
	for _, args := range [][]string{{"cycle", "red"}, {"cycle", "green", "--cycle", "cycle-1", "--json"}} {
		code, out, errOut := run(t, append(args, "--actor", "agent:implementer-1", "--idempotency-key", "cycle-request")...)
		if code != cli.ExitOK || !strings.Contains(out, "cycle-1") || !strings.Contains(out, "attempt-1") || !strings.Contains(out, "verified_red") {
			t.Fatalf("cycle command = %d, %q, %q, want cycle identity and result", code, out, errOut)
		}
	}
}
