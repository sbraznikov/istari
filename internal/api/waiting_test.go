package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
)

// failingGets is a store whose Get of one record fails with err.
type failingGets struct {
	store.Store
	kind, id string
	err      error
}

func (f failingGets) Get(ctx context.Context, kind, id string) (store.Record, error) {
	if kind == f.kind && id == f.id {
		return store.Record{}, f.err
	}
	return f.Store.Get(ctx, kind, id)
}

const (
	dependent = "gh:acme/web#1"
	need      = "gh:acme/web#2"
)

// heldOnNeed is a store with ticket #1 held on waiting_dependency for #2;
// with needExists, #2 is in the store too.
func heldOnNeed(t *testing.T, needExists bool) store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	k := core.NewTickets(s, core.TicketOptions{})
	refs := []string{dependent}
	if needExists {
		refs = append(refs, need)
	}
	for _, ref := range refs {
		if _, err := k.Create(ctx, "human:alex", ref, "web"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := k.SetNeeds(ctx, "system", dependent, []string{need}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := k.SetHold(ctx, "system", dependent, "waiting_dependency"); err != nil {
		t.Fatal(err)
	}
	return s
}

// post sends the operation op with body to srv and returns the status and
// the response body.
func post(t *testing.T, srv *api.Server, op, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/"+op, strings.NewReader(body)))
	return rec.Code, rec.Body.String()
}

func newServer(t *testing.T, s store.Store) *api.Server {
	t.Helper()
	srv := api.NewServer(s, api.ServerOptions{})
	t.Cleanup(srv.Close)
	return srv
}

func TestATicketWhoseNeedIsNotInTheStoreWaitsForThatNeed(t *testing.T) {
	t.Parallel()
	srv := newServer(t, heldOnNeed(t, false))
	code, body := post(t, srv, "ticket.show", `{"ref":"`+dependent+`"}`)
	if code != http.StatusOK {
		t.Fatalf("ticket.show: status %d: %s", code, body)
	}
	var shown struct{ Waiting string }
	if err := json.Unmarshal([]byte(body), &shown); err != nil {
		t.Fatal(err)
	}
	if want := "hold: waiting_dependency (#2)"; shown.Waiting != want {
		t.Fatalf("the dependent ticket waits for %q, want %q", shown.Waiting, want)
	}
}

func TestAStoreErrorOnANeedFailsTicketListAndTicketShow(t *testing.T) {
	t.Parallel()
	failure := errors.New("disk I/O error")
	srv := newServer(t, failingGets{Store: heldOnNeed(t, true), kind: "ticket", id: need, err: failure})
	for _, c := range []struct{ op, body string }{
		{"ticket.list", `{}`},
		{"ticket.show", `{"ref":"` + dependent + `"}`},
	} {
		code, body := post(t, srv, c.op, c.body)
		if code != http.StatusInternalServerError || !strings.Contains(body, failure.Error()) {
			t.Fatalf("%s with a failing store: status %d, body %s; want %d with %q", c.op, code, body, http.StatusInternalServerError, failure)
		}
	}
}
