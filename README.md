# istari

<p align="center">
  <img src="docs/assets/istari-logo.png" alt="istari — a branching staff topped with an amber star" width="427">
</p>

**The SDLC control plane for coding agents.**

Self-hosted. Each ticket goes from the issue to the merged pull request: refine, plan, implement, review, merge. Code runs the process, agents do the work, humans make the decisions.

## Principles

istari follows these principles of agentic engineering. Where istari does not apply a principle fully yet, an open ticket records the gap.

1. **Work continues when the session stops.** istari keeps the goal, the decisions, the completed steps, the artifacts and the remaining work. Thus an agent can continue the task after an interruption or in a new session.
2. **An observable result confirms completion.** Explicit criteria verify each important intermediate result and each final result. The cost of a verification agrees with the risk of an error.
3. **Recovery is part of the system design.** Resume points, safe repetition of operations and rollback let the system continue after a local failure. The full task does not start again.
4. **The value of context is the decisions that it makes possible.** Context is useful only when it helps the agent to make a necessary decision.
5. **Production automation does not depend on personal infrastructure or on the presence of its creator.** The agents continue to work on their own infrastructure when the person who made them is on vacation or has left.
6. **Judgment goes to the model, reliable execution goes to code.** Use the model where the work needs judgment. When usual code can do a step reliably and verify it, the step stays in usual code.
7. **The permissions of an agent are only the permissions that its task needs.** Technical controls give the minimum permissions: a task that reads gets no permission to write or delete.
8. **Costs have a limit before the work starts, and the business result measures efficiency.** Each agent works in a hard daily budget. Its costs are compared with the value that the business gets.
9. **Systems that move money need full engineering discipline.** ERP, billing and other financially significant systems get this discipline. Fast experiments are only for prototypes of peripheral functions.
> **Status: early.** On `main`: M1–M3 (tickets from GitHub Issues, a task queue, a git worktree for each ticket, the refine, plan and implement stages); from M6, the review and merge stages, merge modes, budgets and change zones; from M5, the Agents, Tickets and Decisions screens of the TUI, with themes and help. In work: Slack (M4), the other operator actions of the TUI, cross-repository dependencies and metrics. Not started: M7. To try it, follow the [setup guide](docs/setup.md)..

![The ticket board of the istari TUI](docs/tui/agents.png)

## How it works

1. **Anyone creates a ticket.** A person in the tracker, an agent in a terminal session, or a message in Slack. GitHub Issues is the default tracker.
2. **istari brings the ticket to the standard.** Code checks its structure; a refiner agent checks its quality and rewrites it if needed. Only an admitted ticket goes to work.
3. **Agents pull work from a queue.** Nobody assigns tasks. A free runner slot claims the ready task with the highest priority and starts a harness for it in the ticket's own git worktree.
4. **The ticket moves through the pipeline.** Refine, plan, implement, review, approve, merge. Each stage is one short-lived agent run.
5. **A human decides what only a human should.** Decision cards, questions and pull requests ready for review arrive in a Slack channel. Everything decided is written back to the ticket.
6. **Code merges.** Depending on the merge mode, after human approval or automatically for small, reversible changes.

Three design rules apply to all of this:

- **No ticket, no work.** An agent can only run as the worker of a ticket's task. A required CI check rejects pull requests without a ticket.
- **Any harness, any provider.** Harnesses run as external programs behind an adapter. Claude Code is the first one.
- **No orchestrator agent.** Scheduling, priorities, dependencies, change zones and the merge queue are plain code.

## Interfaces

`istari checkpoint "<done>; <next>"` saves an immutable local recovery snapshot.
It does not move HEAD, change the worktree index or push the ticket branch.
Configured checkpoint checks run on the captured content. A recovery save is separate from TDD evidence.
`istari pr open` commits and publishes final content after the required delivery checks.

Record each TDD cycle without a recovery save, branch commit or push:

1. Write one failing test. Run `istari cycle red` before the implementation change.
2. Keep the returned cycle ID. Implement the change, then run `istari cycle green --cycle ID`.
3. Fix a failed green attempt and retry the same cycle. Changed tests or check inputs require a new red cycle.
4. Start the next test with `istari cycle red`. The last accepted green supplies its implementation baseline.
5. Save recovery content when needed. Run `istari pr open` after the acceptance criteria are complete.

