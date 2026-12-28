package runner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tickets/standard"
)

// RequireEvidence saves partial progress without completing or releasing the task.
func (p *PullRequests) RequireEvidence(ctx context.Context, run Run, ref tickets.Ref, body string, input *journal.CompletionEvidence) error {
	return p.cp.RequireEvidence(ctx, run, ref, body, input)
}

// RequireEvidence saves partial requirement evidence for a source commit.
func (c *Checkpoints) RequireEvidence(ctx context.Context, run Run, ref tickets.Ref, body string, input *journal.CompletionEvidence) error {
	head, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	entries, err := c.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	required := requirements(body, entries)
	record := journal.CompletionRecord{Task: run.Task, Requirements: required, CompletionEvidence: journal.CompletionEvidence{Head: head, Items: map[string]journal.ItemEvidence{}}}
	for _, entry := range slices.Backward(entries) {
		old := entry.Completion
		if old != nil && entry.Kind == journal.Note && old.Task == run.Task && old.Head == head && maps.Equal(old.Requirements, required) {
			maps.Copy(record.Items, old.Items)
			break
		}
	}
	if input != nil {
		if input.Head != head {
			return &core.Error{Code: core.CodeInvalidState, Message: "stale evidence. Check the work and submit evidence for " + head}
		}
		changed := false
		for key, item := range input.Items {
			if _, ok := required[key]; !ok || (item.Status != "done" && item.Status != "open") {
				return &core.Error{Code: core.CodeInvalidTicket, Message: "invalid evidence item " + key + ". Use a listed item with status done or open"}
			}
			item.Evidence = strings.TrimSpace(item.Evidence)
			if record.Items[key] != item {
				record.Items[key] = item
				changed = true
			}
		}
		if changed {
			note := journal.Entry{Kind: journal.Note, Actor: run.Agent(), Text: "Implementation evidence for " + head, Completion: &record}
			if err := c.journal.Append(ctx, ref, note); err != nil {
				return err
			}
		}
	}
	var missing []string
	for _, key := range slices.Sorted(maps.Keys(required)) {
		item := record.Items[key]
		if item.Status != "done" || item.Evidence == "" {
			missing = append(missing, key+" "+required[key])
		}
	}
	if len(missing) > 0 {
		return &core.Error{Code: core.CodeInvalidState, Message: "Incomplete work for " + head + ". Continue in this run. Submit istari complete --evidence <file> with status done and evidence for:\n" + strings.Join(missing, "\n")}
	}
	return nil
}

// requirements uses only the latest plan and accepted review.
func requirements(body string, entries []journal.Entry) map[string]string {
	var plan, findings []string
	for _, entry := range entries {
		if entry.Kind == journal.Plan && entry.Plan != nil {
			plan = entry.Plan.Slices
		}
		if entry.Kind == journal.Review && entry.Review != nil {
			findings = entry.Review.Findings
		}
	}
	out := map[string]string{}
	for kind, list := range map[string][]string{"slice": plan, "criterion": standard.Criteria(body), "finding": findings} {
		for i, text := range list {
			out[fmt.Sprintf("%s:%d", kind, i+1)] = text
		}
	}
	return out
}
