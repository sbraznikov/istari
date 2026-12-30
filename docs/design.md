# istari: technical and architectural design

Status: draft v0.9 · 2026-11-23

istari is a self-hosted SDLC management system for agents. It turns a ticket into a merged PR by taking it through a fixed pipeline of stages that agents execute under human control.

The requirements the design starts from:

1. Work happens only through tickets: no ticket, no work. The tracker is pluggable; the default is GitHub Issues.
2. Anyone can create a ticket, in any way. Before work starts, istari checks it against the standard and, if needed, brings it into the required form.
3. Creating tickets is separate from working on them. There is no orchestrator agent: istari itself distributes tasks, and agents pick them up from a queue.
4. Slack is only a communication channel, including between agents. Everything that follows from the communication (decisions, questions and answers, assumptions) is recorded in the ticket.
5. Work on a ticket can be resumed at any moment after any failure: everything needed for that is in the ticket, the branch and the PR.
6. Control is through the CLI, monitoring through the TUI.
7. A project is one repository, or several from which one service is built.
8. Every ticket has its own worktree (git worktree). It is deleted after the PR is approved and merged.
9. PR merging is set in the config, including the auto-merge mode.
10. Tickets are estimated only in T-shirt sizes.
11. The TUI supports themes.
12. Tickets have a priority. Links and overlaps between tickets are tracked by istari itself (section 4.9).
13. Less model, more deterministic code: the model does only what requires judgment, and its result is accepted by code (section 7.7).

---

## 1. What we take from Vercel Board and what we do differently

Vercel Board (announced on 18.11.2026) is a "headless communication primitive and message store" for agents: channels, threads, labels, tasks with a lease, a single event log, grants, two-way sync with Slack. It is a general-purpose primitive, not an SDLC system: a development pipeline, gates and merge are not described in it and are left to the user.

| Board idea | Decision in istari |
|---|---|
| Workers pick up tasks from the queue themselves (`claim`); nobody assigns a task to a specific worker | Take. A worker is a Runner slot: it picks up a ready task of the required role and starts a harness for it, like `tasks run --ready … -- your-agent` in Board |
| The Lead role from the swarm guide: an agent that plans and hands out work | **Do not take.** The daemon distributes tasks with ordinary code, and input quality is ensured by checking the ticket against the standard |
| A lease with renewal; the latecomer gets `claim_lost` | Take unchanged. This is the basis of resilience to agent crashes |
| `needs` dependencies, `waiting → ready` states | Take. Pipeline stages are tasks in a DAG |
| One ordered event log per board, opaque cursors, `tail`/`wait` | Take. The log is the only source for the TUI, the Slack sync and the audit |
| Actor profiles ("fx via ada"), path-based grants | Take in simplified form: role + scope (repository) |
| Credentials outside the sandbox, access through a network policy | Take the principle: the agent's environment holds only a short-lived run token |
| Harness agnosticism through CLI + skill | Take. The agent talks to istari through the same CLI |
| The thread is the primary entity, the task is a layer on top of the thread | **Change.** The primary entity is a ticket in an external tracker. The Slack thread and the tasks are derived from it |
| GitHub sync is inbound only | **Change.** The tracker is the source of truth; we write status and links to it |
| No pipeline, gates or merge | **Add.** This is exactly the subject of istari |
| Serverless watchers on Vercel | **Change.** One long-lived daemon, self-hosted |
| Failed tasks are not restarted, an attempt limit is not described | **Add.** An attempt limit and per-ticket budgets |

---

## 2. Domain model

```
Project ──< Ticket ──< Task ──< Run ──< Event
              │          │
              │          └── needs (DAG between tasks)
              └── SlackThread (1:1)
```

| Entity | Where it lives | Description |
|---|---|---|
| **Project** | istari | One or more repositories of one service + a tracker + a Slack channel |
| **Ticket** | external tracker (truth), mirror in istari | A unit of work. Belongs to exactly one repository. Identifier of the form `gh:owner/repo#123` |
| **Task** | istari | One pipeline stage for one ticket. Has a role, a state, a lease, `needs` |
| **Run** | istari | One attempt to execute a task by one agent. Harness process + worktree + transcript |
| **Event** | istari | An immutable record in the log. Everything else is a projection of the log |
| **Actor** | istari | A human (Slack ID + tracker login) or an agent profile (`implementer-2`) |
| **Gate** | istari | A point where the pipeline waits for a human decision |

Separation of responsibility: the ticket, the branch and the PR store everything needed for the work; istari stores only who is currently executing what. Slack, harness sessions, workspaces and the istari database itself are considered expendable: if they are lost, work resumes from the ticket (section 4.6).

### 2.1 The "no ticket, no work" invariant

The invariant is enforced at five levels, so that it cannot be bypassed through any interface:

1. **Storage.** The store has a single write path, `Append`, and core refuses to append a task without its ticket; runs, once they exist, are refused without their task in the same way. Projections are stored as generic records, so the schema itself does not express this; instead a test pins the store's exported API, so that no second write path can appear. A run without a ticket cannot be written.
2. **API.** The API has no "start an agent with an arbitrary prompt" operation. A working agent is started only as the worker of a ticket's task.
3. **Ticket standard.** Anyone can create a ticket: a human in the tracker, an agent in any harness, a message in Slack. But only a ticket that has passed the standard check and admission gets into work (section 4.5).
4. **Git.** The branch is named `istari/<ticket-key>/<slug>`, and every commit carries the trailer `Ticket: gh:owner/repo#123`. The run token grants the right to push only to branches with this prefix.
5. **CI.** The required check `istari/ticket-link` rejects a PR without a link to an open ticket. This closes the path around istari.

There are no agents working outside a ticket. Even the refinement of a ticket is a task of that same ticket.

---

## 3. Architecture

```
        Slack                    GitHub / Linear / Jira
          │ Socket Mode                 │ webhooks + REST
┌─────────┴─────────────────────────────┴──────────────┐
│                      istarid                         │
│                                                      │
│  Slack Gateway    Ticket Sync      VCS Adapter       │
│        │               │                │            │
│        └───────┬───────┴────────┬───────┘            │
│                ▼                ▼                    │
│        ┌──────────────────────────────┐              │
│        │   Core: Event Log + Tasks    │◄── Scheduler │
│        │   (SQLite, WAL)              │    (leases,  │
│        └──────────────┬───────────────┘    timers)   │
│                       │                              │
│   Pipeline Engine ◄───┤───► Policy (grants, budgets) │
│                       │                              │
│                 API: gRPC/HTTP + SSE                 │
└──────┬────────────────┬──────────────────┬───────────┘
       │ unix socket    │                  │
   istari CLI      istari top (TUI)    Runner(s)
                                           │
                                  ┌────────┴────────┐
                                  │ Workspace       │
                                  │ git worktree /  │
                                  │ container       │
                                  │  └ harness      │
                                  │     └ istari CLI│
                                  └─────────────────┘
```

A single `istari` binary contains the daemon (`istari daemon`), the CLI and the TUI. In the first version the Runner is built into the daemon; later it is moved into a separate process so it can run on other machines.

**The unit of work is the project.** `istari init` in a repository creates a project: its own Slack channel, its own tickets and budget. By default a project is one repository. If a service is built from several repositories, they are added to the same project with the `istari repo add` command (section 4.4). Each repository keeps its own pipeline (`.istari/pipeline.toml`). Projects do not see each other.

**One daemon per machine.** It serves all registered repositories. A separate daemon per repository does not work for three reasons:

- Slack in Socket Mode delivers each event to only one of the app's connections. Several daemons with one Slack app would lose each other's events, and a separate app per repository is extra setup.
- The limit on parallel runs and the daily budget make sense per machine, not per repository.
- One TUI shows the agents of all repositories, with switching between them.

### 3.1 Components

**Core.** The event log and the projections (tickets, tasks, runs). All state changes go through one function, `Append(event)`, in a transaction together with the projection updates. Claiming a task is a conditional `UPDATE ... WHERE state='ready'`, so out of two simultaneous `claim` calls exactly one wins.

**Pipeline Engine.** When a ticket moves to `ready`, it expands the pipeline template into a set of tasks with `needs`. It reacts to task completion: opens the next tasks, creates gates, returns work for rework.

**Scheduler.** Lease expiry, deferred checks ("look at CI in 5 minutes"), gate timeouts, concurrency limits.

**Ticket Sync.** The tracker adapter: webhooks inbound; labels, comments and status written outbound. Plus a periodic reconciliation in case a webhook was missed.

**Slack Gateway.** Socket Mode: an outbound WebSocket connection, no public URL needed. It projects events into threads and turns messages, buttons and slash commands into Core commands.

**VCS Adapter.** Branches, PRs, CI statuses, reviews, merge. The default is a GitHub App with short-lived installation tokens.

**Runner.** Picks up tasks, prepares the workspace, starts the harness, renews the lease, streams the transcript to Core.

**Policy.** Checks who can do what: human roles, agent profile permissions, budgets.

**Stepped loops (tests only).** A daemon of a test build (built with the `istaritest` tag) can run with stepped loops: `istari daemon --stepped`. The scheduler, the pipeline reconcile, the ticket sync and the PR watch then run no pass on their own timers, only one pass each time `POST /v1/step {"loop": "scheduler" | "pipeline" | "sync" | "watch"}` names them; the call answers when that pass has finished. The runner and the leases keep the real clock. A binary built without the tag refuses `--stepped`.

### 3.2 Stack

The decision is **Go**:

- one static binary for the daemon, the CLI and the TUI, simple installation;
- Bubble Tea + Lip Gloss for the TUI, Cobra for the CLI;
- SQLite in WAL mode (`modernc.org/sqlite`, no cgo) behind a storage interface that Postgres can later fit under;
- harnesses are started as subprocesses, so there is no binding to a specific vendor's SDK.

An agent can be run in two ways. The first is as an external program: istari starts a ready-made harness (t3code, Claude Code, Codex) as a separate process and talks to it through its input and output. The second is as a library: an agent SDK is linked into the istari code, and the agent loop runs inside the daemon process. This is what "embedding the SDK in the process" means. It gives finer control over each step of the agent, but ties you to the SDK's language (usually TypeScript or Python) and to a specific vendor.

The "any harness and any provider" requirement is met only by the first way, so istari works with harnesses as external programs, and the language of istari itself does not depend on them.

---

## 4. Lifecycle

### 4.1 Ticket states

**Delivery modes.** PR-specific state and task rules, including section 4.2, apply to `pull_request` mode. Direct mode uses the candidate contract below. Common holds, cancellation, permissions, budgets, cleanup safety and release rules still apply.
In direct mode, T6 requires candidate verification. T8 requires a clean report for the current base, candidate and round. T7 and T9 retain their rework rules. T10 also covers integration conflicts and failed candidate checks. T11 requires confirmed publication, required target CI and all normal completion conditions (section 4.8).
Direct implement completion requires a submitted candidate instead of a tracked PR. A refusal leaves the implementer in the same run to finish submission.

An opted-in early review can run while the ticket is `in_progress` (section 4.3).
Accepted findings start rework in this state without T7. T7 still returns tickets from `in_review`.
A clean report waits for verification before T6 and T8.

A ticket is a state machine with eight states and an independent hold flag.

```
new ──► ready ──► planning ──► in_progress ──► in_review ──► awaiting_approval ──► done
                                    ▲               │                 │
                                    └───────────────┴─────────────────┘
                                            return for rework

any unfinished state ──► canceled ──► new (reopen)
```

| State | Meaning | Who works |
|---|---|---|
| `new` | The ticket is created and is being checked against the standard; if needed, it is refined to meet it | refiner, the author if there are questions |
| `ready` | The ticket meets the standard and is admitted to work, waiting for a free worker | — |
| `planning` | The technical plan is being drawn up | planner |
| `in_progress` | Code is being written, CI is running | implementer |
| `in_review` | An agent reviews the PR | reviewer |
| `awaiting_approval` | The PR waits for human review and merge | human |
| `done` | The PR is merged, the ticket is closed. Final state | — |
| `canceled` | Work has been stopped | — |

**Transitions.** There are no other transitions; an attempt to perform a transition outside the table is rejected.

| # | From | Event | To | Who initiates | Condition |
|---|---|---|---|---|---|
| T1 | — | `create` | `new` | anyone: a human, an agent, a Slack message | — |
| T2 | `new` | `accept` | `ready` | system | the ticket meets the standard and is admitted (section 4.5) |
| T3 | `ready` | `start` | `planning` | system | there is a free slot, there is no hold, the tickets in `needs` are completed; among the ready tickets the one with the highest priority is taken |
| T4 | `planning` | `plan_accepted` | `in_progress` | system; a human, if the plan gate is enabled | the plan is published in the ticket; the change zone does not overlap with tickets in progress, otherwise hold `waiting_zone`. A split parent (T5) has no change zone: its children declare their zones |
| T5 | `planning` | `split` | `in_progress` | planner | child tickets are created; the parent has no tasks of its own. Mandatory if the ticket size is larger than `max_size` |
| T6 | `in_progress` | `pr_ready` | `in_review` | system | the PR is open, verification is complete under the repository CI policy (section 4.8), and the PR is marked ready for review; while marking fails, T6 does not fire and is retried |
| T7 | `in_review` | `changes_requested` | `in_progress` | system, based on reviewer findings | the accepted reviewer report contains findings; there have been fewer than `max_review_rounds` rounds plus the rounds humans granted (section 4.3), otherwise hold |
| T8 | `in_review` | `review_passed` | `awaiting_approval` | system, based on reviewer findings | the accepted report contains no findings and matches the current head and round; verification is complete under the repository CI policy |
| T9 | `awaiting_approval` | `changes_requested` | `in_progress` | human via GitHub review, or `istari gate reject` (section 4.3) | — |
| T10 | `in_review`, `awaiting_approval` | `merge_failed` | `in_progress` | system | the PR watch sees GitHub report the PR `mergeable: false` (`dirty`) at istari's head, or the merge queue meets a conflict or red CI after the branch is updated (section 4.9), or GitHub refuses istari's own merge of the PR (a conflict, a red or missing required check; section 4.8), which is not retried blindly. The round's open tasks are canceled and a conflict round starts from `implement`; a `mergeable` that is still unknown (`null`) changes nothing until GitHub answers. The journal records the conflict once. The repeat review is limited to the conflict resolution (sections 4.8, 4.9) |
| T11 | `in_progress`, `in_review`, `awaiting_approval`, `canceled` | `merged` | `done` | system or human, depending on the merge mode (section 4.8); from `in_progress`, `in_review` and `canceled` only the system, after a human merged the PR | istari's own merge: required checks have passed and human approval, if the mode requires it. A human's merge: istari sees that the ticket's PR is merged (section 4.8). From `canceled`: a repair of a ticket canceled because the merge closed its issue. Applies while a hold is set, and clears it. In a repository with `done_when = released` the merge does not finish the ticket: the state stays, the hold `waiting_release` is set, and the ticket's open tasks are canceled as on a transition to `done`. T17 finishes it |
| T12 | `in_progress` | `children_done` | `done` | system | the ticket has child tickets, and all of them are in `done` |
| T13 | any except `done` and `canceled` | `cancel` | `canceled` | human | runs are stopped, the PR is closed; the ticket's open tasks are canceled. In GitHub Issues also: the human closes the issue as not planned or as a duplicate |
| T14 | `canceled` | `reopen` | `new` | human | a new work of the ticket starts: the tasks and the plan from before the cancel do not count for it (see below) |
| T15 | `ready` | `edited` | `new` | system | the text of the ticket's mandatory sections has changed (compared by hash); editing labels and fixing typos outside these sections does not trigger the check |
| T16 | any except `done` | `complete` | `done` | human, by closing the issue as completed; from `canceled` only the system | the ticket's PR is not merged (a merged one fires T11), or the ticket has the hold `waiting_release` and the close is a human's close (below); runs are stopped, the ticket's open tasks are canceled. From `canceled`: a repair of a ticket that an earlier version canceled for that close (section 4.8). Applies while a hold is set, and clears it. How sync tells a human's close of a ticket with the hold `waiting_release` from the close of the merge: the merge closes the issue as completed (`Closes #n`), and sync ignores that close. When sync then sees the issue open again (a human reopened it), the next close as completed is a human's close and fires T16. The merge does not close an issue as not planned or as a duplicate, so such a close always fires T13 |
| T17 | `in_progress`, `in_review`, `awaiting_approval`, `canceled` | `released` | `done` | system | the ticket has the hold `waiting_release`, and a published release of its repository contains the merge commit of its PR (section 4.4). Clears the hold |

`done` is not reopened: a regression is filed as a new ticket with a link to the original one.

**A finished ticket has no open tasks.** The transition to `done` (T11, T12, T16, T17) or `canceled` (T13) cancels every task of the ticket that is `waiting`, `ready`, `claimed` or `blocked`, in the same transaction as the transition; a claimed task loses its lease. A run of such a task is stopped with a checkpoint, as a pause stops it, and its task stays `canceled`: no attempt is spent.

**A reopen starts a new work.** After a reopen (T14), the tasks of the ticket from before the cancel do not count for the ticket. They set no hold, such as `attempts_exhausted`. They do not count against `max_attempts`, the refine limit or `max_review_rounds`. The rounds of the new work start again at the first round, and the rounds that humans granted before the cancel are not kept. The plan stage of the new work needs a plan that is submitted after the reopen: a plan recorded before the cancel does not satisfy T4. The journal of the ticket and the event log keep the old entries as history. The tasks of the new work get new IDs, so they do not collide with the old tasks.

**Hold (`hold`).** This is not a state but a flag on top of any unfinished state. While it is set, the ticket's tasks are not handed out to workers, and the state does not change. After it is cleared, the ticket continues from the same place, so the board shows at which stage it got stuck. Four transitions apply while a hold is set and clear it, whatever its reason: a cancel (T13), a merged pull request (T11), a human's close of the issue as completed (T16) and a published release (T17), because each is the end of the ticket. A finished ticket carries no hold; the `ticket.transitioned` event records the cleared reason as `hold_cleared`.

A hold set on a ticket with a running run stops the run with a checkpoint, as a pause does, and releases its task. `waiting_dependency` is not set on a ticket in `in_review` or later: its pull request is open, so istari does not stop it; the journal records once that the ticket got open hard needs after its pull request was opened, and a human decides.

| Reason | When it is set | Who clears it |
|---|---|---|
| `needs_input` | an agent asked a question and stopped; or code found at `istari pr open` that the main branch fails the full suite too (section 7.7); or the ticket's PR has no CI checks 10 minutes after istari's last push to it (section 4.3); or the plan has a spec change that the owner must approve before the code (question "spec approval", section 4.3) | human, by replying in the thread, for the spec approval also a rejection (`istari ticket answer --reject`, section 4.3); a hold without an open question: human, with the `unhold` command, and the no-CI hold also system, when checks appear on the head (section 4.3) |
| `attempts_exhausted` | a task failed `max_attempts` times or the review rounds are exhausted | human, with the `retry` command; on exhausted review rounds it grants one more round |
| `budget_exceeded` | the ticket budget is exceeded | human, with `istari ticket size <ref> <size>`, then the `unhold` command (section 7.5) |
| `paused` | a human paused the ticket | human, with the `resume` command |
| `waiting_dependency` | a ticket in `ready`, `planning` or `in_progress` has a hard need (`Needs`, section 4.4) that is not `done`: checked whenever its needs change, also when they appear after the ticket started, e.g. in the refiner's rewrite or during the work, usually in a neighboring repository. Also a split parent with a canceled child. A soft need does not set this hold: only the merge waits for it (section 4.8) | system, when every need is `done` (a canceled child's hold: human) |
| `waiting_zone` | the ticket's change zone overlaps with the zone of another ticket that is already in progress; a split parent does not count, because its children do the work | system, when that ticket is merged or canceled |
| `waiting_release` | the ticket's PR is merged in a repository with `done_when = released` (section 4.4) | system, with T17 when a release that contains the merge commit is published; human, by reopening the issue that the merge closed and closing it as completed (T16) |

**State machine rules.**

- Only Core performs transitions. Every transition is a `ticket.transitioned` event with the fields `from`, `to`, `trigger`, `actor`, so the ticket history can be fully reconstructed from the log.
- The ticket state changes only through the events in the table. Task states (section 4.2) are a finer level inside a single ticket state.
- In GitHub Issues the state is stored as exactly one label `istari:<state>`, and a hold as the label `istari:hold:<reason>`. `done` closes the issue as completed, `canceled` as not planned. A closed issue of a ticket whose PR is not merged is a human's request, read by its close reason: closed as completed finishes the ticket (T16, `complete`), closed as not planned or as a duplicate cancels it (T13); no reason counts as completed, as for a closed issue without a state label. An issue closed by the merge of its PR (`Closes #n`) fires T11 instead (section 4.8). In Linear and Jira native statuses are used, according to the mapping table in the adapter config.
- A manual label edit in the tracker is treated as a transition request. If the transition is allowed and the author has the right to perform it, it is applied; otherwise istari restores the label and explains the reason in a comment.

### 4.2 Task states

A successful process exit does not complete an implementation task. A Codex implementer can continue once in the same run under section 7.2.
Only accepted completion advances the task. An exit without completion after the continuation uses the usual failure rules.

An explicit reviewer dependency on implement alone permits a report in `in_progress` after implementation completes and a tracked PR exists.
The report binds to the reviewed head and the task's round. A report for an old head or round remains history.
It cannot advance the current work. Code checks the tracked PR head before acceptance and consumption, also after a daemon restart.
A changed head starts a new round. In `awaiting_approval`, T10 returns the ticket to `in_progress` before the new review.

As in Board, plus an attempt limit:

```
waiting ──(all needs completed)──► ready ──claim──► claimed
                                     ▲                │
              release / lease expired                 ├─ complete ─► completed
                                     │                ├─ fail ─────► failed ──(attempt < max)──► ready
                                     └── unblock ◄── blocked ◄─ block
canceled — from any open state
```