The daemon runs the commands. Text and `--json` output identify the cycle, attempt, content, baseline and result.
Use the attempt ID to find failed output in the ticket journal. A resumed brief keeps the latest cycle and next valid step.
Only successful checks with identical relevant inputs can be reused. Changed content or trusted check configuration requires new evidence.
Git commits and recovery saves do not invalidate unchanged inputs. Legacy checkpoint configuration remains readable and supported.
Final PR checks use the shared evidence gate. Direct submission integration belongs to #573; CI, review and approval remain independent.

Private snapshot refs and recovery metadata stay in the local repository clone.
They survive daemon restart, implementer change and worktree loss while that clone remains.
Cleanup keeps recovery refs and their owning clone by default, including for unfinished tickets without a worktree.
Newer edits must be preserved; resolve reported recovery conflicts before main integration.
Legacy checkpoints use their journal entries and branch commits.
Local snapshots do not provide remote backup. Machine loss or clone storage loss removes them.

| Interface | Purpose |
|---|---|
| CLI (`istari`) | Control for people and the way agents talk to istari |
| Slack | Communication: ticket threads, a decisions channel, the morning report |
| TUI (`istari top`) | Project ticket board and ticket detail with operator actions |

## Documentation

- [Setup guide](docs/setup.md): install, configure and run istari, from the first ticket to a draft pull request.
- [Design spec](docs/design.md): architecture, ticket state machine, ticket standard, pipeline, Slack, agents, CLI, TUI, configuration.
- [TUI mockups](docs/tui/mockups.html): the three screens. They are part of the spec.
- [AGENTS.md](AGENTS.md): rules for coding agents that work in this repository.

## Roadmap

| Milestone | Result |
|---|---|
| [M1 Core](https://github.com/sbraznikov/istari/issues/1) | Two processes share one task queue correctly |
| [M2 Tickets](https://github.com/sbraznikov/istari/issues/2) | An admitted GitHub issue becomes `ready` and produces tasks |
| [M3 Execution](https://github.com/sbraznikov/istari/issues/3) | A raw ticket becomes a draft pull request; interrupted work resumes |
| [M4 Slack](https://github.com/sbraznikov/istari/issues/4) | Tickets left overnight produce pull requests and a morning report |
| [M5 TUI](https://github.com/sbraznikov/istari/issues/5) | Live monitoring that matches the mockups, with themes |
| [M6 Pipeline completion](https://github.com/sbraznikov/istari/issues/6) | A ticket goes all the way to merge |
| [M7 Expansion](https://github.com/sbraznikov/istari/issues/7) | More trackers, container isolation, remote runners, Postgres |

## Required check: `istari/ticket-link`

A pull request must reference an open ticket: its branch is `istari/<issue-number>/<slug>`, or its commits carry the trailer `Ticket: gh:owner/repo#<number>`. The check fails a pull request with no reference, or one that references a closed or canceled ticket, and says why. istari's own branches and commits always carry both.

Add the workflow to the repository:

```yaml
# .github/workflows/istari.yml
name: istari
on:
  pull_request:
    types: [opened, edited, synchronize, reopened]
permissions:
  contents: read
  issues: read
  pull-requests: read
jobs:
  ticket-link:
    name: istari/ticket-link
    runs-on: ubuntu-latest
    steps:
      - uses: sbraznikov/istari/.github/actions/ticket-link@main
```

Then make `istari/ticket-link` a required status check in the branch protection rules (or ruleset) of the main branch, so that no pull request merges around istari. The same check runs locally with `istari ci ticket-link --repo owner/repo --pr <number>`.

## Contributing

All work goes through tickets. Pick an open issue whose dependencies are closed, work on a branch named `istari/<issue-number>/<slug>`, and open one pull request per ticket. New tickets follow the ticket standard described in [section 4.5 of the spec](docs/design.md).

Each pull request runs the checks `test`, `flaky` and `istari/ticket-link`. The long tests under `-race` are in the `nightly` workflow. It runs on `main` each day at 19:00 UTC. To start it on `main` at a different time, run `gh workflow run nightly.yml`.

## Acknowledgements

The task and lease model is adapted from [Vercel Board](https://vercel.com/blog/introducing-vercel-board). The working rules of the implementer and reviewer roles follow [Matt Pocock's skills](https://github.com/mattpocock/skills).
