package tickets_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// sizeLabels returns the issue's size: labels.
func (f *syncFixture) sizeLabels(n int) []string {
	return slices.DeleteFunc(slices.Clone(f.gh.Issue(n).Labels), func(l string) bool {
		return !strings.HasPrefix(l, "size:")
	})
}

func TestATicketAnAgentFilesTakesItsTablesSizeAtAdmission(t *testing.T) {
	t.Parallel()
	f := newSync(t, "alex")
	parent := f.gh.Seed("Parent", conforming, "alex")
	f.gh.SetPermission("alex", "write")
	f.run(t)
	child := f.gh.Seed("Found while working", conforming, "alex") // the table says S
	refs := []tickets.Ref{{Provider: "gh", Repo: githubtest.Repo, Number: child}}
	if err := f.sync.Created(ctx, "agent:implementer-2", refs, ref(parent)); err != nil {
		t.Fatalf("Created: %v", err)
	}
	if tk := f.ticket(t, child); tk.State != core.TicketReady || tk.Size != "S" {
		t.Fatalf("ticket = %s of size %q, want ready of size S", tk.State, tk.Size)
	}
	f.run(t)
	if got := f.sizeLabels(child); !slices.Equal(got, []string{"size:S"}) {
		t.Fatalf("size labels = %v, want [size:S]", got)
	}
}