- The lease is 5 minutes by default; Runner renews it at every third of the term.
- After expiry the task returns to `ready`, with the event `task.expired`. Any action by the old owner is rejected with `claim_lost`.
- A run that stops (pause, timeout, a budget cap) keeps its lease until its local recovery checkpoint and run end are recorded. `[daemon] stop_checkpoint_timeout` bounds capture, compatibility checks and private ref publication. An interrupted save does not rewrite HEAD. Complete private refs remain recovery points; unreferenced objects do not. Code records a note at the limit. The run then releases, fails or blocks as before.
- An implementer that calls `istari complete` without a tracked PR receives a refusal and continues in the same run. The refusal does not yield the run, release the lease or spend an attempt. The agent finishes the ticket and checkpoint checks, opens the PR, then calls `istari complete`.
- `max_attempts` is 3 by default. Once they are exhausted, the ticket gets the hold `attempts_exhausted`, and istari reports this in Slack.
- An attempt is a run that fails its task. When code refuses what an agent submits, the refusal counts as an attempt only when it is about the submission itself: a result outside its schema, a YAML error, a finding outside the diff. A refusal about the ticket's state, such as a review submitted while the ticket is not yet `in_review`, is not the agent's fault: the run ends without a result, the task is released to `ready`, and no attempt is spent. The journal records once per task, in a note, that it was handed out before its ticket was in the state it belongs to, with the ticket's state.
- A tracker or code host that is unavailable costs no attempt either. When code accepts what an agent submits and the tracker write in the same call (a journal entry, the issue's body, a label, a review) still fails after its retries with a server error (5xx), a rate limit or a network error (section 5), the submit is not refused as the agent's fault: the run ends without being rejected, and the task is released to `ready` with its attempts unchanged. Nothing of the result is written later; the next run does the work again. A result takes several writes (a refine's comment, its assumptions, questions and decision card; a review on the pull request and its journal entry), and only the write that met the outage is not made: what was written before it stays, so a rare outage in the middle of a result can leave a second journal entry or a second review on the pull request for one round. That duplicate is accepted (decision 2026-11-26): it is harmless, and making the writes of a result atomic is not worth its cost. The answer tells the agent to end its run without `istari complete`. A reviewer's report is published on the pull request before it is recorded, so a review the code host cannot take is redone as well. Any other 4xx answer is the submission's refusal, as before.
- A run whose harness does not start costs no attempt: the agent never ran, so the failure belongs to the machine, not to the work. The Runner waits a short time while still holding the lease, so a binary that is being replaced (for example by its own updater) has time to come back, then releases the task to `ready` with its attempts unchanged. Repeated start failures pause the Runner slot (section 7.3).
- A run cut short by the usage limit of the harness's account costs no attempt either: like an outage, it is not the agent's fault. Such a run is recognised by the harness's limit message (for Claude Code, "You've hit your … limit · resets 10pm (Europe/Berlin)"), before the agent called any tool, and without `istari complete`; its run ends with the reason "the harness hit its usage limit: <message>" and its task is released to `ready` with its attempts unchanged. A run that worked before it met the limit ends as before. Either way, the harness hands out no task until the limit resets (section 7.3).
- `block --kind` distinguishes the reasons: `needs_input`, `awaiting_approval`, `budget_exceeded`, `ci_red`.
- A task is `canceled` when its ticket ends, `done` or `canceled` (section 4.1). The scheduler never hands out a task of a finished ticket, even one that a store from before this rule still has open; at start the daemon cancels, once, the open tasks of every finished ticket.

### 4.3 Default pipeline

**Delivery units (#582).** Keep related changes and their recovery in one ticket within the size limit.
Use slices for steps that cannot ship separately. Split at boundaries with independent acceptance tests.
In a plan, `needs` lists inputs that must be complete before work starts.
Use `soft_needs` for publication order when development can proceed independently.
Both lists accept plan keys or existing ticket references. Validate both before creating tickets.
The tracker stores the two lists on separate dependency lines. A hard need takes precedence.

The implementer brief includes the last recorded verification identity and check results.
The agent must compare these with the current source before it continues.
The reviewer checks both axes. For changes confined to Markdown under `docs/`, focus on claims, links and examples.
For other changes, examine callers, recovery and integration boundaries.
The Istari repository starts independent review while CI runs. Approval still requires verification.

**Delivery configuration.** Repository-only `[delivery]` in `.istari/pipeline.toml` selects `mode = "pull_request"` by default, or `mode = "direct"`.
Direct mode requires `target_branch`: a valid existing remote branch name. Code never infers it from the remote default. `main` and `dev` have identical semantics.
`target_ci_timeout` is a positive duration with default `"30m"`. Existing `[merge] require_ci` applies to target CI and defaults to true.
Existing `merge.mode` controls approval. Both `after_approval` and direct `manual` require a trusted human gate. Daemon code still publishes in direct `manual` mode.
Direct `auto` retains all size, path, line, file and assumption restrictions of section 4.8. `merge.method` applies only to PRs.
No installation or project configuration migration is required. Invalid direct settings stop admission with a useful configuration error.
Existing active PR tickets retain PR mode. Code records direct settings at ticket start. An active settings change requires an explicit human decision and a new candidate. Code must not silently redirect queued work.

**Explicit migration.** A trusted human can run `istari ticket migrate <ref> --delivery direct` after the repository selects direct delivery. Pause the ticket first. Stop its run and wait for the lease to end. Keep an existing hold if one applies. Close any tracked PR without merging it. The daemon checks the remote target and refuses open or merged PRs. Migration applies to planning or unfinished implementation. It preserves the hold, worktree, checkpoints and task history. Recovery reads the last delivery selection. Repeating the command keeps the selection. Resume a paused ticket with `istari ticket resume <ref>`. The implementer must submit a new candidate. Previous PR reviews and approvals cannot authorize publication.

**Direct submission.** `istari delivery submit` is available to the implementer of the current ticket. Code saves a checkpoint and creates an immutable integration candidate in a separate scratch worktree.
The candidate is one squash commit. Its sole parent is the fetched target base. Its tree integrates the ticket branch into that base. Code preserves the ticket trailer.
Code records mode, target, base SHA, source branch, source head, candidate SHA and round. The daemon pushes a candidate ref for recovery. It never uses a shared checkout.
Direct mode creates or registers no PR. The direct merge task performs delivery under section 4.8.
The tracked-PR, PR CI watch and PR-opening rules below apply to `pull_request` mode. Direct verification uses candidate checks and the base/target CI policy in section 4.8.

The default review stage needs both `implement` and `verify`.
A repository can opt into early review with `needs = ["implement"]` on its reviewer stage.
The reviewer can submit a validated report on the tracked draft PR while CI is pending or absent.
Accepted findings start the next implement round immediately. A clean report alone does not permit approval or merge.
Code reconciles review and verification in either order. Duplicate events do not publish another report or start another round.
The ten-minute no-CI hold still applies when CI is required. An accepted report survives the hold.
The hold stops a running reviewer with a checkpoint and releases its task, as for other running tasks.
When checks appear on the current head, code clears only the no-CI hold and resumes verification.

| # | Stage | Worker | Ticket state | Result | Gate |
|---|---|---|---|---|---|
| 0 | refine | refiner | `new` | a ticket refined to the standard | check and admission (section 4.5) |
| 1 | plan | planner | `planning` | a plan in a ticket comment, including seams for tests (section 7.6) | plan approval: off by default, enabled in the config (`plan_gate`) |
| 2 | implement | implementer | `in_progress` | branch, commits, draft PR | — |
| 3 | verify | (no agent) | `in_progress` | CI status; when verification completes, the PR is marked ready for review, which ends the draft | CI is green, or CI is optional (section 4.8) |
| 4 | review | reviewer | `in_review`, or `in_progress` with early review | a validated report bound to the reviewed head and round | — |
| 5 | approve | human; skipped in `auto` mode | `awaiting_approval` | GitHub review; `istari gate approve` or the Decisions screen of the TUI (section 10.3) only when GitHub refuses the author's own review; `istari gate reject` or the Decisions screen of the TUI (section 10.3) returns the ticket for rework (rules below) | depending on the merge mode (section 4.8) |
| 6 | merge | (no agent) | `awaiting_approval` → `done` | merge, closing the ticket, removing the worktree | — |

Rules:

- In PR mode, a checkpoint saves progress. It does not request review. The implementer waits for checks and uses `istari pr open` for the current commit. A tracked PR alone cannot complete implementation.
- The implementer submits `istari complete --evidence FILE` (`-` reads stdin). The JSON object contains the full Git SHA in `head` and an `items` object. Keys are `slice:N`, `criterion:N` and `finding:N`, numbered from 1 in source order. Each item has `status` (`open` or `done`) and an `evidence` string.
- Code requires each slice of the latest plan, each acceptance criterion and each accepted finding of the latest review. Without a plan, criteria and findings still apply. In the Acceptance criteria section, each list item starts a criterion. Continuation lines belong to that item. Separate prose paragraphs are separate criteria.
- The journal saves partial submissions against the implement task, commit and required items. A restart retains this evidence. A new task, commit or changed requirements need fresh evidence. Later submissions for the same work replace only the supplied items.
- Only `done` with nonblank evidence satisfies an item. A refusal names the missing work. The implementer keeps the run and lease without spending an attempt or a review round. A blocker still uses `istari ask`. After acceptance, the implementer ends the run without another push. Repeated completion cannot start a second review. All verification, review and approval rules still apply.
- A plan task is done only when its ticket has a plan of this round: `istari complete` from a planner whose round has no plan is refused and names `istari plan submit` and `istari ask`. The run then ends without a result, and the task is released, not completed.
- Spec approval before the code. When a ticket requires that the owner approves a spec change before the code, the approval happens in the plan stage, not in the implement stage. The planner puts the spec change into the plan (`spec_change`, section 7.6). When `istari plan submit` records a plan with a `spec_change`, code adds the question "spec approval: <spec change>" to the journal and holds the ticket `needs_input` in `planning`. The plan task is completed, and no attempt is spent. A human approves with `istari ticket answer` or the Decisions screen of the TUI (section 10.3), or a trusted comment; the answer is the approval text. A human rejects the spec change with `istari ticket answer <ref> --reject "<reason>"` or the Decisions screen of the TUI (section 10.3). The rejection is the answer to the question "spec approval", with a mark that it rejects and the reason as its text. A rejection makes the plan not accepted: code ends the open tasks of the ticket's round and starts a replan round from the plan stage on; its task IDs carry the marker `p` after the round number (`rNp`). A replan round does not count against `max_review_rounds`. Then the hold is lifted. The ticket stays in `planning` without a hold, and no implement task is handed out by the rejected plan. The brief of the next planner lists the question with the rejected spec change and the rejection with its reason (section 4.6). `--reject` is accepted only for an open question "spec approval"; for any other question it is refused with `invalid_state`. An answer without `--reject` approves. The answer to the last open question lifts the hold, and the implement task is handed out (T4). The brief of the implementer lists the question with its answer (section 4.6), so the implementer writes the code by the approved text. The code comes only after the approval, so no pull request, and thus no merge in `auto` mode, exists while the spec approval is open. A plan without `spec_change` adds no question and no hold.
- Reviewer and implementer are always different profiles, and different models where possible. An agent does not review its own code.
- Review comments or red CI create a new `implement` task with `needs` on the original one; the iteration counter is limited (`max_review_rounds`, 3 by default). A ticket that used them up is held `attempts_exhausted`. A human's `istari ticket retry <ref> [--reason "<text>"]` on it grants one more review round: the limit becomes `max_review_rounds` plus the rounds humans granted the ticket, the next review round opens instead of the hold being set again, and findings in that round hold the ticket again. Each grant is the event `ticket.round_granted`, with the actor, the reason (default "retry by a human") and the round it opens, and a journal note by that human ("granted review round N: <reason>"); `retry` answers with the granted round, which is the next one. Only a human grants a round (`human_only`). A ticket held because a task used up its attempts, or whose rounds are not used up, gets no round from `retry`.
- A PR without CI: when the PR's head commit still has no checks (no check runs, no commit statuses) 10 minutes after istari's last push to it, the repository is read as having no CI, and the ticket gets the hold `needs_input` in `in_progress` instead of waiting silently. A head without checks whose PR GitHub reports in conflict with the main branch (dirty) is not read as a repository without CI: GitHub Actions starts no pull_request run for such a PR. The conflict wins: the ticket gets a conflict round (section 4.8), and no needs_input hold. The full suite that `istari pr open` runs is not taken as the CI result: auto-merge (section 4.8) is tied to CI. A human adds CI, merges by hand (T11), or cancels. Checks that appear later replace "no checks": when checks appear on the head, code clears this hold itself in the next reconcile, and verify goes on with them: green, pending or red. Red checks do not clear the hold of a head whose reruns are used up (below): that hold waits for a human. A `needs_input` hold without an open question has no answer that clears it: a trusted member clears it with `istari ticket unhold <ref>` (section 7.5). A hold cleared while there are still no checks is set again.
- A head is read as red only once all its checks have finished: while one job still runs, the head is pending even when another job has failed already, and verify waits; nothing is rerun and no round starts before the run has finished.
- When verify sees a failed check on the pull request's head, istari reads the failed jobs' logs through its own GitHub access (the gh CLI's token or the GitHub App; agents have none, section 7.3) and records a CI failure entry in the journal (section 4.6), once per head commit. The entry holds the end of each failed job's log, cut to a fixed size from its start, so the failing tests and their messages stay. When the log cannot be read, the entry says so and why; the rework round starts either way.
- An implementer whose run finds that a red CI is not caused by the change (a flaky test the ticket does not touch) answers so without a new commit: `istari complete --ci-unrelated "<reason>"`. The answer is accepted only from an implementer and only while the pull request's head is red or its checks still run; an answer on a running head is rerun once the run has finished and is red. On it, verify reruns the head's failed jobs through istari's own GitHub access, records a note in the journal with the reason and the rerun jobs, and waits for the new result; it starts no round. A green rerun goes on as any green CI (T6). A red rerun on the same head records a second CI failure entry that says the rerun failed too, and an unrelated round starts (below). When GitHub refuses the rerun, the journal note says why and an unrelated round starts too. Each head is rerun, or tried, at most twice, also across a restart of the daemon: the third `--ci-unrelated` answer on one head starts no round and reruns nothing; the ticket gets the hold `needs_input`, and a journal note names the head, its failed checks, the reason and that it is not rerun again. A human reruns CI, pushes, or clears the hold, which starts the rework round. A rerun is not a round and does not count against `max_review_rounds`.
- A PR in conflict with the main branch (T10, or in in_progress, section 4.8) creates a conflict round: a new `implement` task with `needs` on the last completed one, whose run merges the main branch first; its task IDs carry the marker `c` after the round number (`rNc`). A conflict round does not count against `max_review_rounds`: it repairs the movement of the main branch, not review findings.
- The rework round that starts after a red CI the implementer answered `--ci-unrelated`, because the rerun was red too or GitHub refused it, is an unrelated round: its task IDs carry the marker `u` (`rNu`). An unrelated round does not count against `max_review_rounds`: it follows CI the change did not break, not review findings. Its limit is the head's: two reruns, then the hold `needs_input` above. A red CI the implementer did not answer starts a review round, which counts.
- When a merge requires a human, the approval is a GitHub review from a member listed in CODEOWNERS, not a button in Slack. A Slack button is suitable for reversible gates (approve the plan, unblock). Merge modes are described in section 4.8.
- The author's own approval. Without `[github_app]` istari opens pull requests as the user of `gh auth token` (section 11), and GitHub refuses a review of one's own pull request ("Can not approve your own pull request"). On a project where that user is the only human, the approve stage could then never pass. So, and only then, the approve stage also accepts `istari gate approve <approve task>` from the human whose GitHub login is the pull request's author:
  - `istari gate list` shows the approve task of a ticket in `awaiting_approval` (merge mode not `manual`) when no `[github_app]` is configured and no such approval stands at the pull request's current head.
  - Only a trusted member approves this way (section 4.5, `trusted`); anyone else is refused (`not_trusted`), and the message names who may approve. A trusted member who is not the pull request's author is refused and pointed to a GitHub review, which GitHub accepts from them. With `[github_app]` the pull request's author is the App, every human can review on GitHub, and `gate approve` on the approve task is refused, pointing to the GitHub review by a CODEOWNERS member.
  - The approval binds to the pull request's head commit: it is the event `gate.approved` (payload: the approver and the head) and a journal note naming the approver and the head. The merge stage goes on only while the approval names the current head; a push after it voids it, as a GitHub review of an older head does not count (section 4.9, step 5), and the gate shows again.
  - A GitHub review stays the way whenever it is possible: a GitHub review that approves the head completes the approve task as before.
- A human's rejection. `istari gate reject <approve task> "<reason>"` returns a ticket in `awaiting_approval` for rework (T9), as a GitHub review "Request changes" does. GitHub refuses that review from the pull request's author, so without the command the author cannot return the ticket. Only a human uses it: an agent's actor is refused with `human_only`. Only a trusted member uses it (section 4.5, `trusted`); anyone else is refused with `not_trusted`. It applies with or without `[github_app]`, and from any trusted member, not only the author. The reason is mandatory. Code ends the open tasks of the round, the approve task too, and starts a review round from `implement`. The round counts against `max_review_rounds`. When the ticket has used up its review rounds, the command is refused with `limit_reached` and changes nothing; a human grants no round with it. The reason goes to the journal as a note by that human: "returned for rework at the approve gate: <reason>". The brief of the next implementer lists it (section 4.6). The command is refused with `invalid_state` for a task that is not the open approve task of a ticket in `awaiting_approval`.
- The pipeline is defined declaratively in the repository's `.istari/pipeline.toml`; stages can be removed, added and made parallel.

If a ticket is too large, planner splits it into child tickets (sub-issues). Each of them goes through the check against the standard and its own pipeline. A child carries a key, a title, a body, its type and size, its needs and, if it belongs to another repository, that repository (section 7.6). The planner writes the body; code writes the table at its end: the child's type and size, the parent's priority, and the parent's repository unless the child names another. Before any child is created, code checks every child's body against the structural standard, with the same check as `istari ticket check` (section 4.5); a child that fails refuses the whole plan, naming the child's key and its deviations, and the planner fixes it in the same run. The parent stays in `in_progress` and moves to `done` when all child tickets are completed (T5, T12).

### 4.4 Working across several repositories

A typical case: a service lives in one repository, and one of its components is extracted into another. Both repositories belong to one project: they share a Slack channel, a budget and dependencies between tickets.

**Tickets.** A ticket always belongs to one repository: the issue, the branch and the PR live in it, and the rule "one ticket, one PR" is preserved. A piece of work that touches both repositories is filed like this (manually or by planner when splitting):

```
gh:acme/service#210  "Support the new report format"          parent, main repository
 ├─ gh:acme/component#57  "Add the format to the component"   child
 └─ gh:acme/service#211   "Use the new format"                child, needs: component#57
```

**Order.** A dependency between child tickets is defined through `needs` and comes in two kinds:

| Kind | Behavior | When to use |
|---|---|---|
| `hard` (default) | The dependent ticket starts (T3) only after the dependency is completed. Its brief includes the dependency's result: a commit or a version | The service consumes the component as a published version |
| `soft` | Both tickets proceed in parallel, the service is built against the component branch. The service merge (T11) additionally waits for the dependency to be completed | The contract is agreed in advance, speed is needed |

**How a ticket names a soft need.** A hard need goes on the line `- Needs:` under Dependencies (section 4.5). A soft need goes on a line of its own, `- Soft needs: gh:acme/component#57`, with the same forms of reference. A ticket on both lines is a hard need. istari stores the kind of each need. A soft need does not set the hold `waiting_dependency` (section 4.1): the dependent ticket starts and works while the need is open. Only its merge waits for the need (section 4.8).

**A soft need needs a link.** A soft need on a ticket of another repository is allowed only when one of the two repositories is the primary one of the project and the `link` of the other one is `package`, `submodule` or `path`. With `none`, without `link`, or between two repositories of which none is primary, the structural check refuses the ticket (section 4.5), and the ticket stays in `new` until a human describes the link or changes the need. A soft need on a ticket of the same repository needs no link.

**What counts as completion of the component.** Configured per repository: `done_when = "merged"` or `"released"`. In the second case the component ticket moves to `done` only after the release is published, and the dependent ticket receives the version number.

How istari finds the release. The reconcile reads the releases of each repository that has a ticket with the hold `waiting_release`. A release counts when it is published: not a draft and not a prerelease. It contains the merge commit when GitHub compares its tag with the commit as identical or behind. The oldest such release is the ticket's release; its tag is the version. istari records the version in the journal and fires T17. The brief of a dependent ticket gives the version with the merge commit.

The value is chosen automatically. On `istari repo add` istari looks at how the repositories are linked and proposes a setting, which a human confirms:

| What is found | Link type | `done_when` | Build in `soft` mode |
|---|---|---|---|
| a dependency with a version number in a manifest (`go.mod`, `package.json`, `pyproject.toml` and similar) | published package | `released` | the version is temporarily replaced with the component branch; before the merge the release version is restored |
| an entry in `.gitmodules` | git submodule | `merged` | the submodule points to the component branch; before the merge, to a commit from the main branch |
| a reference to a neighboring directory (`replace`, `file:`, `path =`) | local path | `merged` | the neighboring repository is attached on the component branch; before the merge, on a commit from its main branch |
| none of the above | link not determined | `merged` | `soft` mode is unavailable until a human describes the link |

**Who changes a soft link.** Code changes the `path` and `submodule` links. For `path`, istari attaches the sibling repository on the component branch. The agent can read this checkout but cannot write to it. Only the sibling checkout changes; this switch creates no commit on the dependent branch. For `submodule`, istari points the submodule to a commit on the component branch. Code commits the submodule change on the dependent branch, so CI builds against that component commit.

For `package`, the implementer agent changes the package manifest to use the component branch. The implementer commits the manifest change on the dependent branch, so CI builds against the component branch.

**When a soft link changes.** istari updates the link at the start of each run of the dependent ticket. Code updates `path` and `submodule`; the implementer agent makes the required package manifest changes. While the need is open, the link uses the component branch. A later run uses the component branch as fetched for that run.

After the need is `done`, istari updates the link once more before the dependent ticket merges. Code moves the `path` checkout to a commit from the component repository's main branch. This change creates no commit on the dependent branch. Code restores the submodule link to a main branch commit in a new commit on the dependent branch. The implementer agent restores the package manifest to the release version in a new commit on the dependent branch. A later run keeps the restored link while the need is `done`.

**The check before a soft dependent merge.** At a checkpoint, code checks whether a package manifest still names the component branch. Code prevents the merge while such a reference remains. The implementer agent must restore the release version and save a new checkpoint before the merge can proceed. This merge check permits work against the component branch while the need is open.

The merge waits for the need to be `done` and for the required link restoration. For `submodule` and `package`, the merge also waits for green CI on the new restore commit. Green CI on the earlier component branch link is not sufficient. If the dependent branch changes again, the existing rules require green CI on its current head (section 4.8).

**Workspace.** An agent writes only to the repository of its ticket. The other repositories of the project are attached to the workspace read-only, so that it can see the contract and the actual usage.

**A dependency discovered during the work.** If a worker in the service finds out that a change to the component is needed, it does not make the change itself. It creates a ticket in the component repository and puts its own ticket on hold `waiting_dependency`. The new ticket goes through the check against the standard and inherits the admission. When the component is ready, the hold is cleared automatically.

**Slack.** The project's work channel and decisions channel are shared by all repositories (section 6). The parent ticket and each child ticket have their own threads; the card shows the repository and links to the related tickets.

### 4.5 Ticket standard

Creating a ticket and working on it are separated. For istari it does not matter who created the ticket or how: a human in the tracker, an agent in a `claude` session after working on a specification together, a Slack message, or another agent in the course of its task. Only one thing matters: only a ticket that meets the standard gets into work.

**What the standard is.** Two files in the repository that the project can change: `.istari/ticket-standard.toml` is the schema that code checks, and `.istari/ticket-standard.md` holds the quality requirements for refiner.

| Part | What is checked | By whom |
|---|---|---|
| Structure | mandatory sections ("Context", "What needs to be done", "Acceptance criteria", "Out of scope"), ticket type, T-shirt size, priority, repository, links to dependencies (the lines `- Needs:` and `- Soft needs:`, section 4.4); the dependency graph has no cycles and no links to nonexistent tickets; a soft need on another repository has a link that is not `none`; the file paths mentioned exist in the repository | by code |
| Quality | the acceptance criteria are verifiable; there are no contradictions or ambiguities; the size matches the scope and does not exceed the allowed one; the modules and APIs mentioned exist in the code; the ticket does not duplicate or contradict tickets from the candidate list selected by code; the ticket links the documents its behaviour is defined in (spec sections, ADRs and so on) and does not contradict them; a ticket that changes documented behaviour says so, and the document change is part of its work and its acceptance criteria | by the refiner agent |

**Documents a ticket rests on.** A ticket's behaviour is defined in the repository's documents: the sources of truth its instructions file (`AGENTS.md` or the harness's equivalent) names, such as a spec, ADRs or a glossary. The list stays in the instructions file, not in istari's config, and the role instructions name no document of a repository. The ticket links the documents and sections it follows. A ticket that changes documented behaviour says so: the document change is part of its work and of its acceptance criteria. The refiner reports a ticket without the links, or one that changes documented behaviour without saying so, as a deviation.

**Check and refinement.** The structural check by code is performed for every ticket in `new`. The refiner is an agent run that costs money, so it works only on a ticket that is admitted once it meets the standard (see Admission): its author is trusted, it was created by an agent working on an admitted ticket, or a trusted member asked to admit it. A ticket of anyone else that falls short waits in `new` for a trusted member. For a ticket the refiner works on:

1. Structural check by code. Code fills in a missing priority with the default value.
2. Code selects duplicate candidates: open and recently completed tickets with matching paths, identifiers and keywords.
3. Refiner reads the ticket, the documents it links to, the code and the candidate list, checks the ticket against the documents and assesses the quality. It submits the result in structured form: verdict, size, list of deviations, list of assumptions.
4. The ticket meets the standard: it proceeds to admission.
5. The ticket does not meet the standard, but what is missing can be derived from its text and the code: refiner rewrites the ticket into the standard form. The original text is kept in a collapsed block at the end of the ticket, and a comment lists what was changed and which assumptions were made. Code checks that the original text is preserved verbatim and repeats the structural check.
6. Information is missing that cannot be derived: refiner asks the author questions in a ticket comment and in the decisions channel and sets the hold `needs_input`. After the answer the check is repeated.

Refiner does not change the meaning of the ticket and does not add requirements the author did not ask for. Everything it inferred is marked as an assumption.

**A document that is wrong.** When a document is wrong or in conflict with the ticket, the code or another source of truth, and the ticket does not say it changes that document, the agent asks with `istari ask` and the ticket is held `needs_input`; it does not implement either side silently. When the fix is a document change that stands on its own, the agent files a ticket in the format of this section, and the current ticket needs it. This holds for every role (section 7.6); the refiner and the planner are expected to catch it before implementation starts.

**Admission.** Meeting the standard is not yet permission to work: otherwise anyone who can create an issue would be launching agents. Transition T2 requires one of the following conditions:

- the ticket author is a trusted member of the project;
- the ticket was created by an agent while working on an already admitted ticket, as a child of a split (T5) or filed during the work; it inherits the parent's admission, and its budget as below;
- a trusted member admitted the ticket manually: with the label `istari:ready`, the command `/istari ready` or `istari ticket ready`. A ticket that does not meet the standard yet is refined first and admitted as soon as it does; the label is put back to `istari:new` with a comment that says so.

The T2 event names the condition that admitted the ticket in its payload: `rule` is `trusted_author`, `agent` with `parent`, the admitted ticket it was created on, or `human_admission`. The `create` transition (T1) of a ticket an agent creates has the agent as its actor, whatever login the tracker shows as the issue's author.

**The table's priority.** The priority in the ticket's table becomes its stored priority (section 4.9) when the ticket is admitted and has none yet; the author is recorded as the one who set it. A ticket created with `istari ticket create` gets its table's priority at once. A ticket the planner creates by splitting its ticket gets the parent's priority, unless its own table states another one. From then on the stored priority is the source: a later edit of the table does not change it. When the table and the stored priority differ, the journal says so once, naming both; nothing else happens, and the difference is not a deviation from the standard.

**The table's size.** The size in the ticket's table becomes its stored size when the ticket is admitted and has none yet; the author is recorded as the one who set it. istari writes it to the tracker as the `size:` label (section 4.7). A ticket that has a stored size keeps it, also when its table shows another size. The refiner and the planner can still change the size (section 4.7).

Trusted members are the project's `trusted` list (section 12); a project without the list, or with an empty one, trusts everyone with write access to the repository.

The project key `admission` (section 12) says whether the first condition applies. `"trusted"`, the default, admits a trusted author's ticket on its own. `"label"` admits a ticket only by a trusted member's manual admission or by inheritance from an admitted ticket: a trusted author is not enough, and until a trusted member admits it the ticket is checked against the standard and waits in `new` without a refiner run. Tickets already admitted when the mode changes stay as they are.

**Which tickets inherit the budget.** Admission is always inherited; the budget is not:

- A child of a split has a budget of its own, by its own size from `budget_usd` (section 4.7). The parent was split because it is too large to work on, and `XL` has no budget. What the planner spent on the parent stays on the parent and does not count against the children.
- A ticket an agent files while working on another ticket (a dependency, a problem found on the way) shares the budget of the ticket it was filed from: the runs of both count against one budget, of that ticket's size. An agent cannot escape its budget by filing tickets. A ticket filed while working on a child of a split shares that child's budget.
- A ticket an agent filed gets a budget of its own, by its own size, once a trusted member admits it with `istari ticket ready`: the member has judged it a piece of work of its own. The command does this in `new` and in any later unfinished state, since the ticket was usually admitted by inheritance already; past `new` it changes no state. Each run counts against the budget its ticket spent from when the run started: the runs before the admission stay on the budget of the ticket it was filed from, the runs after it count against its own. The ticket's journal says so, naming the member, and the event `ticket.budget_owned` records it with the actor. A second `istari ticket ready` changes nothing. Until a human admits it this way, the ticket keeps sharing the budget; the label `istari:ready` and `/istari ready` do not change it. The children of a split are not affected.

**Changes after admission.** Editing a ticket in `ready` triggers the check again (T15). Editing at later stages does not change the state: the worker receives the edit as a message in the thread.

**Checking in advance.** `istari ticket check` shows the deviations from the standard without changing anything. An agent with which a human is writing a specification can call it before creating the ticket.

### 4.6 The ticket as a journal and resuming work

**Request policy.** A repository can enable structured questions in the pipeline file. The policy applies to new agent requests.
Existing questions, system holds and repositories without the policy keep their previous behavior.
The journal retains the route, recipient, author, evidence and answer. Retries use the original question ID.
The local Decisions queue works without Slack. The configured decisions channel receives the normal question event.

```toml
[requests]
owner = "alex"
coordinator = "sam"
language = "ru"
go_format = true
```

Use a tracker login for each recipient. The owner and language are required. The language is `ru` or `en`.
The coordinator is optional. The daemon checks project trust before routing technical requests.
If the coordinator is missing or unavailable, the owner receives the queued request with a warning.
Only the named recipient can answer the routed question. A technical answer cannot approve requirements or a spec change.
A requirement change still uses the spec approval process. No new role or permanent agent is created.

An agent sends one question of up to 200 characters and separate context.
A report belongs in a checkpoint. An owner decision needs two or more choices, a consequence for each choice, a valid recommendation and a reason.
For example, use the following command for a Russian project.

```sh
istari ask 'Какой срок хранения выбрать?' --kind owner --context 'Срок влияет на доступный объём диска.' \
  --option '7 дней | Расход места ниже' --option '30 дней | Доступна история за месяц' \
  --recommend 1 --reason 'Места хватит на все проекты.'
```

Use `--kind technical --context "…"` for diagnostic evidence.
Use `istari ask "Waiting" --kind dependency --dependency gh:acme/web#7` for an existing open hard need during planning or implementation.
The daemon uses `waiting_dependency`. It resumes through the dependency check and creates no question.

**Format recovery.** The implementer saves a checkpoint and uses `--kind format` with evidence for a failed format check.
The pipeline pass checks inactive worktrees on hold. It requires explicit `go_format` permission and the checkpoint check `test -z "$(gofmt -l .)"`.
Only changed regular Go files in the matching worktree qualify. The daemon checks the snapshot, branch, base and content before writing.
It sends file bytes to gofmt. Question text cannot select a command. The repair has a two-minute limit.
The daemon records intent once per content tree. It verifies formatting and saves a checkpoint before answering only the matching question.
If permission, evidence or verification is missing, the original question stays available for human action.
An interrupted attempt stays visible without a second write. New content requires a fresh checkpoint.
This procedure does not waive later checks, holds, dependencies, budgets or review.

**Direct evidence.** The journal records complete accepted findings, discarded findings with reasons, stable finding IDs, replies, axis summaries and verdict. Every report records base, candidate and round.
It also records the delivery intent and publication evidence of section 4.8. Recovery reconstructs delivery from this journal and remote refs.
Work state and journal show delivery mode, target, base, candidate, published SHA, step, check results, findings and verdict.

Work on a ticket can be interrupted at any moment. Another implementer can resume from durable requirements, recovery metadata and content. Unpublished recovery content requires the local repository clone. Published branch content can be recovered on another machine. The durable places are:

| Durable | What it stores |
|---|---|
| Ticket | requirements, decisions, questions and answers, assumptions, plan, checkpoints, state |
| Local repository clone | immutable recovery snapshots and recovery metadata, including unfinished content |
| Branch | committed delivery content |
| PR | review and comments on the code |

| Expendable | What happens when it is lost |
|---|---|
| Slack | the conversation is lost; decisions and answers are already recorded in the ticket |
| Harness session and its context | a new run starts from the ticket and the branch |
| Workspace | recreated from the branch and the latest complete local snapshot while the clone remains |
| istari database | restored from the tracker with the `istari recover` command |

**Ticket journal.** These are comments of a fixed form in the ticket itself. istari writes them on agent commands and on events in Slack.

| Entry | When it appears | Who creates it |
|---|---|---|
| Question and answer | the agent asked, a human answered | the agent — `istari ask`; istari records the answer verbatim, with the question's id, the author and a link to the message (rules below) |
| Decision | a choice between options is needed | the agent prepares a decision card, a human chooses an option; or a human does it directly — with a 📌 reaction on a message or `/istari decide` |
| Assumption | the agent decided on its own in `decide` mode | the agent — `istari assume` |
| Plan | the plan stage is complete | planner |
| Seams | the plan is recorded and `plan_gate` is off: the seams of the plan, which no human approved (section 7.6) | istari, from the planner's plan. It is not an assumption: it does not count for `max_assumptions` and does not block auto-merge (section 4.8) |
| Size change | the refiner or the planner changed the size of the ticket (section 4.7): the old size, the new size and the reason | istari, from the refiner's or the planner's result. It is not an assumption: it does not count for `max_assumptions` and does not block auto-merge (section 4.8) |
| Checkpoint | recovery content is saved | implementer — `istari checkpoint`: what is done and what is next. Code adds the full snapshot ID, content identity, reason, available check results and changed files |
| Review result | the review stage is complete | reviewer; details stay in the PR |
| Reply | the implementer answers a finding of the latest review: why it is not a flaw in this place (section 7.6) | implementer — `istari review reply --finding <n> "<why>"`; code adds the review task, and refuses a number that is not a finding of the latest review |
| Transition | the state or the hold changed | istari |
| Note | istari noticed something that cost no attempt, e.g. a review handed out before its ticket was in review (section 4.2); also a human's rejection at the approve gate, with its reason (`istari gate reject`, section 4.3), recorded as that human's note | istari |
| CI failure | verify saw a failed check on the pull request's head (section 4.3); once more when the rerun of that head fails too | istari: the check's name, the commit, a link to the run and the end of the failure output, with a mark when it was cut; or why the log could not be read; for a failed rerun, that the rerun failed too |
| Comment | a trusted member commented on the issue while the ticket is in work (`planning` up to `awaiting_approval`) and the comment is not the answer to an open question; the comment of anyone else is not an entry | istari: the comment verbatim, with its author and a link |

A decision that changes the requirements is also written into the ticket text. The text always describes the current task, and the journal explains how it was arrived at.

**Decision card.** Free discussion in a thread does not get into the ticket by itself: the model could record as a decision something people did not agree on. Instead, the agent prepares a decision card and a human chooses.

The card has a mandatory schema:

| Section | Content |
|---|---|
| Problem | what needs to be decided and why it blocks the work or affects the result |
| Current state | how things stand now: what is in the code and in the ticket, what the constraints are, what has already been said in the discussion |
| Options A, B, C… | at least two. For each: the gist, consequences, T-shirt size, risks, what will have to change |
| Recommendation | which option the agent advises and why: arguments, explanations, under what conditions it would choose another |

The agent passes the card as structured data (`istari decide --propose --file card.yaml`). istari validates it against the schema and rejects an incomplete one: without a description of the current state, with a single option, or without reasoning for the recommendation.

**How a decision is made.**

1. The agent prepares a card when the discussion has reached a fork or when it needs a choice between options itself. A question of the "what should be done" kind is always framed as a card; `istari ask` remains for factual questions.
2. The card is first saved in the ticket as proposed, then published in the project's decisions channel with buttons: "A", "B", "C" (one per option, the recommended one is marked), "Propose an option" and "Defer".
3. An option button accepts that option; a comment can be added to the choice.
4. "Propose an option" opens a form where a human describes their own option. The agent adds it to the card under the next letter, evaluates it on the same points as the others, changes the recommendation if necessary and publishes the updated card. The decision is made by choosing in the updated card.
5. "Defer" leaves the card open. The ticket that needs this decision stays on hold, and agents move on to other tickets. A deferred card appears in the morning report every day until a choice is made on it. An erroneous card is closed with the `/istari decide --dismiss` command.
6. The decision is recorded in the ticket: the whole card, the chosen option, who chose it, the comment. Rejected options stay in the entry, so that it is visible later what was considered and why it was rejected.
7. Until a choice is made, the agent does not rely on the card. If work depends on the decision, the ticket stays on the `needs_input` hold.
8. Only a project member with a linked account can choose. A choice can also be made in the tracker, with a comment on the card.

If the agent is not taking part in the discussion (only humans are talking in the thread), a card can be requested with a 📝 reaction on the thread or with the `/istari decide --propose` command. The refiner prepares it as a task of this ticket.

Directly, without confirmation, the agent records only assumptions (`istari assume`): they are marked as its own and are visible during review.

**Summary.** In the ticket body istari maintains a "Work state" block: stage, branch, PR, last checkpoint, open questions, assumptions, next step. The assumptions row lists the agents' assumptions (`istari assume`); the seams entry and a size change are not assumptions and are not in it. Code assembles the block from the fields of journal entries, without retelling by the model, and updates it on every entry. From it a human understands in a minute where the ticket is; an agent starts from it.

**Rules.**

- A question is first recorded in the ticket, then published in Slack. It can be answered in the question's thread in Slack, with a comment in the ticket, with `istari ticket answer`, or on the Decisions screen of the TUI.
- An answer in a comment: while a ticket has an open question, in any unfinished state (`new` included), the sync takes the next comment of a trusted member (section 4.4) that has no `istari:journal` marker as an answer. istari's own comments carry the marker, also when they are posted under the same login as a human's; anyone else's comment answers nothing and stays out of the journal. A comment answers one question, and only one posted before it: the open question whose id it names, else the oldest open one. A trusted comment with no such question left, also one posted before the question but synced after it, is a Comment entry, as above.
- An answer from the CLI: `istari ticket answer <ref> [--question <id>] ("<text>" | --reject "<reason>")`, for a human only (an agent's actor is refused with `human_only`). It records the same entry, with the CLI's actor as its author; `--question` names the question, and an id that is not an open question is refused. `--reject` rejects a spec change (section 4.3).
- The `needs_input` hold is lifted only after the answer is recorded in the ticket, and only once every open question has an answer. A hold of another reason stays. The next run's brief lists each question with its answer, however long the journal is; the "Work state" block lists only the questions still open.
- The agent gets its brief only from durable sources. A Slack discussion not recorded in the ticket does not exist for agents.
- A checkpoint is an immutable local recovery snapshot under a private Git ref in the repository clone. Saving does not move HEAD, change the worktree index or push the ticket branch. Each save has a full snapshot ID, content tree ID, completed work, remaining work, reason and available check results. Unavailable results stay unknown. A green slice requires no checkpoint, commit or push. Recovery saves are separate from TDD evidence.
- The private ref publishes complete content and metadata together. Unreferenced objects from interrupted saves are not recovery points. Recovery rebuilds missing local journal entries from complete refs and does not duplicate entries already present.
- Snapshots survive daemon restart, implementer change and worktree loss while the local clone remains. Machine loss or clone loss removes local snapshots. Local snapshots do not provide remote backup. Legacy journal checkpoints still name branch commits.
- Continuing a harness session is an optimization, not a necessity. No stage relies on it.

**Resuming.** The agent crashed, the lease expired, the machine rebooted, the ticket sat paused for a month, the istari database was lost — the sequence is the same:

1. istari reads the ticket state and the summary from the tracker.
2. It creates a workspace from the ticket branch and restores the latest complete local snapshot before branch integration. Existing newer edits must stay available. Recovery conflicts name the affected paths and block destructive restoration and main integration. A failed fetch of the remote is tried once more; when it fails again, the run starts on the branch as it is, and the journal records that the main branch was not merged and why.
3. It assembles the brief from the ticket text, the journal and the PR using a template. If the journal is long, code takes all decisions and assumptions, the last plan, the latest checkpoints, and the comments and humans' notes newer than the latest checkpoint; the model is not used to compress the journal.
4. The new run continues from the next step of the last checkpoint.

When a lease expires, this happens automatically. Manually: `istari ticket resume` or `r` on the Decisions screen.

### 4.7 Size estimation

Tickets are estimated only in T-shirt sizes. There are no hours, days or story points in istari: not in tickets, not in decision cards, not in reports.

| Size | Scope |
|---|---|
| `XS` | a change in one place: config, text, one function. One slice |
| `S` | one module, one or two slices, one seam |
| `M` | several slices in one module or two related modules |
| `L` | several modules, a new interface between them, many slices |
| `XL` | more than one PR. Does not go into work: the ticket is split |

**Who estimates.** The size is set by the refiner when checking the ticket; it is a mandatory field of the ticket standard. If the author specified the size, the refiner checks it and, if it differs, corrects it with an explanation in a comment. The planner can change the estimate after studying the code; the implementer can report that the size turned out to be larger. Every change is recorded in the ticket journal: a change of the refiner or the planner is a size change entry (section 4.6), with the old size, the new size and the reason. A ticket that is admitted without a refiner run and has no size gets the size of its table at admission (section 4.5); the refiner and the planner can change it later.

**Where it is stored.** In the tracker — the `size:M` label. In GitHub Issues it is a label, in Linear and Jira — an estimate field configured for the T-shirt scale.

A trusted member can raise the size with `istari ticket size <ref> <size>` (section 7.5). The operation changes the tracker label and the stored size. The budget follows the new size.

**What the size affects.**

- **Budget.** The spending limit for a ticket is taken from the `budget_usd` table by size.
- **Splitting.** A ticket larger than `max_size` (`L` by default) must be split by the planner into child tickets (T5). `XL` is never executed.
- **Auto-merge.** In `auto` mode, only tickets no larger than `auto_max_size` are merged without a human (section 4.8).
- **Decision cards.** The cost of each option is given as a size, not as time.

### 4.8 Merging PRs

**Direct publication.** The PR rules below apply to `pull_request` mode. Direct mode uses this publication contract and the unchanged auto restrictions below.
The daemon serializes delivery by remote repository and target ref. Immediately before publication, it rechecks holds, dependencies, restored component links, budgets, approval policy and current candidate evidence.
Required CI also requires green checks and statuses for the recorded base before publication. Absent or pending base CI uses `target_ci_timeout` and holds `needs_input` on timeout. Red base CI holds publication until a human repairs the base and CI is green.

The daemon fetches the remote target again. If it differs from the base, code rebuilds the squash candidate against the new target.
A rebuild invalidates checks, review and human approval. Code repeats all local final checks and agent review, then approval if required.
A rebuild conflict records affected files and returns the ticket for rework in its own worktree. The remote stays unchanged.
Conflict rounds retain existing budget and attempt rules. Rebuilds never spend another ticket's budget. Each rebuilt candidate requires review of its entire diff.

Only daemon code uses remote credentials. The agent token cannot publish target or candidate refs.
The daemon publishes the exact accepted candidate with a normal fast-forward push. It never force pushes the target.
A concurrent remote change causes refusal and rebuild. Branch protection remains authoritative.
A protection refusal holds `needs_input`, names the remote error and preserves the candidate for retry.

**Intent and reconciliation.** Before the push, code journals a delivery intent with a stable operation ID, target, base, candidate and all gate/check/review evidence.
After the push, code reads the remote. It confirms the candidate is the target tip or an ancestor before recording published SHA and delivery success.
An unknown push outcome enters reconciliation, not another unconditional publication. On restart or `recover`, code reconstructs from the ticket journal and remote refs.
An already published candidate is never published again. If remote history cannot prove the outcome, code holds `needs_input` and preserves work.
Code preserves candidate refs until completion and safe cleanup. An issue close, local SHA or successful push exit alone does not prove publication.

**Published target CI.** With `require_ci = true`, code polls checks and statuses for the exact published SHA. The target delivery queue stays blocked until these are green.
Red or cancelled CI, or absent or pending CI at `target_ci_timeout`, holds `needs_input` and prevents `done`.
Code durably records output links, failure details and the timeout deadline. Recovery retains the deadline. The same durable timeout policy applies to required base CI.
A trusted human can rerun CI. Green CI on the same SHA resumes completion.
Failed published work is not automatically reverted or republished. A human can authorize a separate repair ticket and its delivery while this target is blocked.
With `require_ci = false`, code reports actual CI but does not wait. Local checks and agent review remain mandatory in both cases.

**Direct completion.** T11 requires confirmed publication, required target CI and all normal completion conditions.
For `done_when = released`, retain `waiting_release` until a release contains the published commit. Do not release dependents before the normal done condition.
Human issue closure cannot mark unconfirmed direct delivery successful. Record closure separately and reconcile publication; the PR-specific T16 shortcut does not apply.
Cleanup safety, cancellation, permissions, budgets and release rules remain. The direct merge task performs delivery.

CI is required by default. A repository can set `[merge] require_ci = false` to make CI optional in istari.
In this mode, absent, pending and failed CI do not block verification, approval or merge. Code does not set the no-CI hold.
This policy also applies after recovery and to the CI of the main branch in auto mode. The actual CI status remains visible.
Review, approval, head and round checks still apply. GitHub branch protection and required checks remain authoritative.
When GitHub refuses a merge, istari reports the refusal and does not record a successful merge.
The green CI requirements below apply when `require_ci` is true.

The merge mode is set in the config (`[defaults.merge]`, overridden in the repository's `.istari/pipeline.toml`).

| Mode | Who approves | Who merges | When the ticket moves to `done` |
|---|---|---|---|
| `manual` | a human | a human | when istari sees that the PR is merged |
| `after_approval` (default) | a human, GitHub review; without `[github_app]` the pull request's author, a trusted member, with `istari gate approve` (section 4.3) | istari, right after approval | after the merge |
| `auto` | nobody: a passed agent review and green CI are enough | istari | after the merge |

**Restrictions of `auto` mode.** Only a PR for which all of the following hold at once is merged without a human:

- the ticket size is no larger than `auto_max_size` (`S` by default);
- the reviewer left no findings, CI is green;
- the change does not touch paths from the `irreversible_paths` list in the config (migrations, data schemas, public interfaces, infrastructure). Code checks this against the diff; the Merge Danger section written by the agent can only tighten the conclusion, not relax it;
- the number of changed lines (additions plus deletions) and files fits within the limits for the ticket size, `[defaults.merge.auto_max_lines]` and `[defaults.merge.auto_max_files]` (section 12); a table in the config overrides only the sizes it names;
- during the work the agents recorded no assumptions awaiting human verification. The seams entry of the planner (section 4.6) is not such an assumption: the reviewer checks the tests at the seams, and the seams do not change the scope of the ticket. A journal written before the seams entry had its own kind keeps it as an assumption with the text "Seams agreed by the planner, without a human:" right after the plan of the same planner; istari reads that entry as the seams entry too. A size change of the refiner or the planner (section 4.6) is not such an assumption either: the condition `size` and the line and file limits above already check the new size. A journal written before the size change had its own kind keeps it as an assumption with the text "Size <from> → <to>:" from the refiner or the planner; istari reads that entry as a size change too. An assumption with the same text from another agent (`istari assume`) stays an assumption;
- the last CI run on the head of the default branch is complete and green. This condition is not a refusal: while it is not met, the merge waits (see "The CI of the main branch" below).

A PR that fails at least one of the other conditions waits for a human as in `after_approval` mode; the journal and an event name each failed condition. The reason is shown in the ticket card in Slack and on the Decisions tab.

**The CI of the main branch.** In auto mode, istari merges a PR only when the last CI run on the head of the default branch is complete and green. A human merges only after the CI of main is green, so that a second change does not hide the cause of a red main. Auto mode does the same.

- The PR watch reads the head of the default branch and its CI state with one GraphQL request. The CI state includes the check runs and the commit statuses.
- A ticket waits for an auto merge when its repository uses auto mode and the ticket is `in_review` or `awaiting_approval`. The PR watch reads the head of main once per repository and poll. It reads it only when at least one ticket of that repository waits for an auto merge (section 5).
- The CI of main is not green when it runs, is red or has no checks. It is also not green when the PR watch did not read it yet. A cancelled CI run counts as red.
- When a PR meets each condition above and the CI of main is not green, istari does not merge or refuse the PR. In this case, istari writes no `merge.auto_refused` event, and the merge waits, as for a PR head whose CI has no state yet.
- The event `merge.auto_waited` records the wait once for each head of the PR, head of main and state of the CI of main.
- When the PR watch cannot read the head of main, it keeps the state that it read last and records the cause. While the merge waits, the waiting value of the ticket shows this cause (section 9).
- The merge continues on the first reconcile after the PR watch reads that the CI of main is green.
- After istari merges a PR, the other PRs of that repository wait. They wait until the PR watch reads the new head of main and its CI is green.
- When a PR fails a condition, istari refuses it, also while the CI of main is not green.
- A human can still approve and merge while the merge waits (see "A human merges first").

**A human merges first.** In every mode a human may merge the ticket's PR before istari does, also while the ticket is still in `in_progress` or `in_review`. When istari sees that the PR is merged, the ticket moves to `done` (T11, actor `system`), whoever merged it; istari's own review and approval steps that had not run yet are skipped, because the human who merged had the last word. istari sees the merge in two places, whichever comes first:

- the PR watch records `vcs.closed` with `merged: true`;
- sync finds the ticket's issue closed (GitHub closes it through `Closes #n`). Before reading a closed issue as a human's close (T13 or T16), sync asks whether the ticket's PR is merged; if it is, it fires T11 instead, and the issue stays closed as completed with the label `istari:done`. A ticket with the hold `waiting_release` has a merged PR already: section 4.1, T16, tells how sync reads the closes of its issue.

A ticket that is already `done` ignores the second sighting. A ticket that an earlier version canceled because of a human's merge (its PR merged, its issue closed by that merge) is repaired to `done` on the next sync through T11 from `canceled`, with a `ticket.transitioned` event in the log. A ticket that an earlier version canceled because a human closed its issue as completed is repaired the same way, through T16 from `canceled` (actor `system`), unless a human set its label `istari:canceled`; sync reads the close reason of a canceled ticket's issue once for this. A PR closed without a merge changes nothing; a closed issue of a ticket without a merged PR is read by its close reason (section 4.1): T16 for completed, T13 for not planned or a duplicate. Merges made outside GitHub are not seen.

**A soft need.** istari does not merge a ticket's pull request while one of its soft needs is not `done`, in every merge mode (section 4.4). The approve stage goes on as before; the merge task waits. The journal records once per need that the merge waits for it.

After every soft need is `done`, istari performs the link restoration specified in section 4.4. The merge still waits while a package manifest names the component branch. For a submodule or package manifest restore, the merge waits for green CI on the new restore commit. CI on the earlier component branch link does not satisfy this condition. The merge proceeds on the first reconcile after these conditions and the other merge conditions are met. A canceled soft need keeps the merge waiting until a human changes the needs.

istari does not stop a merge by a human. GitHub lets istari block it only with a required check. A human who merges has the last word (see "A human merges first"). In `manual` mode, the journal tells the human which soft needs, link restorations or CI results still prevent the merge.

**A pull request in conflict.** A merge into the main branch can leave the open PR of another ticket in conflict. The PR watch reads GitHub's `mergeable` and `mergeable_state` with the PR, again whenever the head or the base moved; `dirty` means conflicts. A ticket in `in_review` or `awaiting_approval` whose PR is `dirty` at istari's current head returns to `in_progress` through T10 `merge_failed`: the open tasks of its round (review, approve, merge) are canceled, and a conflict round starts from `implement`, whose run merges the main branch and resolves the conflict first (section 4.6, step 2). The journal records the conflict once per head, naming the PR and the head; GitHub does not name the files, so the implement run, whose merge finds them, records them in the journal once and its brief lists them. The review of the conflict round looks only at the conflict resolution. While GitHub has not computed `mergeable` yet (`null`), nothing changes; a reading for a head istari has already replaced is stale and ignored. A ticket in `in_progress` whose implement task is completed and whose verify waits gets the same conflict round when its PR is `dirty` at istari's current head: the verify task is canceled, a conflict round starts from `implement`, and the journal records the conflict once per head. The ticket is in `in_progress` already, so no transition fires. This check comes before verify: a conflict wins over the rule "no CI 10 minutes after the last push" (section 4.3). A ticket in `in_progress` whose implementer still works is left alone: its run merges the main branch anyway. A conflict round does not count against `max_review_rounds` (section 4.3).

**After the merge** in any mode: the ticket is closed, the branch is deleted, the worktree is deleted (section 7.2), dependent tickets get a readiness signal.

**The merge method** is set by the `method` parameter: `squash`, `merge` or `rebase`.

### 4.9 Ticket coordination

Nobody assigns tasks, so the links between tickets, their order and their conflicts are managed by three layers: the ticket author, the agents at their stages and the scheduler. There is no separate coordinator agent.

**Priority.** Every ticket has a priority:

| Priority | Meaning |
|---|---|
| `P0` | urgent: taken by the very first slot that frees up |
| `P1` | important |
| `P2` | normal, the default |
| `P3` | when there is time |

- The priority is set by a human: the ticket author or a project member. Agents do not change it. If the author did not specify a priority, code substitutes the default value from the config.
- In the tracker it is stored as a `priority:P1` label or as a native priority field. It is first taken from the ticket's table on admission or creation (section 4.5); after that the stored priority is the source, and a later edit of the table does not override it.
- The queue is ordered by priority, and by age when priorities are equal.
- Priority is inherited down the dependencies: if a `P0` is waiting for a `P3` ticket, that ticket is executed as `P0`. Otherwise urgent work would be stuck behind non-urgent work.
- Priority does not interrupt work in progress: a `P0` gets the next free slot.

**Layer 1. The author defines the graph.** The links are best seen by whoever writes the specification. A set of tickets from one specification is created with a single call `istari ticket create --file plan.yaml`: in the file every ticket has a key, and `needs` links refer to the keys of its neighbors or to existing tickets. On intake istari validates the graph: no cycles, no references to nonexistent or cancelled tickets.

**Layer 2. The agents at their stages.**

- **The refiner assesses duplicates and contradictions.** Candidates are selected by code (section 4.5); the refiner reads only them. A found duplicate or contradiction is not resolved silently: the refiner prepares a decision card with options (merge them, close as a duplicate, keep both and link them through `needs`).
- **The planner declares the change zone.** The plan is submitted in structured form (`istari plan submit`): slices, seams, change zone. Code validates it against the schema, checks that the zone's paths exist or are marked as new, and that the number of files in the zone matches the ticket size; on a mismatch the size is revised.
- **The implementer discovers dependencies along the way.** If a change outside the ticket is needed, it creates a dependency ticket (section 4.4).

**Layer 3. The scheduler.** It runs as ordinary code, without a model.

| Mechanism | What it does |
|---|---|
| Change zones | A ticket whose zone overlaps the zone of a ticket in progress does not start development: it gets the `waiting_zone` hold and starts when the first one is merged. Which one goes first is decided by priority and age. A split parent (T5) has no zone: the zone of its split plan does not count, and its children declare their own zones |
| Leaving the zone | At every checkpoint the Runner compares the actual changes with the declared zone. Leaving it extends the zone and is recorded in the journal. If the extended zone touches another ticket in progress, the ticket with the lower priority stops at this checkpoint |
| Merge queue | PRs of one repository are merged one at a time: the branch is updated from the main branch, CI is run again, then the merge. Code does not fix a conflict or red CI: the ticket is returned for rework (T10) |
| Post-merge notification | Tickets in progress whose zones overlap the just-merged changes get a journal entry with the list of commits and update their branch at the next safe integration after recovery |
| Plan freshness | A plan is written at the moment the ticket starts, not in advance, so only what is already running in parallel can go stale; this case is covered by the notification |

**Merge conflict.** Only code performs the merge, but it does not try to resolve conflicts.

1. Code updates the ticket branch from the main branch.
2. No conflicts — code runs CI again and merges. The model is not involved.
3. There is a conflict or CI turned red — code rolls back the attempt, and the ticket returns to `in_progress` (T10). The implementer resolves the conflict in the same worktree, runs the checks and saves a checkpoint.
4. The reviewer checks only the conflict resolution: the difference between the previously approved state and the new one, without the changes that came from the main branch.
5. Human approval is required again: the code has changed since their review. In `auto` mode the PR goes through the auto-merge conditions again (section 4.8).

The behavior on zone overlap is set by the `zones` parameter: `serialize` (the default, as described above), `warn` (tickets run in parallel, the overlap is shown in Slack and the TUI) or `off`.

**What is left to the human.** A view of the whole set of tickets: whether together they lead where they should, and whether there are links not visible from any single ticket. This is served by the Tickets tab, the `istari ticket deps` command and the morning report, which includes tickets waiting because of zone overlap. A separate agent role for reviewing the whole backlog is not part of the first version: it is worth adding if such cases turn out to be frequent in practice.

---

## 5. Ticket systems

```go
type TicketProvider interface {
    Get(ctx, ref TicketRef) (Ticket, error)
    List(ctx, q Query) ([]Ticket, error)
    Create(ctx, draft TicketDraft) (Ticket, error)
    SetState(ctx, ref TicketRef, s State) error
    Comment(ctx, ref TicketRef, body string) (CommentRef, error)
    Link(ctx, ref TicketRef, l Link) error           // PR, Slack thread, child ticket
    Subscribe(ctx) (<-chan TicketEvent, error)        // webhooks or polling
    Capabilities() Caps                               // sub-issues, custom states, webhooks
}
```

- The adapter is compiled into the binary and selected in the project config. First version: `github`. Then `linear`, `jira`.
- A ticket reference always carries the provider prefix (`gh:`, `lin:`, `jira:`), so that projects with different trackers can live in one installation.
- The mapping of istari states to tracker states is in the adapter config. For GitHub these are labels, for Linear and Jira they are native statuses.
- Echo suppression: the adapter marks its own writes and ignores webhooks about them.
- The ticket tracker and the code hosting are independent adapters: tickets can be in Linear while PRs are in GitHub.
- GitHub's request quota (5,000 REST requests an hour per token) is shared by the ticket sync, the PR watch, the journal, labels, file reads and the operator's own `gh`. All of the daemon's GitHub clients send through one transport that counts the requests by kind and reads `X-RateLimit-*`; `istari doctor` shows the last hour's counts and the quota left in a `github requests` row. Repeated reads are conditional (`If-None-Match` with the last ETag), so an unchanged answer (304) costs nothing. The read of the CI of the main head (section 4.8) is one GraphQL request per repository and poll, and the PR watch sends it only on a poll where at least one ticket of that repository waits for an auto merge; GitHub counts it against the GraphQL quota, and it cannot be conditional. Done and canceled tickets and merged or closed pull requests are not read again; a `.istari/` file of the default branch is read once per commit of that branch. While fewer than 100 requests are left, the sync and the PR watch wait until `X-RateLimit-Reset` and the daemon logs it once; a read that GitHub refuses for the rate limit (403 or 429) means "later", not that the request was wrong: a submit that needed it is answered `rate_limited` and is sent again.
- Tracker and code host writes survive a short outage. The adapter retries a write that fails with a server error (5xx), a rate limit (429, or 403 with an exhausted rate limit or a `Retry-After`) or a network error a few times with a backoff, inside the call. What still fails is reported as unavailable (`tickets.ErrUnavailable`); any other 4xx is an error at once, without a retry. A write that an agent's submit makes is not queued: the run yields and the next run does it again (section 4.2). The daemon log names the write that failed (what it is and on which ticket) and says that it is tried again when the task is handed out next.

---

## 6. Slack

**Slack is only a communication channel.** It is where questions are asked, discussions happen and notifications are sent. Nothing needed for the work is stored only in Slack: the results of communication are written to the ticket (section 4.6).

**Channels.** There are three kinds. The split is needed so that agent chatter does not drown out what requires a human.

| Channel | How many | Purpose | Who writes | Who reads | Notifications |
|---|---|---|---|---|---|
| `#<project>-agents` — work channel | one per project, shared by all its repositories | work progress: one thread per ticket, agents communicate in it | istari (ticket cards), agents (in threads), humans (replies in threads and new assignments) | project members, optionally | recommended to turn off |
| `#<project>-decisions` — decisions channel | one per project | only what is waiting for a human, plus the morning report | istari; humans reply in message threads | those who make decisions on the project | turn on for all messages |
| `#agents-ops` — ops channel | one per installation | failures of the system itself | istari only | whoever maintains istari | turn on |

Channel names are set in the config and can be anything: istari requires neither a prefix nor a particular scheme. The names in this document are an example: the channels of one project start with its name and therefore sit next to each other in the list.

A single `istari` app runs in Slack. Agents write through it under the name of their role (`implementer-2`, `reviewer-1`); they have no separate accounts. Channels can be private: decision rights are determined by the link between an account and the project anyway, not by channel membership.

**What goes where.**

| Message | Channel | Form |
|---|---|---|
| Ticket card: stage, size, priority, PR, CI, spend | work | root message of the thread, updated in place |
| Stage change, plan, review outcome, agent-to-agent messages | work | replies in the ticket thread |
| New assignment from a human (`@istari …`) | work | message in the channel; a ticket and its thread are created from it |
| Decision card with buttons | decisions | separate message; a link to it in the ticket thread |
| Factual question from an agent | decisions | separate message; the answer goes in its thread |
| PR ready for human review | decisions | separate message with a link and the Merge Danger section |
| Hold that requires action: budget, attempts exhausted | decisions | separate message with buttons (raise budget, restart, cancel) |
| Ticket from an untrusted author is waiting for admission | decisions | separate message with an admission button |
| Morning report | decisions | separate message |
| Daemon or harness failure, lost lease, tracker sync error, worktree not removed, daily budget exhausted | ops | separate message |

Rules:

- In the decisions channel every message mentions the person whose action is awaited: the ticket author, or, if the author is not a project member, the default project owner from the config. Once the action is done, the message is marked as closed and collapsed to one line.
- Discussion of a decision card or a question happens in the thread of that message in the decisions channel. The agent that asked the question receives replies from there the same way as from the ticket thread.
- Checkpoints and tool calls are not published to Slack: they are in the ticket journal and in the TUI.
- When a ticket is finished, its card in the work channel gets the outcome and a link to the merged PR; the thread remains as an archive of the conversation.
- The Decisions tab in the TUI shows the same as the decisions channel.

For a small installation the decisions channel does not have to be separate: if only the work channel is set in the project config, such messages go to it as separate messages outside threads.

**Who creates this and when.**

| What | Who | When | How |
|---|---|---|---|
| Slack app | the person installing istari; needs the right to install apps in the Slack workspace | once per installation | `istari slack setup` |
| Ops channel | istari | at the same time, right after the app is installed | created automatically |
| Work channel and decisions channel of the project | istari | on `istari init` in the repository | created automatically, or existing ones are connected |
| Linking of people's accounts | each member themselves | before the first decision in Slack | `istari user link` |

The app is created by a human: Slack does not let a program create an app and obtain its tokens without a user of the Slack workspace taking part. `istari slack setup` reduces this to a few steps:

1. The command prints the app manifest: name, permissions, the `/istari` slash command, Socket Mode and interactive components enabled.
2. The person opens the app creation page in Slack, chooses "from a manifest", pastes it and installs the app into the Slack workspace. If app approval is enabled in the Slack workspace, this step requires administrator approval.
3. The person copies the two tokens that Slack issues: the app token for Socket Mode and the bot token.
4. The command accepts the tokens, verifies them with a request to Slack, saves them in the system secret store and creates the ops channel.

The project channels are created by istari itself on `istari init`: the app has the right to create channels and invite people to them. It sets the channel descriptions, invites the project owner and publishes a short help message in the work channel. The names are taken from the config; if a channel with that name already exists, istari joins it and changes nothing in it. A private channel created by a human is connected differently: the person invites the app to it and specifies the name in the config.

`istari doctor` checks that the tokens are valid, that the app is a member of all channels from the config and that it has the required permissions. The exact list of app permissions is fixed during the implementation of milestone M4 and verified against a real Slack workspace.

**Agent ↔ agent.** Agents of one ticket do not work at the same time: each run does its own stage and exits. They pass work between stages through structured results: the plan, the review report and checkpoints. Code publishes plans and review reports in the ticket thread in Slack. Code does not publish checkpoints to Slack: they stay in the ticket journal and in the TUI. Free-form messages (`istari post`) remain for explanations to a human.

Technically the agent calls `istari post`, the daemon publishes the message to Slack on behalf of the profile (`chat:write.customize`: the role's name and avatar) and only after a successful publish delivers it to the addressee. The copy in the event log is needed for delivery, the TUI and audit. If Slack is unavailable, messages wait in the send queue.

**What does not go to Slack.** The run transcript: tool calls, command output, intermediate reasoning. It stays in istari and is visible in the TUI.

**Human → agent.**

| Action | Result |
|---|---|
| Reply in the question thread in the decisions channel or in the ticket thread | the question and the answer are written to the ticket; the `needs_input` hold is lifted; the agent continues |
| `@istari <assignment>` in the channel | a ticket in `new` is created from the message; from there it goes through the ticket standard check like any other |
| Buttons on the card | Approve plan · Pause · Retry · Cancel |
| `/istari status [ticket]` | summary as an ephemeral message |
| `/istari ready <ticket>` | admit the ticket to work (requires the approver role) |
| 🛑 reaction on the root message | immediate stop of the runs on the ticket |
| 📌 reaction on a message in the thread | the message is written to the ticket as a decision |
| Buttons under the decision card | A · B · C · Propose an option · Defer |
| 📝 reaction on the thread | the agent prepares a decision card based on the discussion |

**Morning report.** At the time set in the config istari publishes a report in the decisions channel: which PRs are waiting for review, which tickets are on hold and why, which decision cards are waiting for a choice, which assumptions the agents made, how much was spent. The report is assembled from the event log by code, without a model.

**Identity.** A Slack user is linked to a tracker login via `istari user link`. Without the link a person can read and reply, but cannot pass gates.

**Trust in input.** Text from Slack and tickets is untrusted data for the agent. State-changing commands are accepted only from linked users with the required role; the text is passed to the agent as ticket content, not as operator instructions.

---

## 7. Agents

All agents are workers on ticket tasks. There is no dedicated coordinator: the daemon distributes the tasks. An agent is not a long-lived entity but a single harness run for a single task: it starts, does the stage and exits.

### 7.1 Agent roles

| Role | Stage | Permissions |
|---|---|---|
| refiner | refine | reads code; edits the ticket text; writes comments |
| planner | plan | reads code; publishes the plan; creates child tickets |
| implementer | implement | writes to the branch of its ticket; opens the PR; creates a dependency ticket. The working rules are in section 7.6 |
| reviewer | review | reads code and the PR; leaves a review along two axes (section 7.6) |

**Agent questions.** The behavior is set by the `questions` setting:

- `decide` — the agent decides on its own within the scope of the ticket and records the assumption in the ticket and in the PR;
- `hold` — the agent sets the `needs_input` hold and asks in the thread.

In both modes a question that cannot be answered from the ticket and the code leads to a hold: the agent does not make product decisions for the human. The number of assumptions per ticket is limited by the `max_assumptions` parameter (3 by default): the next question beyond the limit leads to a hold regardless of the mode.

**The human's session is outside the system.** A typical day looks like this:

1. The person enters the repository in a terminal and starts their own harness: `claude`, t3code with Opus 5.5, or another.
2. Together with the agent they develop a specification.
3. The agent writes the result to a ticket: via `istari ticket create` or with the tracker's own tools.
4. The ticket goes through the ticket standard check and enters the queue.
5. The person leaves. The daemon works on the tickets in `ready` within the budget; finished PRs wait in `awaiting_approval`.
6. In the morning the person reads the report in Slack.

For istari this session is an ordinary ticket author with no special role or permissions. `istari init` puts a skill into the repository so that the agent in the session knows the ticket standard and the `istari ticket create` and `istari ticket check` commands.

### 7.2 Runner and workspace

After a clean Codex process exit without accepted completion, the runner can start one more session on the same task.
The first process must have stopped. The latest checkpoint from this run must record changed content and a next step.
The worktree must still match. The runner renews the lease and keeps the original timer, run token, transcript and cumulative usage limits.
The continuation receives the remaining work and the last completion refusal. Model output cannot request a continuation.
A stop, pause, open question, lost lease, usage limit, exhausted budget or timeout prevents continuation.
The runner records the continuation or the failed exit in the journal.

Recovery content and metadata live in private local Git refs in the repository clone.
Worktree deletion does not delete these refs. A recreated worktree restores new, modified and deleted files from the latest complete save.
The daemon retains snapshots by default. Clone cleanup must keep a clone with recovery refs, including without a live worktree.

Direct mode retains an isolated branch and worktree for each ticket. Code creates them from the configured target instead of `main`.
Candidate integration uses a separate scratch worktree (section 4.3). The agent works only in its ticket worktree.

For each task the Runner:

1. claims a task by role (`claim --ready --role implementer`);
2. prepares the workspace: the ticket's worktree (see below) on the branch `istari/<ticket>/<slug>` (isolation level `worktree`) or a container into which this worktree is mounted (level `container`, recommended for untrusted repositories);
3. issues a run token: it lives as long as the lease and is valid only for this ticket;
4. assembles the brief only from durable sources: the ticket text, its journal, the branch, the PR (section 4.6). Slack history and past harness sessions are not part of the brief;
5. starts the harness and reads its streaming output, turning it into `run.*` events;
6. renews the lease while the process is alive; watches the budget and the timeout. A run the harness ends at its own spending cap counts as a budget stop (section 7.5). When stopping on timeout, budget or pause it saves a local recovery checkpoint and records it in the journal. The lease is renewed until this checkpoint and the run's end are recorded; the checkpoint itself is limited by `stop_checkpoint_timeout` (section 4.2);
7. on completion calls `complete` or `fail`. The worktree stays: it belongs to the ticket, not to the run.

**Ticket worktree.** Work on each ticket happens in a separate `git worktree`. The main working copy of the repository, in which the human works, is not used or changed by agents.

| Event | What happens to the worktree |
|---|---|
| the ticket moves to `planning` (T3) | created in `<data_dir>/workspaces/<project>/<repo>/<ticket>` on a new branch off the main branch |
| plan, implement, review stages | all runs of the ticket work in the same worktree, one after another: the ticket has at most one run at a time (rules below) |
| hold, pause, waiting for review | the worktree is kept |
| return for rework (T7, T9, T10) | the same worktree is used |
| PR merged, by istari or by a human, ticket in `done` (T11) | the worktree and the local branch are deleted |
| ticket cancelled (T13) | the worktree and the local branch are deleted; the branch in the remote repository stays until the PR is closed |
| the worktree is lost or corrupted | recreated from the ticket branch and the latest complete local recovery snapshot (section 4.6) |

Rules:

- One worktree, one ticket. Two tickets never share a working copy, so they can proceed in parallel in one repository.
- One ticket, one run at a time. A ticket has at most one task claimed by an agent (`agent:<profile>`, the owner a Runner slot claims with), whose run works in its worktree. A claim by an agent of another task of that ticket is refused with `ticket_busy`, whatever the tasks' `needs` say: a task created by hand or by an API client waits as a round's task does. The check is part of the claim itself, so two claims at the same moment cannot both pass. The refused task stays `ready` without using an attempt, the slot takes the next ready task of another ticket, and the daemon log says once which ticket and which running task keep it waiting. The task is handed out after the run ends. Claims by code or by a human (verify, a gate) start no run in the worktree: they are neither refused nor do they hold a ticket back.
- The refiner works before the worktree is created and reads code from the main branch without write access.
- A parent ticket without tasks of its own has no worktree: only the child tickets have one.
- Before deleting, istari checks that the worktree has no uncommitted or unpushed changes. If there are any, the worktree is not deleted and a message goes to the `#agents-ops` channel: losing work is worse than leaving a directory behind.
- `istari doctor` finds worktrees without a ticket and tickets in `done` whose worktree was not removed; `istari workspace prune` removes them. A worktree kept for unsaved work is reported, not removed: `prune` lists it with its path and the reason (uncommitted changes, or the count of commits not on the remote), and `doctor` shows it as a warning naming the ticket, the path and the reason, failing only on worktrees `prune` would remove.

**The other repositories of the project.** An agent writes only to the repository of its ticket. The agent can read the other repositories of the project (section 4.4). Each other repository has a checkout next to the ticket's worktree: `<data_dir>/workspaces/<project>/<repo>/<ticket>.repos/<owner>/<other-repo>`. The checkout normally uses that repository's main branch. For an open soft need with link `path`, the sibling checkout uses the component branch instead (section 4.4). After the need is `done`, code restores this checkout to a main branch commit before the dependent ticket merges.

At the start of each run, the Runner fetches each other repository into istari's clone and prepares its checkout. For an open soft need with link `path`, the Runner uses the component branch. Otherwise, the Runner uses the main branch. The Runner removes local changes and untracked files from the checkout. The checkout holds nothing to lose. istari deletes it together with the ticket's worktree.

The refiner has no ticket worktree and gets no checkouts. The brief has a section "Other repositories of the project". This section lists each repository and its path. It states that the agent may read each checkout but may not write to it.

**Who starts agents.** Only the Runner, a part of the daemon. The human starts the daemon itself once (`istari daemon`, or as a system service via `istari daemon install`); after that agents start without their involvement. A run starts when four conditions are met: the ticket has a task in the `ready` state, there is no hold on the ticket, no other run of the ticket is running, and there is a free slot within the parallel run limit.

This is the same "claim, not get assigned" model as in Board: nobody decides that a task will go to `implementer-2`; the first free slot takes it. The task is claimed by the Runner slot itself in ordinary code, not by the model inside the harness: it takes the ready task of its role with the highest priority (the oldest one on a tie), obtains a lease on it and only then starts the harness. The model starts working with a task already in hand and cannot take someone else's.

**Runs left running by a restart.** A run's process lives only as long as the daemon that started it. When the daemon starts, before any slot starts a run, it ends every run still recorded as `running`: the daemon lock proves that no other daemon owns it. Each such run becomes `ended` with the reason "the daemon restarted", in one `run.exited` event per run. Its task is not resumed by this: its lease runs out and the task is handed out again (section 4.2). `istari run stop` on such a run answers that it has ended, with its reason.

**How the agent knows who it is and what to do.** From three things the Runner passes at start:

| What | How it is passed | Content |
|---|---|---|
| Identity | environment variables `ISTARI_PROFILE`, `ISTARI_ROLE`, `ISTARI_TICKET`, `ISTARI_TASK`, `ISTARI_TOKEN` | profile name (`implementer-2`), role, ticket, task and a token with this role's permissions on this ticket |
| Role instruction | the file `.istari/roles/<role>.md` in the repository; if it is absent, the built-in one | who you are, what the stage includes, what counts as a finished result, what is forbidden |
| Task brief | the first message to the harness | the ticket text, the "Work state" summary, the journal, the last checkpoint, the PR state and the next step. An implementer's brief shows a CI failure entry newer than the last checkpoint first, before the next step; comment entries newer than the last checkpoint are always kept |

The harness starts in the ticket's workspace with the brief as the first message. The `istari whoami` command returns to the agent, at any moment, its role, ticket, task, permissions and the remaining lease and budget.

The profile name is a slot number, not a personality: `implementer-2` today and tomorrow are different runs with no shared memory. Everything that must outlive a run is written to the ticket (section 4.6).

A slot runs the harness and the model of its role: these are set in `[roles.<role>]` in the installation config (section 12); a key not set there comes from the default that the harness adapter registers for the role. When two adapters give a default for one role, the one of the harness first by name is used. A configured harness that no adapter registered stops the daemon start; the message names the registered harnesses.

Role instructions live in the repository, so they can be adapted to the project: code style, mandatory checks, comment language.

### 7.3 Harness adapter

```go
type Harness interface {
    Start(ctx, spec RunSpec) (Session, error)   // workdir, brief, env, limits
}
type Session interface {
    Events() <-chan HarnessEvent                // message, tool call, usage
    Send(msg string) error                      // a human's reply into a running session
    Stop(grace time.Duration) error
    Resume(id string) (Session, error)          // optional: speeds up continuation but is not required
}
```

The first adapter is Claude Code in headless mode, followed by Codex and others. The requirements for a harness are minimal: start without a TTY, be able to execute shell commands, and run istari's git guard as a hook before each shell command and file write of the agent (section 7.7). A harness that cannot run the guard gets no Runner slots, and the Runner starts no run on it. The daemon log and `istari doctor` name the harness and the reason. Container isolation (section 7.2) can later be a second way to enforce the prohibitions; it is not one now.

**What "starting the harness" means.** A harness is an ordinary command-line program. The Runner starts it as a child process of the operating system, the same way a human would start it in a terminal, only without a window and without keyboard input. The start directory is the worktree of the ticket. Besides it, the agent sees only the directories that its permission set lets it read. The environment variables give the agent's identity and the token for `istari` commands. The brief arrives as the first message, the role instruction as the system prompt, and the process exits when the agent is done. The harness prints every message and tool call as a stream; the Runner reads this stream, writes it to the event log and shows it in the TUI. Section "Claude Code mapping" below shows the command of the first adapter.

**The permission set of a run.** There is nobody to ask, so the Runner tells the harness before the start what the agent may do. It gives the permission set in `RunSpec`, in a form that does not depend on a harness:

| Item | Who gets it |
|---|---|
| read the worktree | every role |
| read a directory and not write to it: the checkouts of the other repositories of the project (section 7.2) | every role that works in the ticket's worktree |
| write the worktree | the implementer only |
| write one named file | the refiner, the planner and the reviewer: the run's result file |
| run a command whose words start with a given prefix (`istari`, `git log`), with any arguments after it | every role, from its profile |
| run one exact command (`git fetch origin main`), with no other arguments | the roles whose profile names it |

The set allows nothing else. The harness refuses each tool that the set does not allow, and nobody is asked. Each adapter translates the set into the permission syntax of its harness. No code outside the adapter knows that syntax.

The implementer also gets a prefix command for each command in `[checks]`, read from the main branch: its program and its subcommand (`go test ./... -short` → `go test`). Thus it can run one test while it writes it.

**What the brief says about allowed commands.** The brief has a section "Commands you may run". It lists every command of the run's permission set: a prefix command as `<words> *` (`istari *`, `git log *`, …), an exact command as its words (`git fetch origin main`). The list is taken from the same permission set the harness gets, after the profile and the implementer's check commands are applied, so it cannot drift from the set. The adapter supplies the text that follows the list: how its harness refuses a command. For Claude Code, see the mapping below.

The read-only roles (refiner, planner, reviewer) may run `git log`, `git diff`, `git show` and `istari`; the reviewer may also run `git fetch origin main`, so it can see what the main branch has.

**The permission sets of the roles.** The refiner, the planner and the reviewer change nothing in the repository: they may read the worktree, run `istari` and git's reading commands, and, as their one write, write the run's result file. The Runner gives each of their runs the path `ISTARI_RESULT` (`<data_dir>/runs/<run>/result.yaml`, inside the run's own directory) and adds this path to the permission set as the one named file. The guard hook refuses a file tool of these roles on any other path, so a settings file in the repository cannot widen it. The implementer keeps its permission set and gets no result file.

The Runner gives each run the read-only directories in the variable `ISTARI_READONLY`, separated as in `PATH`. The guard hook refuses a file tool of any role on a path in one of them. It also refuses a git command there, as in every directory outside the worktree.

The result file exists because a heredoc does not carry a long result: a harness can refuse a long shell command. Section "Claude Code mapping" gives the measured limit of Claude Code.

After the start the Runner watches the process: while it is alive, it extends the lease; based on the exit code and on whether the agent called `istari complete`, it marks the task as completed or failed; when the timeout or the budget is exceeded, it stops the process.

**When the harness does not start.** If `Start` returns an error (the program is missing, cannot be executed, or exits before the session begins), no agent has run. The Runner does not fail the task: it waits a few seconds and releases it to `ready` without spending an attempt (section 4.2). Each Runner slot counts its start failures in a row; a successful start resets the count. After three in a row the slot stops claiming tasks for a minute, so it does not hand the same tasks round in a loop, and the daemon log says so with the slot and the error:

```
runner implementer-2: paused for 1m: the harness did not start: claudecode: start claude: fork/exec /Users/pc/.local/bin/claude: no such file or directory
```

While a slot is paused, `istari doctor` shows a failing `runner slots` row with the slot, the error and the time it tries again. After the minute the slot claims again; if the harness starts, it works as before.

**When the harness hits its usage limit.** The adapter recognises the harness's usage-limit message and its reset time, if it names one; Claude Code names a time of day and a zone, which is the next such time. The run costs no attempt (section 4.2). The harness has one account (several accounts are not supported), so every slot of that harness stops claiming tasks: until the reset time, or, when the message names none, for 15 minutes, doubled on each further hit in a row up to 2 hours; a run that does not hit the limit ends the doubling. The pause is recorded as a `harness.limited` event with the harness, the run, the message and the time it ends, and the daemon log says so. While it lasts, `istari doctor` shows a failing `runner slots` row for each slot of the harness with the usage limit, the message and the reset time. The pause is kept in memory: after a restart of the daemon the next run meets the limit again, costs no attempt, and pauses the harness again.

For another harness only the command, the translation of the permission set and the parsing of its output change. That is what an adapter is: it knows which command starts a specific harness without a terminal, how to pass it the brief and the instruction, how to give it the permission set in its own syntax, and how to read its event stream.

#### Claude Code mapping

Claude Code is the first adapter. This sub-section is its example of how an adapter starts its harness and translates the permission set. For Claude Code the start looks like this:

```
cd ~/.local/share/istari/workspaces/web/gh-123        # worktree on the ticket branch

ISTARI_PROFILE=implementer-2 ISTARI_ROLE=implementer \
ISTARI_TICKET=gh:acme/web#123 ISTARI_TASK=t_91 ISTARI_TOKEN=… \
claude --print "$(cat brief.md)" \
  --append-system-prompt "$(cat .istari/roles/implementer.md)" \
  --output-format stream-json \
  --model claude-opus-5-5 \
  --permission-mode acceptEdits \
  --allowedTools "Read" "Edit" "Write" "Grep" "Glob" "Bash(istari *)" "Bash(git *)" "Bash(go test *)" \
  --max-budget-usd 5
```

| Part of the command | Purpose |
|---|---|
| start directory | the agent works in the worktree of its own ticket |
| environment variables | the agent's identity and the token for `istari` commands |
| `--print` with the brief | mode without a terminal: the brief arrives as the first message, and the process exits when the agent is done |
| `--append-system-prompt` | the role instruction |
| `--output-format stream-json` | the harness prints every message and tool call line by line; the Runner reads this stream, writes it to the event log and shows it in the TUI |
| `--permission-mode`, `--allowedTools` | the permission set of the run, translated as the table below shows |
| `--max-budget-usd` | the spending cap of the run on the harness side, in addition to the istari budget |

The adapter translates the permission set of the run in this way, in this order:

| Item of the permission set | Claude Code |
|---|---|
| write the worktree | `--permission-mode acceptEdits`; without it, `--permission-mode dontAsk` |
| read the worktree | `Read`, then `Edit` and `Write` if the run may write the worktree, then `Grep`, `Glob` |
| a prefix command (`go test`) | `Bash(go test *)` |
| an exact command (`git fetch origin main`) | `Bash(git fetch origin main)` |
| one named file `<path>` | `Write(/<path>)`, `Edit(/<path>)`: an absolute path gives the rule `//<path>` |
| read a directory `<dir>` and not write to it | `--add-dir <dir>`, and `--disallowedTools` with `Edit(/<dir>/**)` and `Write(/<dir>/**)`: a deny rule ranks above an allow rule and above `acceptEdits` |

**How Claude Code refuses.** In a mode where nobody is asked (`dontAsk`), a command that no rule allows is denied, and a compound command (`a; b | c`) is denied whole when one of its parts is. So the adapter's text after the list in the brief section "Commands you may run" says:

- run each `istari` command on its own, not chained with other commands;
- a denied command denies only that command: the others, and the `istari` commands that submit the result (`istari review submit`, …) and `istari complete` above all, still work.

**The limit of a long command.** Claude Code's shell parser gives up on a long command ("Parser aborted (timeout, resource limit, or over-length)"), and then `Bash(istari *)` is not matched and the command is refused. Measured on 2026-11-25: a heredoc `istari` command of 9,014 and of 9,335 characters was allowed; one of 9,999, 10,000, 10,125 and 13,842 characters was refused, whatever the lines and characters in it.

#### Codex mapping

The Codex adapter requires Codex CLI 0.177.0 or later. Set `harness = "codex"` in each role table. Its default model is `gpt-6.1-sol`. Its default reasoning effort is `medium`. The installation can set `reasoning_effort` for each role.

The adapter starts `codex exec --json` without a terminal. The brief arrives on stdin. The role instruction arrives as `developer_instructions`. The adapter passes the model and `model_reasoning_effort` as command-line settings. Runs do not resume earlier sessions.

Each run has a temporary Codex home. It links the existing `auth.json` for the login. It does not load the user's config. The project is untrusted, so project config cannot add tools or change hooks. Apps, plugins, web search and agent delegation are disabled. The run gets the provider environment and its own identity variables.

Tracker and Slack credentials stay with the daemon.

The adapter installs a `PreToolUse` hook for all local tools. The hook runs `istari hook git-guard --harness codex`. The command-line hook-trust flag trusts these generated hooks for this run. Shell commands and patch writes pass the shared git guard. A patch checks each source and destination path. The permission set also limits each patch to the worktree or a named result file.

It refuses writes into read-only directories.

Codex uses shell commands for file reads. The adapter permits `cat`, `ls`, `pwd` and `rg` as read tools. It refuses `rg` options that execute a program. Other commands must match a prefix or exact command in the permission set. Shell arguments must be literal. The adapter refuses assignments, expansions, redirects, background commands and other shell syntax.

The agent uses `apply_patch` for file writes. The hook also permits `update_plan` and `view_image`. It refuses other local tools. Codex runs without its OS sandbox because git operations need access to the worktree's shared git directory. The hooks and run token enforce the boundaries, as for the first adapter.

The adapter reads messages, tool calls, errors and final token counts from JSONL. A `PostModelRequest` hook writes token counts after each model request. The adapter reads those counts during the run, so the Runner can enforce budgets. It estimates cost from the published model rates. A model absent from the table uses the highest known rates (section 7.5). Codex reports no final dollar cost, so the estimate counts against the ticket budget.

Usage-limit errors pause the harness under the existing rule. Without a reset time, the existing backoff applies. Stop and cancellation terminate the process group.

### 7.4 How the agent talks to istari

Through the same CLI as a human, with the run token in the environment (`ISTARI_TOKEN`, `ISTARI_TASK`):

```
istari post "Size confirmed: M, three slices. Starting with the cache layer"
istari ask "Is the reverse format needed for the v1 API?"     # entry in the ticket, question in Slack, hold
istari decide --propose --file card.yaml   # decision card: problem, state, options, recommendation
istari assume "Taking the cache size from the current config"
istari checkpoint "Cache layer rewritten; next is the race test"   # local recovery snapshot and journal entry
istari pr open --title "..."            # creates a PR with a link to the ticket
istari review reply --finding 2 "the duplicate is the spec's own wording"   # implementer: why finding 2 of the latest review is not a flaw here (section 7.6)
istari schedule --in 5m "check CI"
istari complete "PR #482 is ready for review"
istari complete --ci-unrelated "red only in the known flaky TestX, not this change"   # implementer: rerun the failed jobs, at most twice per head (section 4.3)
```

The usage instructions are installed into the workspace as a skill (`.istari/skill.md`). The agent's access to GitHub goes through `istari`, not directly: the installation token stays in the daemon and is not present in the agent's environment.

### 7.5 Budgets and loop protection

`istari ticket size <ref> <size>` calls the API operation `ticket.size` to raise the ticket's size label. Only a trusted human can use it. An agent is refused with `human_only`. An untrusted human, or an installation without ticket sync, is refused with `not_trusted`.

The sizes are ordered `XS`, `S`, `M`, `L`, `XL`. A smaller or unknown size is refused with `invalid_ticket`; a smaller size refusal names the current size. The current size changes nothing. The operation writes the tracker label first, then the stored size. The event `ticket.sized` records the operator as actor, the old size and the new size. The operation does not lift a hold: use `istari ticket unhold <ref>` after the raise.

- Per-run limits: time, tokens, cost. Per ticket: total cost (budget by size, section 4.7), number of attempts, number of review rounds.
- Per-run limits come from `[defaults]`: `max_run_tokens` (input plus output tokens) and `max_run_cost_usd`. 0 means no own limit; the ticket's budget left still caps the run. A run that passes either limit ends as a budget stop: a stop checkpoint, the task blocked `budget_exceeded`, the ticket held `budget_exceeded`, no attempt spent. The time limit stays the run timeout (one hour).
- The daily budget: `daily_budget_usd` in `[daemon]` caps what all runs of the installation spend in one day of the daemon's local time. The day's spend is the cost of the runs that started that day. When the spend reaches the cap, no new run starts: a claimed task goes back to `ready`, and no attempt is spent. Running runs finish. istari records the event `budget.daily_exhausted` once a day, and Slack sends it to the ops channel (section 5). On the next day, runs start again without a human. 0 or absent means no daily cap.
- Whose budget a ticket spends: its own, by its size, and a child of a split too; a ticket an agent filed during the work spends the budget of the ticket it was filed from, together with it, until a trusted member admits it with `istari ticket ready`; from then on its runs spend a budget of its own size, and its earlier runs stay counted on the budget it shared (section 4.5).
- Exceeding a limit moves the task to `blocked --kind budget_exceeded` and sets the hold `budget_exceeded` on its ticket (section 4.1), so the block shows on the board and in the tracker. It requires a human decision.
- Where the cost of a running run comes from: the harness's usage events. A harness that reports no running figure, as Claude Code, has its adapter estimate the cost of each model call from a price table per model; a model missing from the table is priced at the table's highest rate, so the estimate errs toward stopping. The estimate drives the Runner's budget stop during the run (section 7.2). When the run ends, the harness's final figure (Claude Code's `total_cost_usd`) replaces the estimate and counts against the ticket's budget, also when it is lower; the estimate counts only for a run that ends without a final figure, such as one stopped or killed.
- A run that the harness ends at its own spending cap (`--max-budget-usd`, Claude Code's `error_max_budget_usd`) ends as a budget stop by the Runner: a stop checkpoint, the task blocked `budget_exceeded`, the ticket held `budget_exceeded`, and no attempt spent.
- The decision on an exceeded budget: a trusted member raises the ticket's size label, which raises its budget (section 4.7), then runs `istari ticket unhold <ref>`. The command unblocks the ticket's tasks blocked `budget_exceeded` and then clears the hold, so an interrupted call leaves the ticket held and a repeat finishes it. While the budget is still spent, the command refuses and names the size label and `--anyway`; `--anyway` lifts the hold without raising the size. On a `needs_input` hold without an open question (section 4.3), the command clears the hold; while a question is open, it refuses and names `istari ticket answer`. On any other hold the command refuses and names the command that lifts it (`istari ticket resume` for `paused`, `istari ticket retry` for `attempts_exhausted`).
- How far `--anyway` reaches: exactly one more run of the ticket. The next claim of one of its tasks starts that run although the budget is spent, capped at the full budget of the ticket's size (of the ticket whose budget it shares), never uncapped. The grant is recorded with the unhold, so it survives a daemon restart, and the start of the ticket's next run uses it up, even of a run that finds budget left because the size was raised meanwhile. After that run the budget is checked as before: a budget still spent blocks the task `budget_exceeded` and holds the ticket again, and a further run needs another `unhold --anyway` or a larger size. Spending past the budget stays a decision per run.
- Global concurrency limits: per project, per role, for the whole installation.
- `istari pause --all` stops handing out tasks; running runs finish gracefully. `istari daemon --paused` starts the daemon with the hand-out already paused for all projects, before the first sync and the first claim: tickets still sync, and no task is claimed until `istari resume --all`. The pause is recorded like one made by `istari pause --all` (a `dispatch.paused` event in the name of the one who started the daemon); a hand-out that is already paused stays paused.

### 7.6 How the implementer and the reviewer work

**Direct review.** The reviewer reads `git diff base..candidate`, without a PR number or GitHub review API. Both review axes and source/line validation remain mandatory.
Repository sources come from the recorded base. Existing `istari review submit` and `istari review reply` commands apply.
A reply is review evidence, not permission to publish. Accepted findings prevent publication until a later clean report.
Stale reports remain history and cannot authorize publication. Review each rebuilt candidate's entire diff. Conflict-only review cannot authorize direct publication.
PR-specific steps below apply to `pull_request`; direct implementers checkpoint and use `istari delivery submit` instead of opening a PR.

The working rules of these two roles are written in istari's built-in instructions (`.istari/roles/implementer.md`, `.istari/roles/reviewer.md`). The reference for them is Matt Pocock's skills `implement`, `tdd`, `pr` and `code-review` (`github.com/mattpocock/skills`): the skills themselves are not installed into istari and are not a dependency, but the agents' behavior follows them as closely as possible.

**Every role: the sources of truth.** The refiner, the planner, the implementer and the reviewer work by the sources of truth that the repository's instructions file names, plus the documents the ticket links to (section 4.5). The role instructions name no document of a repository. The refiner and the planner read the linked documents and check the ticket against them; each slice of the plan names the sections of the documents it follows. An ADR is not broken: a decision is replaced by a new ADR. Every role instruction says what to do when a document is wrong or in conflict: ask with `istari ask`, stop on `needs_input`, and file a document-fix ticket the current one needs when the fix stands on its own (section 4.5).

**Planner: the split.** A ticket larger than `max_size` gets a `split:` in its plan (`istari plan submit`): a list of child tickets with these fields.

| Field | Content |
|---|---|
| `key` | lower-case letters, digits and dashes; `needs` and `#key` in a body refer to it |
| `title` | the child's title |
| `body` | the ticket text after the standard (section 4.5), without the table |
| `type` | one of the standard's types |
| `size` | one of the standard's sizes |
| `needs` | keys of other children or existing tickets |
| `repo` | `owner/repo`, only if the child belongs to another repository than the parent |

Code writes the table at the end of each body (type, size, the parent's priority, the repository) and checks every child against the standard before it creates any (section 4.3).

**Planner: the spec change.** When the ticket requires that the owner approves a spec change before the code, the planner writes that change into the plan as `spec_change`: the text or the diff of the documents that the change sets. Code holds the ticket for the owner's approval (section 4.3). An empty `spec_change` is the same as none. The implementer does not stop for a spec approval in its run: the approval and its text are in its brief, and the implementer follows the approved text.

**Implementer: order of work** (after `implement`).

1. Read the ticket, the plan and the journal; name the ticket and what will be done.
2. Develop in a "red → green" cycle on the agreed seams.
3. Run the type check and individual test files regularly; the full test suite once, at the end.
4. When finished, review its own work along two axes (see below) and fix what was found. The step is disabled by the `self_review` parameter.
5. Save the work with a checkpoint (`istari checkpoint`) and open a PR (`istari pr open`).

**Implementer: rules of test-driven development** (after `tdd`).

- **Tests verify behavior through the public interface**, not implementation details. A good test reads like a specification and survives refactoring.
- **Seams are agreed in advance.** A seam is a public boundary at which behavior is observed. Before the first test the list of seams is fixed, and for each one it is stated what it catches and what it misses. A test on a seam that was not agreed is not written.
- **Vertical slices.** One test, one minimal implementation, repeat. Each test takes into account what the previous cycle taught. Writing all the tests first and then the whole implementation is forbidden.
- **Red first.** The failing test is written first, then exactly as much code as it takes to make it pass. No code for the future.
- **Refactoring is not part of the cycle.** It belongs to the review stage.
- **Forbidden kinds of tests.** Implementation-coupled ones (mocks of internal parts, testing private methods, verification that bypasses the interface) and tautological ones (the expected value is computed the same way as in the code).
- **Project language.** Test and interface names are taken from the project's glossary among its sources of truth (`GLOSSARY.md` here), and decisions from ADRs are followed; a decision is replaced by a new ADR, not broken.

**Implementer: PR description** (after `pr`).

| Section | Content |
|---|---|
| Summary | the smallest representation that makes the essence clear: pseudocode, a call tree, a file tree, a diagram or a diff sketch |
| Evidence | before and after: output, a screenshot, a failing and a passing test run |
| Merge Danger | whether the change is reversible (a one-way or a two-way door) and the blast radius in one word |

No preambles, the prose is brief.

**Reviewer: review along two axes** (after `code-review`).

- **Standards**: whether the code conforms to the documented standards of the repository. Sources: `CODING_STANDARDS.md`, `CONTRIBUTING.md` and other files about how to write code. On top of them Fowler's baseline set of code smells always applies: mysterious name, duplicated code, feature envy, data clumps, primitive obsession, repeated switches, shotgun surgery, divergent change, speculative generality, message chains, middle man, refused bequest.
- **Spec**: whether the code implements the ticket correctly, checked against the ticket and against the documents the ticket links to: what is not done or done partially, what is done beyond what was requested, what is done wrong. A change of documented behaviour the ticket does not ask for is reported, and so is code that contradicts an ADR. For each finding a line of the ticket is quoted, or a line of a file of the repository at the pull request's base, such as the spec section or the ADR it breaks.

Review rules:

- The axes are checked in two independent passes with a clean context, so that one does not influence the other.
- The reports are published separately, under the headings Standards and Spec. Findings are not merged or ranked across axes: the code can pass one axis and fail the other.
- A documented repository standard is stronger than the baseline set: if the repository allows something, the code smell is not flagged.
- A code smell is worded as a judgment call ("possibly feature envy"), because it depends on context. What tools already check is not flagged: the reviewer's brief lists the checks of the main branch's `.istari/pipeline.toml` by name and command (section 12).
- The comparison is made against the base of the ticket branch relative to the main branch.
- The result is one line per axis: the number of findings and the most serious one on that axis.
- The report is submitted in structured form (`istari review submit`): each finding has an axis, a file and line, a kind, and a quote with its source: for the Spec axis the ticket or a file of the repository by its path, for a standard its standards file, for a code smell the baseline set (`instructions`).

**What istari does differently from the reference.** The skills are designed for a human at the keyboard; istari agents work without one.

| In the reference | In istari |
|---|---|
| the user confirms the seams before the first test | the planner proposes the seams in the plan, and istari records them in the ticket as a seams entry (section 4.6), not as an assumption; the implementer starts right away. If `plan_gate` is enabled in the config, the implementer waits until a human approves the plan together with the seams |
| when something is unclear, the agent asks the user | `istari ask` or a decision card |
| a slice is just a step of the cycle | a green slice requires no checkpoint, commit or push; recovery checkpoints are separate from TDD evidence |
| the review at the end of the work is the whole review | review twice: the implementer checks itself before opening the PR, then the reviewer reads the diff afresh in a separate run |
| the reports are shown to the user | the reviewer publishes them as a PR review and records the result in the ticket journal |
| the reference outputs findings without a decision, and code smells in it are not violations | the verdict follows the table below: any finding, including a code smell, returns the ticket for rework |

**Verdict.** It is issued by code based on the accepted reviewer report, not by the reviewer itself:

| Finding | Consequence |
|---|---|
| Spec axis: a requirement is not met, met partially or met incorrectly | return for rework (T7) |
| Spec axis: the diff contains behavior the ticket did not ask for | return for rework (T7) |
| Standards axis: a documented repository standard is violated | return for rework (T7) |
| Standards axis: a code smell from the baseline set | return for rework (T7) |

Any finding returns the ticket for rework. For a code smell the implementer either fixes the code or replies why it is not a flaw in this place, with `istari review reply --finding <n>`: the reply is an entry in the ticket journal (section 4.6), not a comment on the PR. In the second case the reviewer, in the next round, accepts the explanation or insists: its brief shows each finding of the latest review with the replies to it next to it, and keeps those replies however long the journal is. The number of rounds is set in the istari config by the `max_review_rounds` parameter (3 by default); once they are exhausted, the ticket gets the hold `attempts_exhausted` and waits for a human. A human's `istari ticket retry` grants it one more round, recorded in the journal with who granted it and why (section 4.3); findings in that round hold it again.

**How results are submitted.** The refiner, the planner and the reviewer submit a structured result (`istari refine submit`, `istari plan submit`, `istari review submit`). The way for a result of any size is the result file: the role writes it to `$ISTARI_RESULT` and runs the submit command without `--file`, which then reads that file. A short result, well under 9,000 characters, may instead go through a heredoc (`--file - <<'EOF'` … `EOF`): a longer shell command is refused by the harness (section 7.3). Without `--file` and without `ISTARI_RESULT` the command fails and says so.

**Repository requirements.** The Standards axis is the more precise, the more complete `CODING_STANDARDS.md`, `CONTRIBUTING.md`, `GLOSSARY.md` and the ADRs are. `istari doctor` reports which of them are missing.

**Customization.** The role instructions are ordinary files in the repository. They can be edited for the project; the built-in versions serve as a starting point.

### 7.7 The boundary between the model and code

For independent cases the planner lists unique IDs in `variants`. The
implementer supplies `istari ask --case ID=pass:evidence` or
`--case ID=blocked:reason` for each case. Partial results stay in the
journal and keep the run active. The last result groups blocked cases in
one question. A final reply must give one `ID=decision` line for each
blocked case. Technical blockers and hard dependencies retain their paths.
A new plan clears case results. A reply with `--status interim` or
`--status proposal` leaves the question open. A decision resolves it.
A returning implementer has ten seconds of preference from the first
competing automatic claim. The next brief includes the recorded results.
An explicit checkpoint cannot overlap another save. Stop saves wait.
A `red:` checkpoint with a changed test and only a test failure identifies
a TDD step. It cannot satisfy delivery checks.

Before implementation, code checks HEAD, the Git hook wrappers and known
check tools. A failed preflight requests technical help without charging an
implementation attempt. The brief identifies the last snapshot, failed checks
and delivery mode. A refiner must correct a nonconforming size S rewrite
before it replaces the ticket body.

Each ticket saves one snapshot at a time. Only content capture uses a temporary
index. The check worktree must have its own index with the saved tree.
When the project configures delivery mutations, the daemon runs them in
isolation. The shell guard rejects their direct invocation. Code compares
the source again before it saves the recovery ref for these projects.

Failed scheduled checks keep a private log in check-logs. Long diagnostics
include the start, end and log name. A missing command or timeout identifies
an infrastructure problem. A failed checkpoint requires changed inputs or
a new answer before the same checks can run again. A retry of the same
content checks the complete delta. Cancellation alone permits another run.

The Istari project runs affected tests during each TDD step. Checkpoints run
formatting and fast affected-package tests. Each step retains verify_red against
the previous snapshot and its baseline preflight. Before PR opening or update,
code runs full, vet, lint, module, race and flaky checks. Checkpoints run no
race or flaky checks. Check selection has no Git side effects; callers retain
Git operations and checkpoint persistence.

Check scheduling is separate from Git publication. A failed required check stops
admission and cancels running checks. Each selected check ends as green, red,
skipped or canceled, with duration and reason. Only green satisfies a prerequisite
or final gate. Independent readers can overlap within the configured limit.
An exclusive check runs alone in its proposal. The scheduler serializes
checks and baseline resets per ticket. Other tickets share four light
slots, two test slots, two full-suite slots and one slot each for race
and flaky. The total limit is at most four, bounded by GOMAXPROCS and
one slot per 2 GiB of the Go memory limit or physical memory on macOS.
The minimum is one. Cache access has a separate lock. Child process groups are killed
and reaped on cancellation or timeout.

Final test selection compares the full proposed content with the resolved target
base, including earlier steps after a merge. The previous recovery snapshot
remains the separate input for verify_red. Selection errors stop verification.
Changed helpers select affected tests conservatively. Deleted tests are excluded.
The Go selector compares declarations with the proposal base and follows
references from changed helpers across test files. It ignores import
additions alone when mapping changed functions. An uncertain selection
runs the package. Flaky always receives the explicit proposal base and runs twenty race repetitions.
Source contents and HEAD must still match after checks, before PR publication.

With `istari pr open --async`, the daemon captures HEAD and the proposed
tree. The harness stops before verification. The daemon keeps the task
lease and releases the agent slot. The agent timeout ends with the run.
The daemon applies the same checks and publication rules as synchronous
PR opening. It records the result and releases the task for corrections
or completion evidence. Shutdown cancels active verification. A released
or expired claim permits a new run to recover from the last checkpoint.
The synchronous command remains available.

Local reuse requires an explicit reproducibility declaration. Only successful
non-exclusive Go tests without required repetitions are eligible. Identity covers
source content, selected tests, base, commands, scheduler settings, tool binary,
toolchain configuration, dependencies, environment and platform. Ignored inputs,
external module dependencies, workspaces, local replacements and unsupported commands cause a miss. The source
identity is checked again after execution or reuse. Results are disposable and
local; each hit records its identity and original run. Local results never
replace CI or required race and flaky repetitions.
Reuse accepts local package paths and `-short` only. It requires module mode,
`CGO_ENABLED=0`, empty `GOFLAGS` and regular source files only. Links and submodules cause misses. Other inputs run the check.

**Check scheduling and recovery (#582).** The Istari repository runs format, vet, lint and tidy before the full suite.
PR and direct checks use one scheduler per workspace manager. Direct checks expand the selected files,
directories and base against the complete candidate. Reject changes to candidate HEAD or working files.
The scheduler also serializes baseline diagnosis. The concurrency setting applies to independent commands within a schedule.

The default command deadline is ten minutes. For `flaky`, use 25 times the elapsed seconds of the preceding
race check, with a minimum of ten minutes and a maximum of forty minutes. This allows twenty repetitions and startup time.
The outer run deadline still applies. A check table can set `retry_timeout = "5m"` for a repeatable final command.
This duration (one second to ten minutes) bounds the first attempt. The exact commands `go test ./...` and
`go test -race ./...` use ten minutes for the first attempt by default. After a local timeout, retry only that command once
if HEAD and source content still match and the parent context remains active. Allow the larger of the normal limit
and twice the first deadline. A test failure or parent cancellation cannot trigger this retry.
Record each attempt. A retry in one schedule preserves its successful prerequisites.
Separate submissions still require the local reuse conditions above.

Use `istari tail --ticket <ref> --metrics --json` for one complete retained event history.
Use saved run records for the selected ticket and project. Count each run ID once.
Repeated tasks count additional starts for the same task ID. A running task contributes no elapsed time until it ends.
When run records and start or exit events disagree, report `partial_history: true` and warn in text output.
Check and hold totals use retained events only. A matching set of run events cannot prove that every check event remains.
Run time sums completed intervals. Check time sums recorded command durations, including concurrent work.
Do not add these two totals. Questions count entries into `needs_input`, including technical holds.
Closed hold durations exclude a current open hold. Costs include only reported run usage.
The command does not estimate missing events or external coordination costs.

**Direct final checks.** Code runs full checks and checks configured at `pr` on the immutable candidate at submission.
`delivery` is an additional moment for direct final checks. Code runs the union of `pr` and `delivery` sets once per check.
The full-to-test fallback remains. Checkpoint and red-first checks remain unchanged. A failing local check prevents publication.
The baseline failure diagnosis below also applies to direct submission, using the recorded target base instead of `main`.
Code validates review against the recorded base, candidate and round, both at acceptance and before use. Section 7.6 defines direct sources and diff validation.
The PR-specific early-review and tracked-head rules below apply to `pull_request` mode.
Direct state checks use the configured target and recorded candidate base instead of `main`. Repository review sources come from that base.

Code checks the PR completion record against the current task, commit and required items. It does not infer completion from the message or passing checks. The reviewer evaluates the evidence and can request changes.

Early review uses the same identity, lease, schema, diff and evidence checks as default review.
Code permits early submission only for the current opted-in task, after its implement dependency completes, with a tracked PR.
Code persists the reviewed head with the task that identifies its round. A legacy report without head metadata cannot authorize early approval.
Code checks the tracked PR head before it accepts or consumes the report. A new head invalidates the report for advancement.
The journal keeps stale reports as history. Code requires a review of the current head and round before approval.
Code checks the repository's CI policy before verification and merge. Optional CI changes no review or approval checks.

The principle: less model, more deterministic code. The model is non-deterministic, costs money on every call and can be confidently wrong, so four rules apply.

1. **The model does only what requires judgment.** Everything that can be expressed as a rule, a table or a check is done by code.
2. **The model's result is structured data.** A plan, a review report, a decision card and a ticket check result are submitted against a schema, and code rejects whatever does not conform to it. A refusal is recorded in the journal and marks the run as rejected; the agent can correct its result and submit it again within the same run. A later submit of the same kind that code accepts clears the mark, and the run then ends as its `istari complete` says. A run whose mark is not cleared fails, with the reason of its last refusal. A submission refused only because the ticket is not yet in the state it belongs to fails nothing: code releases the run's task, and the refusal tells the agent to end its run without a result (section 4.2).
3. **The model's claims are verified by code.** "The tests are green", "the change is reversible", "this is a quote from the ticket" are not taken on trust.
4. **State transitions and irreversible actions are performed only by code**, according to its own rules. The model supplies the input data for them.

**What code does entirely.** Selecting and handing out tasks, leases, the state machine and holds, ticket admission, priority and its inheritance, the dependency graph, change zones, the merge queue, merging, worktrees, budgets and limits, running checks, assembling the brief and the ticket summary, cards in Slack, the morning report, creating a ticket from a Slack message, determining the relationship between repositories.

**Where the model works and how code constrains it.**

| The model's work | What code does before | What code checks after |
|---|---|---|
| The refiner assesses ticket quality and size, against the documents the ticket links to | structural check, existence of paths, selection of duplicate candidates | result schema; the original text is preserved verbatim; repeated structural check |
| The refiner rewrites the ticket | — | the mandatory sections are in place; changes in meaning are listed as assumptions |
| The planner writes the plan, seams, zone and breakdown | passes the size and the zones of tickets in progress | plan schema; the zone's paths exist; the zone's size matches the ticket's size; the graph of child tickets has no cycles |
| The implementer writes code and tests | prepares the worktree, restricts the tools and the token's permissions | at a checkpoint it runs the checks from the config itself and records their real result; the slice contains a change to tests; the changes are compared against the zone |
| The implementer opens a PR | — | the full set of checks has passed; the description sections are in place; the link to the ticket and the trailer in the commits are set by code |
| The reviewer looks for findings along two axes | computes the diff, collects the sources of standards, marks files outside the zone | report schema; the file and line of each finding are in the diff; the quote is present verbatim in its source: the ticket or, for the Spec axis, any file of the repository at the main branch, the pull request's base; the standard; the baseline set. A finding that fails the check, or names a file the main branch does not have, is discarded and noted in the journal |
| An agent prepares a decision card | — | schema; at least two options; the recommendation refers to an existing option; sizes are from the scale |
| An agent makes an assumption | — | the assumption counter and the `max_assumptions` limit; assumptions block auto-merge. The seams entry of the planner and a size change of the refiner or the planner are not assumptions: they do not count for the limit and do not block auto-merge (section 4.8) |
| An agent finds a document wrong or in conflict (section 4.5) | — | the question holds the ticket `needs_input`; a document-fix ticket it files goes through the standard like any other |

Which documents are a repository's sources of truth is the repository's knowledge, not code's: the instructions file names them and the ticket links them. Code does not index or list them; it only checks that a Spec quote is verbatim in the file it names.

**Checks that are run by code, not by the model.** `.istari/pipeline.toml` defines the commands as named checks (section 12): type check, fast tests, full suite, and any check of the project's own, such as format, lint or dependencies, each with `at` saying when it runs. The agent can run them itself as often as it likes, but only the result of a run performed by code goes into the journal, which lists every check by its name, green or red, and keeps a red one's output:

| Moment | What is run | Consequence of failure |
|---|---|---|
| `istari checkpoint` | every check at `checkpoint`: type check, fast tests and the project's own checks, with `{files}` and `{dirs}` filled with the slice's tests; the slice's new tests are run on the code of the previous checkpoint | the checkpoint is saved with a "red" mark; only code calls it green |
| `istari pr open` | every check at `pr`: the full suite and the project's own checks | the PR is not opened; for a red full suite, see below for whose failure it is |
| before the merge | the repository's CI after the branch is updated | return for rework (T10) |

**A red full suite at `istari pr open`.** A red result does not tell the agent whether its change broke the suite or the main branch already fails it, so code finds out. It runs the same command on the tip of the main branch, as last fetched, in a scratch worktree. A red result there is run once more, since one red run can be a flaky test: main counts as red only when the second run is red too. The result is recorded in the journal entry together with the main commit, and kept per main commit: a later red attempt with the same main tip reuses the journaled result and does not run it again.

| Main branch | Journal entry | What follows |
|---|---|---|
| green | the branch's failure and output, as before | the failure is the ticket's: the agent fixes it |
| red | also: main fails the same check, with main's commit and output | the ticket gets a question for a human, "main fails `full` at <sha>", and is held `needs_input`; the agent ends its run without trying again, and its implement task is released, not completed. A held ticket's task is not handed out; once the hold is lifted it is, and the next implement run opens the pull request |

A repeat is refused without running anything: when the last `istari pr open` of the ticket was red and the branch's HEAD is still the commit it judged, the next `istari pr open` is refused at once. The refusal names the commit and what to do next: change the code, or merge the main branch. A red that main failed too is not the commit's: after the hold is lifted, `istari pr open` on the same commit runs the checks again.

Until #557 supplies cycle evidence commands, configured checkpoint checks remain a compatibility path. They run in a detached worktree of captured content. Available results remain factual; absent results stay unknown. A recovery save does not prove a TDD cycle.

For a behavior change, the new tests must fail on the previous code.
Two explicit checkpoint message prefixes select other evidence. Neither
prefix changes the final checks for a PR or direct delivery.

- `test-only:` requires a nonempty change to test files only. The test
  check must pass. Deletions and renames are excluded. Code skips
  `verify_red` and counts no behavior slice. For a retry of the same
  tree, code compares with the last distinct snapshot.
- `optimization:<name>` compares the candidate with the branch point at
  the delivery target. The changed tests must pass on both versions.
  Code runs the main-branch check `measure_<name>` on both versions in
  turn, three times each. Each run must return one finite nonnegative
  number. Only a lower median passes. Use `at = []` for measurements.
  The journal records the medians. A missing measurement blocks the change.

The configured "red first" compatibility check is run by code: at a checkpoint it runs the slice's new tests on the code of the previous checkpoint and expects a failure. If a test passes there, the slice is not counted: the test verifies nothing. The check is enabled by default and is disabled by the `verify_red` parameter.

That the previous code passes on its own is taken from the journal: the previous checkpoint's `test` result. Only when there is none, on the first slice of a branch or after a checkpoint without a `test` result, is the `test` command run on the previous code without the new tests first; if it fails there, red first cannot be judged and the entry says so. `verify_red` runs in a worktree of its own, one per ticket, at a fixed path next to the ticket's worktree, so the test caches of the toolchain, keyed by the path, stay warm between slices. Each use resets it to the previous snapshot (or legacy checkpoint commit) and removes untracked files; it is removed together with the ticket's worktree. When the `test` command carries `{files}` or `{dirs}`, the run with the new tests fills them with the slice's test files, so only the new tests are judged; without them red first is judged on the exit code of the whole command, and the entry notes this.

**Working with git.** The principle applies to the result, not to the commands. Git operations come in two kinds:

| Kind | Examples | Who performs it |
|---|---|---|
| Constant: the same for every ticket | create the worktree and the branch, push changes, open a PR, merge, delete the worktree | code |
| Situational: a different command every time | resolve a conflict, do a rebase, cherry-pick or revert a commit, find the cause of a breakage in the history, split the work into commits | the model |

It is impossible to foresee all the situational cases in code, so in its own worktree the agent works with git freely: it commits when and how it sees fit and rewrites the history of its own branch. Every ticket has its own worktree, and the only thing the agent can break is its own branch, which is restored from the last checkpoint.

Code sets the boundaries and checks the result:

| What | How |
|---|---|
| Pushing to the remote repository | only through `istari`. The agent has no GitHub token; only the branch of its own ticket can be pushed, including an overwrite after a rebase |
| Ticket trailer in commits | added by a git hook in the worktree; the agent does not need to remember it |
| Checkpoint | `istari checkpoint` captures local content and recovery metadata under a private ref, runs configured compatibility checks and records the result in the journal; it does not commit or push the ticket branch |
| State check | at a checkpoint: the branch is correct and captured changes are compared against the zone. Before opening a PR: code commits final content, requires the current main branch, runs delivery checks and publishes the branch |
| Prohibitions | a short list of what goes beyond the ticket: other worktrees and the main working copy, changing the remote repository address and credentials, pushing around `istari` |

The prohibitions are enforced by a harness hook and by the token's permissions, not by a request in the role instruction. A harness that cannot run the hook gets no runs (section 7.3).

**What the model is forbidden to decide.** Move a ticket to another state, lift a hold, merge a PR, change priority, budget or permissions, declare checks passed, declare a change safe for auto-merge, push changes to the remote repository around `istari`.

**Calibration.** Code compares the size estimate with the actual outcome: the number of changed files and lines, the spend, the number of review rounds. Discrepancies by size and the most frequent kinds of reviewer findings go into the morning report. A recurring finding is worth turning into a linter rule: what a tool checks, the model no longer checks.

---

## 8. Events and observability

Checkpoint journal events record the full local snapshot ID, content identity, completed work, remaining work, reason and available check results.
Check outcomes are green (passed), red (failed), skipped (not admitted) and canceled (interrupted).
Each `check.ended` records duration, reason when applicable, and local reuse identity and provenance on a hit.
Skipped checks have zero execution duration. Every started check receives a terminal event even when its context ends.
A missing result stays unknown. A private ref is the completion marker; partial objects do not advertise a completed save.

One ordered log per installation. A record:

```json
{ "cursor": "…", "type": "task.claimed", "at": "…", "actor": "agent:implementer-2",
  "project": "web", "ticket": "gh:acme/web#123", "task": "t_91", "run": "r_207",
  "payload": { "lease_until": "…" } }
```

Event families: `ticket.*`, `task.*` (created, ready, claimed, renewed, released, blocked, unblocked, completed, failed, expired, canceled), `run.*` (started, output, tool, usage, exited), `harness.*` (limited), `check.*` (started, ended), `gate.*`, `message.*`, `sync.*`, `retention.*` (passed).

- `istari checkpoint` and `istari pr open` record `check.started` when code starts a check and `check.ended` when the check ends. Both events carry the run, the ticket and the payload `check` (the check name) and `moment` (`checkpoint` or `pr`). `check.ended` also carries `result` (`green` or `red`) and `took` (the duration in seconds). The run of the slice's new tests on the previous code is the check `verify_red`. The events do not carry the output of a check.

- Cursors are opaque and monotonic. `tail --after <cursor>` and the SSE subscription give at-least-once delivery; consumers are idempotent by cursor.
- Slack Gateway, Ticket Sync and the TUI are ordinary log subscribers with a stored cursor. After a restart they catch up from where they stopped.
- Run transcripts (`run.output`) are stored separately in rotated files; the log holds references to them. All other events are the audit of "who did what". `[retention.events]` (section 12) sets how long they are kept. The default is `keep`: no event is removed. With `delete`, the kinds of events that istari reads as the state of a ticket stay at all ages (section 12 names them).
- Metrics (Prometheus endpoint): ticket time per stage, share of PRs merged without rework, cost per ticket, number of expired leases.

---

## 9. CLI

The operator can read a selected ticket with `POST /v1/ticket.content`.
Request: `{"ref":"gh:acme/web#123"}`. Response: `{"ref":"gh:acme/web#123","body":"## Context\n\nExample\n"}`.
The full reference must name a locally known ticket in a configured repository.
The response body comes from the tracker description through the existing tracker `Get` operation.
This operation is operator-only. Agent run tokens have no permission for it.
The body includes acceptance criteria as supplied. Missing sections stay absent.
Empty content succeeds with `body` set to an empty string. No admission check applies.
Only the generated Work state block is removed with `journal.StripWorkState`.
Comments are not joined to the body. Use `ticket.journal` for journal entries and `ticket.show` for state.
Each explicit content read calls tracker `Get` for that full reference.
The existing HTTP transport revalidates conditional reads. The daemon adds no body cache or polling loop.
Tracker edits appear on the next successful read. A tracker failure must not return a stale success response.
Content errors use these HTTP status/code pairs: malformed reference `400/bad_request`;
unknown local ticket, unconfigured repository, or missing/deleted tracker ticket `404/not_found`;
no tracker or failed upstream read `503/tracker_unavailable`; quota refusal `409/rate_limited`.
Error messages do not include upstream response bodies or credentials.
The board client fetches content only when the operator selects a ticket.
It keeps content, ticket state and journal entries separate. Empty content is a successful read.
After a read failure, show content as unavailable and offer a retry. Retry quota failures later.
Content reads do not change state, labels, holds, journal entries or events.
An idempotency key does not turn a content read into a write.
Listing tickets and reading state or journal entries do not fetch tracker bodies.

`istari delivery submit` submits the current direct ticket's candidate (section 4.3). CLI ticket output shows delivery mode, target, base, candidate, published SHA, step, check results, findings and verdict.
Direct approval uses `istari gate approve` or `istari gate reject` with a trusted human actor. Direct tickets hide PR-only actions.
`istari doctor` checks target existence, settings and credential capability. It shows protection refusal when observed; it does not promise that protection permits publication.
CLI errors show recoverable failures and next actions, including candidate retry, reconciliation and required CI waits.

```
istari init                          # create a project from a repository, create .istari/
istari repo add|remove|list          # project repositories
istari daemon [--config] [--paused]  # start the daemon (--paused: hand-out paused); daemon install — as a system service
istari whoami                        # role, ticket, task, permissions (for an agent)
istari doctor                        # check Slack, tracker, VCS, harnesses
istari slack setup                   # create the Slack app from a manifest, store the tokens
istari recover                       # restore istari state from the tracker
istari workspace list|prune          # ticket worktrees


istari ticket list|show|create|check|refine|ready|pause|resume|cancel|reopen
istari ticket retry <ref> [--reason "<text>"]  # restart failed tasks, lift attempts_exhausted; on used-up review rounds grant one more and name it (section 4.3)
istari ticket unhold <ref> [--anyway]  # lift a budget_exceeded hold, or a needs_input hold without an open question (sections 4.3, 7.5)
istari ticket answer <ref> [--question <id>] ("<text>" | --reject "<reason>")  # a human answers an open question; the last answer lifts needs_input (section 4.6); --reject rejects a spec change (section 4.3)
istari ticket create --file plan.yaml  # a set of linked tickets in one call
istari ticket priority <ref> <P0..P3>
istari ticket size <ref> <XS|S|M|L|XL>  # a trusted human raises the size label and budget (section 7.5)
istari ticket deps [ref]             # dependency graph and zone overlaps
istari task list|show|claim|renew|release|complete|fail|block|unblock
istari run list|show|logs [-f]|attach|stop
istari gate list|approve
istari gate reject <gate> "<reason>"  # a human returns a ticket in awaiting_approval for rework; the round counts against max_review_rounds (section 4.3)
istari plan submit --file plan.yaml  # plan: slices, seams, change zone; spec_change for the owner's spec approval (section 4.3)
istari review submit --file r.yaml   # review report: findings on two axes
istari review reply --finding <n> "<why>"  # implementer: reply to a finding of the latest review
istari report                        # report: PRs in review, holds, spend

istari post|reply|schedule           # messages to the ticket thread
istari ask|decide|assume|checkpoint  # ticket journal entries
istari tail [--project] [--ticket] [--type] [--after]
istari wait  <filter> [--timeout]

istari agent list|add|remove         # profiles and roles
istari user link|list|grant
istari pause|resume [--all|--project]
istari top [--theme <name>]          # TUI
istari theme list|check              # TUI themes
```

Conventions: `--json` on every command, stable exit codes (0 success, 1 failure or timeout, 2 usage error), `--idempotency-key` on writing commands. The CLI talks to the daemon over a unix socket locally or over HTTPS with a token remotely.

The API operation `ticket.size` takes `actor`, `ref` and `size` and returns the ticket. Its authorization and size checks are those of section 7.5.

**What a ticket waits for.** `istari ticket list` has the column `WAITING`. `istari ticket show` has the line "Waiting for: <value>". With `--json` both give the same value in the field `waiting`. The value comes from the tasks of the current round, the hold, the journal that istari stored, the state that the PR watch recorded at its last poll, the last `merge.auto_refused` or `merge.auto_waited` event, and the last check event of the run. The commands send no request to GitHub or to the tracker. The first row that applies gives the value:

| Ticket | WAITING |
|---|---|
| `done` or `canceled` | `-` |
| hold `needs_input` | `hold: needs_input (<the first line of the oldest open question>)`; with no open question, `hold: needs_input` |
| hold `waiting_dependency` | `hold: waiting_dependency (<the open needs>)`, for example `hold: waiting_dependency (#3)` |
| another hold | `hold: <reason>` |
| a run holds a task of the ticket, and the last `check.started` of that run has no `check.ended` | `<moment>: <check> running <time>`, where the moment is `checkpoint` or `pr open` and the time is the time since the start in its largest whole unit (`45s`, `3m`, `1h`), for example `checkpoint: flaky running 3m` |
| a run holds a task of the ticket | `agent: <profile> (<stage>)`, for example `agent: implementer-1 (implement)` |
| the verify task is open | `verify: CI pending (<the names of the checks that still run on the head>)`; when the PR watch does not know the names, `verify: CI pending` |
| an implement task of a rework round is ready and the head is red | `verify: CI red, rework round` |
| the approve task is open and auto mode refused the head | `approval: auto-merge refused (<the conditions of the last merge.auto_refused>)`, for example `approval: auto-merge refused (size, assumptions)` |
| the approve task is open and auto mode waits at the head for the CI of the main head (section 4.8) | `approval: auto-merge waits for main CI (<state>)`, where the state is `red` (also for a cancelled run), `running`, `no CI`, `unknown`, or `read failed: <cause>` when the last read of the head of main failed, for example `approval: auto-merge waits for main CI (red)` |
| the approve task is open | `approval: GitHub review` |
| the merge task is open | `merge: queued` |
| a task is ready and no run holds it | `<stage>: queued`, for example `review: queued` |
| none of the above | `-` |

---

## 10. TUI (`istari top`)

An interactive session opens the English inbox in `docs/tui/inbox.png`. A noninteractive invocation prints the project board.
The inbox shows all projects. Tab and Shift+Tab select a project. Ctrl+K searches all tickets and commands.
Group tickets by Needs You, In Progress, Done Today (UTC), and Queue & Holds. Search includes archived tickets.
Select a ticket with arrows or a click. Keep the selection by reference during background refresh.
Show the recorded delivery target, stage, question and recent journal entries beside the list.
Below 68 columns, stack the list above the detail. Enter toggles full detail. H expands or collapses all journal entries.
Start each event with its UTC time, type and actor. Group the answers with their question.
Show the date when it changes. Wrap text and code at 84 cells or the available width.
Show two lines of entries longer than three lines until the operator expands them.
Space or a click toggles one event. Use arrows to select events in expanded history.
Use j and k to select tickets. PgUp and PgDn scroll the detail. Keep the original journal data.
A opens the answer editor or the decision screen. Section 10.4 applies. Esc returns to the list.
Use the dark inbox palette with teal selection, amber questions and green completion. Respect NO_COLOR.
Press 1 for the project board, 2 for tickets, 3 for decisions and 0 to return to the inbox.

The project board shows one project. It uses the existing daemon API for monitoring and operator actions.
It has no chat with agents. Opening a ticket changes no daemon state.

### 10.0 Visual language

The mandatory board mockups are `docs/tui/agents.png` (board), `tickets.png` (wide detail), and `decisions.png` (narrow detail).
Their source is `docs/tui/mockups.html`. Keep the four frame names and regenerate all PNGs with `sh scripts/mockups.sh`.
Use rounded panels, embedded titles, whitespace between panels, and no outer screen border.
Focus uses an accent border and a visible selection mark. Selected cards have a surface fill.
Colors use section 10.5 roles. State and hold labels remain readable without color.
Only a running agent has an animated indicator. Raw logs do not appear on the board.

The header shows project, occupied and total configured slots, blocked tickets, Needs you, completed today in UTC, and daily spend.
Counts apply to the selected project before filters. Count each ticket once.
A lost connection shows `daemon not available` and the last data time. Reconnect reads all data again.
The footer shows keys. Help explains keys, states, holds, symbols and color roles; `j` and `k` scroll help.

### 10.1 Board

![Board](tui/agents.png)

Show one card for each visible ticket in the selected project. Use these stages in order.
Planning (`planning`), Implementation (`in_progress`),
Review (`in_review`), Delivery (`awaiting_approval`).
Keep empty stage columns visible. Omit new and ready tickets from the board and History.
Needs You and search list matching new and ready tickets in a separate group without adding stage columns.
Use stage colors for card borders. Show a hold and its blocking references on one line. Do not repeat the hold.
Keep the four stage columns side by side when the terminal changes size. On narrow screens, remove the outer panel borders and shorten stage names and ticket references as necessary.
History, expanded Done, search and Needs You use stacked groups so that expanded cards remain reachable.
Done contains tickets completed today in UTC and starts collapsed with its count.
History includes older done tickets and all canceled tickets.
A hold never moves a card out of its stage.

Cards show reference, priority, title, time in stage and a short status.
Show the actual agent and operation when recorded, queue reason or blocker, and a known blocking reference.
A queued task has no active agent. A paused ticket can still have a run saving a checkpoint: show both facts.
Do not infer progress, an operation or a next step. Unknown fields show unknown.
Parent progress is completed children out of all children. Link children from other projects in detail without adding their cards.
Delivery distinguishes approval, merge waiting and direct publication when API data permits.

All, Running, Needs You, Blocked and Paused filters compose with project selection and search.
Blocked means an unfinished ticket with a hold other than paused, or an unresolved dependency reported by the API.
In each column, put tickets with a running agent first. Use the same rule as the Running filter.
Within each group, sort by priority, stage age or last activity. Use the full reference as the final tie break.
Needs You exposes matching cards even in collapsed columns.
Arrow keys and `hjkl` move selection. Mouse users select the same cards.
On the board, Tab and Shift+Tab cycle through nonempty expanded groups in both layouts.
Select the first card in the destination group. Keep selection when only one group has cards.
Enter or a click opens detail. Refresh preserves focus by full reference, including stage changes.
When a filter removes a card, select the nearest remaining card.

### 10.2 Ticket detail

![Wide detail](tui/tickets.png)

At 100 columns or more, center ticket detail over the board. Use 85% of its width and height.
Keep the board layout behind the overlay. Use full-screen detail below 100 columns or eight body rows.
Enter and click open the same view. Escape restores the selected card and the board scroll position.
Show the ticket title and stage. Show pending questions and decisions first, followed by recorded work, blockers and delivery links.
Use the active agent, current operation and elapsed time when available. Keep direct delivery separate from PR actions.
Show the complete recorded work history of the selected ticket across all agents, stages, runs, retries and handoffs.
Use reverse journal order. Preserve distinct entries, including repeated text. Do not filter by the active run or agent.
Use the original Tickets timeline: UTC time in HH:MM format, a colored ●, a bold type label and the text.
Show the recorded actor name or role when available. Omit absent actor fields; do not generate identities or missing history.
Use stage milestones, plan summaries, questions, answers, decisions, checkpoints, review results, CI failures and work comments.
Keep recorded assumptions, size changes and finding replies. Keep pending questions and proposed decisions above the history.
Indent every recorded answer under its own question and each choice under its decision, with the recorded chooser.
Keep orphan answers visible. Preserve line breaks and wrap long text, including unbroken words, inside the window.
Use section 10.5 color roles and keep type labels readable without color. A red checkpoint uses the err role.
Show WORK HISTORY · UTC with the visible entry range. Count entries, not wrapped lines.
Show the number of older entries below the viewport. The operator can scroll to the oldest entry without opening the journal.
Show the latest checkpoint checks and the child tickets with their recorded states and titles.
Omit missing fields, empty sections, commands, raw events and technical notes from the summary.
Do not request the tracker description or acceptance criteria. The operator can open the tracker with o.
J switches between work history and journal. A shows previous answers. R shows run history.
Keep recorded-run selection and on-demand full run log access. Keep full transcripts out of default history.
Opening another ticket starts with work history at its newest entry.
Wrap journal text and retain line breaks. Open full logs only on demand.
Use `ctrl+d`/`ctrl+u` for half-page scrolling and `pgdown`/`pgup` for pages.

### 10.3 Needs you

For an ordinary question, `e` opens a multiline draft beside the original question. The draft stays bound to its ticket and question ID.
The editor keeps source offsets across refresh, scrolling and resizing. A closed question or a refused write leaves the draft available to copy.
Spec approval and rejection use their existing actions.

![Narrow detail](tui/decisions.png)

Needs you counts unique tickets with actionable items. Multiple questions on one ticket count once.
Cards show a distinct question or approval prompt and its age. Detail lists every pending item first.
Keep the existing decision eligibility: open questions, spec approvals, ready approval tasks and holds a human can lift.
A completed approval waits for merge and requests no further approval.
A dependency or manual pause alone requests no answer.
Keep the approval restrictions of sections 4.3 and 4.8.
Question and decision text keeps Markdown signs and wrapping. Use theme roles for highlighting.
Reserve the footer input area for the current single-line answer prompt. The answer editor in #544 is separate.

### 10.4 Operator actions

In the multiline editor, Enter adds a line. Use arrows, Home, End, Backspace and Delete to edit.
Tab switches to the source. Move to the first character, press v to mark it and move to the end of the passage.
Press q to insert a Markdown quote or c to add a quote with a comment. Edit each passage as ordinary text.
Ctrl+S previews the complete draft. Use the arrow keys to scroll. Only y in preview sends the answer.
Esc returns from preview to editing. Esc in the editor discards the draft.

Use the existing API and operator identity. Preserve confirmations, prompt cancellation, authorization and refusal messages.
Actions give pending feedback before their API command completes, then success or refusal, including pause and stop.

| Key | Action |
|---|---|
| `P` | switch project |
| `Tab` / `Shift+Tab` | next / previous board column |
| `/` | search |
| `f` | cycle All, Running, Needs You, Blocked, Paused |
| `n` | Needs You |
| `H` | toggle History |
| `s` | cycle sort |
| `S` | stop the active run of the selected ticket |
| `enter`, click | open ticket |
| `esc` | close detail, help or prompt |
| `p` | pause or unpause ticket |
| `r` | resume, or reject a pending spec or gate with a reason |
| `a` | answer question or approve pending spec or gate |
| `u`, `U` | unhold; U uses --anyway for budget hold |
| `t` | retry |
| `x` | cancel ticket |
| `b` | change size on budget hold |
| `o`, `g` | tracker, PR |
| `d` | PR diff, when available |
| `l` | full run log |
| `R` | expand or collapse run history in detail |
| `[`, `]` | select a recorded run; `l` opens its log when history is expanded |
| `J`, `A` | toggle journal or previous answers in detail |
| `T` | next theme |
| `?` | help |

Each write asks for confirmation with `y`. Escape cancels without a write.
Stop targets the selected ticket's active run and asks for confirmation.
The log has its own scrolling and Escape returns to detail.
Recoverable errors state the next action. No action changes scheduling, delivery policy or approval rules.

### 10.5 Themes

The TUI supports themes. A theme changes only colors; the set of screens, the panel layout and the key hints do not depend on it.

**Color roles.** TUI components contain no concrete colors: each element refers to a role, and the theme sets the role's value. This is an implementation requirement: a color set directly in component code is considered a bug.

| Role | Where it is used |
|---|---|
| `bg` | screen background |
| `surface` | background of the selected row, background chip for keys and filters |
| `border` | borders of inactive panels, separators |
| `text` | primary text |
| `text_dim` | secondary text: times, field labels, titles of unfocused panels |
| `accent` | border of the active panel, active tab, ticket identifiers |
| `ok` | running, test green, checkpoint, checks passed |
| `warn` | waiting for a human: decisions, holds |
| `err` | failure, red test, budget exhausted |
| `review` | review stage, state transitions |
| `info` | questions and answers, file reads |
| `note` | assumptions, PRs in review |

A role color can also be `default`: the TUI sets no color for the role, and the terminal shows its own foreground or background color.

**Built-in themes.**

| Theme | Description |
|---|---|
| `terminal` (default) | the terminal's 16 colors; `bg` and `text` are `default`: the TUI matches the theme the user has already configured |
| `istari-dark` | the palette from the mockups |
| `istari-light` | a light variant of the same palette |

**Custom themes.** A file `~/.config/istari/themes/<name>.toml` in which each role is given a color: hexadecimal, a terminal color number or `default`. A theme can inherit from a built-in one (`extends = "istari-dark"`) and override only some of the roles.

**Choosing a theme.** In the config (`[tui] theme = "…"`), with the flag `istari top --theme <name>`, or with the `T` key right in the TUI; a choice made with the key is saved to the config. `istari theme list` shows the available themes, `istari theme check <file>` validates a custom one.

**Rules common to all themes.**

- Meaning is never conveyed by color alone: every state also has a sign (`●`, `◐`, `✓`, `✗`) or a label. The TUI stays readable in monochrome and with color vision deficiencies.
- If the terminal does not support full color, theme values are mapped to the nearest of 256 or 16 colors.
- The `NO_COLOR` environment variable turns colors off; bold, dimming and signs remain.
- `istari theme check` warns if the contrast between text and background in a theme is below 4.5:1. It does not check a pair that has a `default` color: the terminal sets that color.

---

## 11. Security

- **Least privilege.** The run token is bound to a ticket and a role. Refiner, planner and reviewer cannot push; implementer pushes only to its own branch; the merge is done by the daemon, not by an agent.
- **Secrets outside the agent's environment.** Only the daemon has the Slack, tracker and GitHub App tokens. The App's installation tokens live in the daemon's memory, are renewed before they expire and never reach an agent's environment. Without `[github_app]` the daemon uses the token of `gh auth token`: pushes and pull requests are then made as that user, `istari doctor` warns, and the daemon still limits every agent to its own ticket branch.
- **Main branch protection** is configured in GitHub (required reviews and checks). istari relies on it and does not try to replace it. In merge mode `auto` the branch rules must allow the istari app to merge without a human review; `istari doctor` checks that the mode and the rules are consistent.
- **Network.** At the `container` level outbound traffic is restricted to a list: the daemon API, package registries, hosts from the project config.
- **Audit.** Every event contains an actor; for agent actions, also the human whose decision opened the stage.

---

## 12. Configuration

For the Istari project, explicit `at` lists select formatting and fast
affected-package tests at checkpoint. Full, vet, lint, module, race and flaky
checks run at `pr`. The scheduling boundary does not change legacy defaults
or custom commands. Each step retains previous-snapshot verify_red evidence.

Local recovery snapshots have no expiry setting and are kept by default.
Cleanup must protect the latest recovery point of every unfinished ticket and its owning clone, including after worktree loss.
Event retention must keep the recovery journal. Local snapshots provide no remote backup and do not survive machine or clone storage loss.

`[delivery]` is repository-only configuration in `.istari/pipeline.toml`, with the contract in section 4.3.
Its defaults are `mode = "pull_request"` and `target_ci_timeout = "30m"`. Direct mode requires an explicit existing remote `target_branch`.
The timeout must be positive. `[merge] require_ci` defaults to true and covers direct target CI. `merge.method` remains PR-only.

The repository's `.istari/pipeline.toml` can set `[merge] require_ci = false`. The default is `true`.
An omitted value preserves required CI. Optional CI does not change the reported CI status or override GitHub protection.
To start review before verification, set the reviewer stage's `needs = ["implement"]`.
The default remains `needs = ["implement", "verify"]`.

`~/.config/istari/config.toml` — the installation:

```toml
[daemon]
data_dir = "~/.local/share/istari"
max_concurrent_runs = 4               # claimed tasks at once in the whole installation
stop_checkpoint_timeout = "15m"       # time limit of the checkpoint a stopping run makes (section 4.2)
daily_budget_usd = 0                  # spend of all runs per day; 0: no cap

[defaults]                            # for all projects; overridden in .istari/pipeline.toml
max_review_rounds = 3                 # review rounds before a hold
max_attempts      = 3                 # attempts per task
plan_gate         = false             # true — implementer waits for a human to approve the plan
priority          = "P2"              # ticket priority if the author did not set one
zones             = "serialize"       # "serialize" | "warn" | "off": what to do when change zones overlap
max_run_tokens    = 0                 # per run; 0: no own limit
max_run_cost_usd  = 0                 # per run; 0: the ticket's budget left only

[defaults.merge]
require_ci    = true                  # false: CI does not block verification or merge in istari
mode          = "after_approval"      # "manual" | "after_approval" | "auto"
auto_max_size = "S"                   # in auto mode: tickets no larger than this size are merged without a human
method        = "squash"              # "squash" | "merge" | "rebase"

[defaults.merge.auto_max_lines]       # in auto mode: changed lines (additions + deletions) by ticket size
XS = 50
S  = 200
M  = 500
L  = 1000

[defaults.merge.auto_max_files]       # in auto mode: changed files by ticket size
XS = 3
S  = 10
M  = 20
L  = 40

[defaults.max_concurrent_runs_by_role] # claimed tasks at once per role; a role not listed has no own limit
reviewer = 2

[defaults.budget_usd]                 # ticket budget by size
XS = 2
S  = 5
M  = 15
L  = 30

[roles.reviewer]                      # how a role runs; absent — the adapter's default
harness = "claude-code"               # a registered harness; another stops the daemon start
model   = "claude-opus-5-5"           # absent — the harness's default model for the role
# reasoning_effort = "medium"          # Codex only; absent — the adapter's default

[github_app]                          # VCS (section 3.1): pushes, pull requests, checks and reviews; absent — the gh CLI's token (section 11)
app_id      = 123456
private_key = "~/.config/istari/istari-app.pem"   # the App's private key; only the daemon reads it
                                      # the installation is looked up per repository

[slack]
app_token = "env:SLACK_APP_TOKEN"     # Socket Mode
bot_token = "env:SLACK_BOT_TOKEN"
ops_channel = "#agents-ops"

[tui]
theme = "terminal"                    # "terminal" | "istari-dark" | "istari-light" | name of a custom theme

[report]
at = "08:00"                          # morning report in Slack

[retention]                           # how long istari keeps its data; the daemon removes old data in a pass once an hour
events      = { mode = "keep" }       # "keep" | "delete": delete removes events older than after, except the last state of each ticket and task and the kept kinds (below)
transcripts = { mode = "keep" }       # "keep" | "delete": run transcripts of runs that ended more than after ago
daemon_log  = { mode = "keep" }       # "keep" | "delete": rotated daemon log files older than after
workspaces  = { mode = "delete", after = "0m" }   # "keep" | "delete": worktrees of tickets that finished more than after ago; "0m" — at once (T11, T13)
repos       = { mode = "keep" }       # "keep" | "delete": clones of repositories that no project names, unused for after
branches    = { mode = "keep" }       # "keep" | "delete": remote istari/* branches of tickets that finished more than after ago

[[project]]
name    = "web"
repo    = "acme/web"
tickets = { provider = "github" }     # by default — issues of the same repository
slack   = { work = "#web-agents", decisions = "#web-decisions", owner = "@alex" }
trusted = ["alex"]                    # admitted without a human (section 4.5); absent — everyone with write access
admission = "trusted"                 # "trusted" | "label" (section 4.5): "label" — only a trusted member's manual admission; absent — "trusted"
max_concurrent_runs = 2               # claimed tasks at once in this project; absent — no own limit

[[project]]                           # a service made of two repositories
name  = "billing"
slack = { work = "#billing-agents", decisions = "#billing-decisions", owner = "@alex" }

  [[project.repos]]
  repo    = "acme/billing-service"
  primary = true                      # parent tickets are created here

  [[project.repos]]
  repo      = "acme/billing-core"
  done_when = "released"
  link      = "package"               # how it is linked (section 4.4): package | submodule | path | none; none — soft unavailable
```

Each table of `[retention]` has `mode` and `after`. `mode` is `keep` or `delete`. An absent table gets the default of the example above. The default of `workspaces` is `delete` after `"0m"`: istari removes a worktree at once when its ticket is done or canceled (T11, T13). The default of the other tables is `keep`: istari keeps the data as before. A table that is present replaces its default; in it, an absent `mode` is `keep`. `after` is a time such as `"30d"`, `"12h"` or `"90m"`; the units are d, h and m. A table with mode `delete` must have `after`. An unknown table, an unknown mode, a bad `after` or `after` with mode `keep` is refused when the config loads. The pass records one `retention.passed` event with the mode and the number of removed items of each table.

The delete of `events` keeps some kinds of events at all ages, because istari reads them from the start of a ticket's log as state. A ticket can stay open for longer than `after`. The kept kinds are `journal.*`, `ticket.plan_created`, `gate.approved`, `ticket.round_granted`, `ticket.transitioned`, `ticket.hold_set`, `ticket.hold_cleared`, `merge.auto_*` and `vcs.closed`. The delete removes the other events, for example `run.usage`, `run.tool`, `task.*` and `sync.*`. A run keeps the total of its `run.usage` events in its record as its estimate, so the spend of a run that `istari whoami` shows does not change after a delete. The estimate does not count against a budget (section 7.5).

`.istari/pipeline.toml` — in the repository, versioned together with the code. Its `[checks]` (section 7.7) are read from the main branch:

- **Named checks.** Each key of `[checks]` other than `concurrency`, `test_files` and `verify_red` is a check: a name and a command, run through `sh -c`, so any language and tool works. `typecheck` and `test` run at every checkpoint, `full` before `istari pr open`; a project without `full` gets `test` there. A check of any other name, such as a format, lint or dependency check, runs at every checkpoint and before `istari pr open`, and a red one fails both the same way a red `test` does.
- **When a check runs.** A check given as a table, `{ run = "…", at = [...] }`, says when it runs: `at` lists `"checkpoint"`, `"pr"`, `"delivery"` or a combination. Direct final checks use the union of `pr` and `delivery`, once per check (section 7.7). A string keeps the defaults above.
- **Test files.** `test_files` lists glob patterns of the project's test files, matched against the whole path from the repository root; `**` matches any number of directories, so `"**/*.check.ts"` is every `.check.ts` file. Without `test_files` the usual conventions apply: a name with `_test.`, `test_`, `.test.`, `.spec.` or `_spec.`, or a directory named `test`, `tests`, `__tests__` or `spec`. It decides everything that asks "is this a test?": the slice's change to tests, `verify_red` and the note "no test change in this slice".
- **The slice's tests.** `{files}` lists changed test files. `{dirs}` lists their directories as `./<dir>`. Both use shell quoting. Checkpoint and `verify_red` commands use the slice selection. A checkpoint without changed tests records a skipped placeholder check. Before PR opening or update, placeholders use the complete proposal selection. An empty final selection removes `{files}` and uses `.` for `{dirs}`; the configured command still runs. `{base}` is the explicit resolved proposal base for final commands. A command without placeholders runs as configured.
- **Scheduling.** `concurrency` is an integer from 1 to 32, default 1. A check table can set `needs`, a list of prerequisite check names. Unknown names and cycles are refused. A prerequisite outside the selected moment has no successful result for that invocation. `exclusive` defaults to true; set false only for independent readers. Exclusive checks run alone. Legacy commands remain serial and non-cacheable unless explicitly opted in.
- **Reuse.** `reuse` defaults to false. True declares reproducibility and requires `exclusive = false`. Only simple `go test` commands without shell expansion, `-race` or `-count` can reuse. Unknown commands run. Race and flaky checks reject reuse. Ignored files, module dependencies, workspaces and local module replacements disable reuse. The local cache is disposable; CI and repetitions remain independent.
- **Refusal.** Unknown check keys, missing `run`, invalid moments, invalid scheduling settings, prerequisite cycles and unknown dependencies are refused with file and line diagnostics. `verify_red` must be boolean and `test_files` must list patterns.

A stage key `harness` is refused when the pipeline loads: a slot belongs to one harness, and the installation config sets it per role (`[roles]`).

```toml
[limits]
max_attempts = 3
max_review_rounds = 3
max_size = "L"                        # larger tickets are split before work starts
questions = "decide"                  # or "hold"
max_assumptions = 3                   # assumptions per ticket; beyond that — a hold
self_review = true                    # implementer reviews its own work before opening the PR

[checks]                              # run by code, not by an agent; each command through sh -c
typecheck = "go vet ./..."            # at every checkpoint
test      = "go test -short {dirs}"   # at every checkpoint; {dirs}, {files}: the slice's tests
full      = "go test ./..."           # before istari pr open: the whole suite
format    = "test -z \"$(gofmt -l .)\""                   # any other name: at every checkpoint and before istari pr open
tidy      = { run = "go mod tidy -diff", at = ["pr"] }   # at: "checkpoint", "pr"
test_files = ["**/*_test.go"]         # which files are tests; absent — the usual conventions
verify_red = true                     # a new test must fail on the code of the previous checkpoint

[merge]
irreversible_paths = ["migrations/**", "api/**", "deploy/**", "go.mod"]

[[stage]]
name = "refine"
role = "refiner"
standard = ".istari/ticket-standard.md"

[[stage]]
name = "plan"
role = "planner"
gate = false                          # overrides plan_gate for this repository

[[stage]]
name = "implement"
role = "implementer"
needs = ["plan"]
isolation = "worktree"
timeout = "45m"

[[stage]]
name = "review"
role = "reviewer"
needs = ["implement", "verify"]

[[stage]]
name = "approve"
kind = "human"
via = "github_review"
```

---

## 13. Repository structure

```
cmd/istari/            entry point: daemon, CLI, top
internal/core/         event log rules, projections, state machines, leases, limits
internal/config/       installation config (~/.config/istari/config.toml)
internal/pipeline/     pipeline templates, gates
internal/scheduler/    the tick: lease expiry, delayed actions
internal/store/        storage interface + sqlite
internal/tickets/      TicketProvider + github/
internal/vcs/          GitHub App: branches, PRs, checks
internal/slack/        Socket Mode, Block Kit, thread sync
internal/runner/       environments, run lifecycle
internal/harness/      Harness + claudecode/ + codex/
internal/api/          daemon lifecycle, gRPC/HTTP, SSE
internal/cli/          commands
internal/tui/          Bubble Tea
skill/                 instructions for agents
```

---

## 14. Implementation milestones

| Milestone | Scope | Result |
|---|---|---|
| M1 Core | event log, tasks with leases, CLI `task`/`tail`, sqlite | two processes share the queue correctly |
| M2 Tickets | GitHub Issues adapter, label sync, `ticket-link` check | the `istari:ready` label produces tasks |
| M3 Execution | Runner, worktree, Claude Code adapter, stages refine → plan → implement → PR, ticket journal and checkpoints | a raw ticket becomes a draft PR; interrupted work continues from a checkpoint |
| M4 Slack | Socket Mode, a thread per ticket, agent communication through Slack, morning report | tickets left overnight produce PRs and a report by morning |
| M5 TUI | Agents and Events screens, then Tickets and Gates | real-time observation and stopping |
| M6 Pipeline | review, verify, approve gate, merge, budgets, retries | a ticket reaches merge |
| M7 Expansion | Linear/Jira, container isolation, remote Runners, Postgres | multiple projects and machines |

Every milestone starting with M2 is run through tickets in this repository's GitHub Issues; from M4 on — by istari itself.

---

## 15. Open questions

1. **Where the daemon runs at night.** If it is a laptop, it must not go to sleep: during sleep both the daemon and the agents stop. Options: prevent sleep while unattended work is running, or keep the daemon on an always-on machine. The choice determines the priority of authentication and Postgres.
2. **How a service consumes a component.** The design does not depend on the answer: the linking method is detected automatically on `istari repo add` (section 4.4). Verify on a real pair of repositories that the detection works.
3. **Stages after merge.** Are deployment and verification in production part of the first version's pipeline?
4. **Harnesses.** Which adapters are needed in the first version besides Claude Code?

