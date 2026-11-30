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

func TestATicketWithAStoredSizeKeepsItAtAdmission(t *testing.T) {
	t.Parallel()
	f := newSync(t, "carol")
	n := f.gh.Seed("Add limits", conforming, "bob") // the table says S
	f.run(t)
	if _, err := f.tickets.SetSize(ctx, "agent:refiner-1", ref(n), "M"); err != nil {
		t.Fatal(err)
	}
	if err := f.sync.Ready(ctx, "carol", ref(n)); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if tk := f.ticket(t, n); tk.State != core.TicketReady || tk.Size != "M" {
		t.Fatalf("ticket = %s of size %q, want ready of size M", tk.State, tk.Size)
	}
	if got := f.sizeLabels(n); slices.Contains(got, "size:S") {
		t.Fatalf("size labels = %v, want no size:S", got)
	}
}

func TestATicketWithoutASizeInItsTableOrLabelsStaysWithoutOne(t *testing.T) {
	t.Parallel()
	f := newSync(t, "alex")
	n := f.gh.Seed("Add limits", strings.Replace(conforming, "| S |", "|  |", 1), "alex")
	f.run(t)
	if tk := f.ticket(t, n); tk.State != core.TicketNew || tk.Size != "" {
		t.Fatalf("ticket = %s of size %q, want new without a size", tk.State, tk.Size)
	}
	if got := f.sizeLabels(n); len(got) != 0 {
		t.Fatalf("size labels = %v, want none", got)
	}
}

func TestATicketATrustedMemberAdmitsByLabelTakesItsTablesSize(t *testing.T) {
	t.Parallel()
	f := newSync(t, "carol")
	n := f.gh.Seed("Add limits", conforming, "bob") // bob is not trusted, the table says S
	f.run(t)
	if tk := f.ticket(t, n); tk.State != core.TicketNew || tk.Size != "" {
		t.Fatalf("ticket = %s of size %q, want new without a size", tk.State, tk.Size)
	}
	f.gh.HumanSetLabels(n, "carol", "istari:ready")
	f.run(t)
	if tk := f.ticket(t, n); tk.State != core.TicketReady || tk.Size != "S" {
		t.Fatalf("ticket = %s of size %q, want ready of size S", tk.State, tk.Size)
	}
	f.run(t)
	if got := f.sizeLabels(n); !slices.Equal(got, []string{"size:S"}) {
		t.Fatalf("size labels = %v, want [size:S]", got)
	}
}
