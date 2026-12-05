package main_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// zonePlanner splits the parent ticket with a plan whose zone is
// docs/design.md, plans the split child with a zone of its own, and plans
// each other ticket with the zone docs/design.md.
const zonePlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
[ "$ISTARI_ROLE" = planner ] || exit 1
if [ "$ISTARI_TICKET" = %[3]q ]; then
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Split in one
slices: [the half]
seams: [{name: half, catches: its presence, misses: its content}]
zone: [docs/design.md (new)]
split:
  tickets:
    - key: half
      title: The half
      type: feature
      size: S
      body: |
        ## Context

        Half of it.

        ## What needs to be done

        - The half.

        ## Acceptance criteria

        - [ ] It is there.

        ## Out of scope

        - The other half.

        ## Dependencies

        - Needs: none
PLAN
else
  zone="docs/design.md (new)"
  [ "$ISTARI_TICKET" = %[4]q ] && zone="half.txt (new)"
  "$istari" plan submit --file - >> "$log" 2>&1 <<PLAN
summary: Change the design
slices: [the design]
seams: [{name: design, catches: its presence, misses: its content}]
zone: [$zone]
PLAN
fi
"$istari" complete "planned" >> "$log" 2>&1
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestATicketHeldByAZoneStartsAtTheNextStepWhileASplitParentWithTheZoneIsInProgress(t *testing.T) {
	t.Parallel()
	ref := func(n int) string { return fmt.Sprintf("gh:%s#%d", githubtest.Repo, n) }
	parent, child := ref(1), ref(2) // the split's child is the second issue
	d, gh, _, log := pipelineDaemon(t, planOnlyPipeline, func(log string) string { return fmt.Sprintf(zonePlanner, binary, log, parent, child) })
	body := strings.SplitN(conforming, "\n", 2)[1] // P1, as the parent
	ticket := func(r string) (state, hold string) {
		var tk struct{ State, Hold string }
		d.mustCLI(t, &tk, "ticket", "show", r)
		return tk.State, tk.Hold
	}
	failf := func(format string, args ...any) {
		t.Helper()
		out, _ := os.ReadFile(log)
		t.Fatalf(format+"\nagent log:\n%s\ndaemon:\n%s", append(args, out, d.stderr)...)
	}
	// planned seeds a ticket, admits it and returns once its planner's plan
	// task is completed and a pipeline pass took the plan.
	planned := func(title string) string {
		t.Helper()
		r := ref(gh.Seed(title, body, "alex"))
		d.step(t, "sync")     // admitted
		d.step(t, "pipeline") // its plan task
		d.waitForEvents(t, r, "task.completed", 1)
		d.step(t, "pipeline") // the plan: T4
		return r
	}

	d.waitForEvents(t, parent, "task.completed", 1)
	d.step(t, "pipeline")
	if st, _ := ticket(parent); st != "in_progress" {
		failf("the parent is %s after its split, want in_progress (T5)", st)
	}
	inWork := planned("Change the design")
	if st, h := ticket(inWork); st != "in_progress" || h != "" {
		failf("%s is %s, hold %q; want in_progress: a split parent has no zone", inWork, st, h)
	}
	held := planned("Change the design again")
	if st, h := ticket(held); st != "planning" || h != "waiting_zone" {
		failf("%s is %s, hold %q; want planning, held waiting_zone by %s", held, st, h, inWork)
	}
	d.mustCLI(t, nil, "ticket", "cancel", inWork)
	d.step(t, "pipeline")
	if st, h := ticket(held); st != "in_progress" || h != "" {
		failf("%s is %s, hold %q after the next step; want in_progress: only the split parent %s overlaps", held, st, h, parent)
	}
	if st, _ := ticket(parent); st != "in_progress" {
		failf("the parent is %s, want in_progress: its child is open", st)
	}
}
