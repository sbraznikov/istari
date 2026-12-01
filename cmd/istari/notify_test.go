package main_test

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// inProgressWithZone adds a ticket in progress whose planner published a
// plan with the zone, as istari recover leaves it, and returns its ref.
func (h *humanMerge) inProgressWithZone(t *testing.T, zone ...string) string {
	t.Helper()
	n := h.gh.Seed("Use limits", "## Context\n\nUse the limits.\n", "alex", "istari:in_progress")
	ref := tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: n}
	body, err := journal.Render(journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", At: time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC),
		Plan: &journal.PlanEntry{Summary: "Use the limits", Zone: zone}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := github.New(github.Options{BaseURL: h.gh.URL, Token: h.gh.Token}).Comment(context.Background(), ref, body); err != nil {
		t.Fatal(err)
	}
	h.d.mustCLI(t, nil, "recover")
	return ref.String()
}

// notes returns the texts of the journal notes in the ticket's events.
func (d *daemon) notes(t *testing.T, ticket string) []string {
	t.Helper()
	r, err := d.client.Get("http://istari/v1/events?ticket=" + url.QueryEscape(ticket) + "&type=" + url.QueryEscape(journal.EventPrefix+string(journal.Note)))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var events []struct{ Payload journal.Entry }
	if err := json.NewDecoder(r.Body).Decode(&events); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range events {
		out = append(out, e.Payload.Text)
	}
	return out
}

func TestAHumansMergeThatSyncSeesFirstNotesTheMergedCommitsOnATicketInProgressWhoseZoneItTouched(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequest(t, "awaiting_approval", "Add the page", "Fix the page title")
	other := h.inProgressWithZone(t, "web/page.go")
	h.gh.SetPullFiles(h.pr, githubtest.File{Path: "web/page.go", Additions: 3})
	h.gh.HumanMerge(h.pr, "alex")
	h.gh.HumanClose(h.issue, "alex", "completed") // Closes #n, before the watch polls again
	h.d.mustCLI(t, nil, "sync")
	h.finished(t)
	var merged []string
	for _, n := range h.d.notes(t, other) {
		if strings.Contains(n, h.ref) {
			merged = append(merged, n)
		}
	}
	if len(merged) != 1 || !strings.Contains(merged[0], "Add the page") || !strings.Contains(merged[0], "Fix the page title") {
		t.Fatalf("%s has the notes %q, want one that names the merged commits of %s\n%s", other, merged, h.ref, h.evidence(t))
	}
}
