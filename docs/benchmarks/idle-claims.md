# Idle claims and inherited priorities

Ticket: gh:sbraznikov/istari#509.
Measurements: 2026-12-29, Darwin arm64, Apple M2, eight Go processors, Go 1.27.5.
Before production revision: `3b5f96287c25e5950ddaf1939776fa361213593f`.
After production file: `internal/core/tasks.go`, Git blob `86f6c937f6f376c41d1d72b861a0574f7696c717`.
The PR head identifies the complete proposed source and benchmark files.
No dependency or toolchain change is part of this proposal.

## Fixtures and commands

`internal/core/idle_claim_bench_test.go` builds real SQLite databases in temporary directories.
Each group has ten tickets, a shared diamond, and a chain of three edges.
The matrix has 1, 8, and 32 independent groups: 10, 80, and 320 tickets.
Each group has ten tasks, except the no-ready case, which has no tasks.
Priorities include P0 to P3 and a configured default.
Completed and canceled sources need an unrelated P1 ticket; they must not raise its priority.
A held source and a source in a paused project still transmit priority.
A separate task dependency raises a P3 task to P0 without changing its ticket priority.
The fixture also contains unrelated claimable work.

Construction and validation occur outside timing.
Successful claims are released outside timing without spending attempts.
The mixed benchmark rebuilds its fixture after each 128 successful claims.
This bounds event history per fixture without deleting production history.

Run the same files against the before and after production source:

```text
go test ./internal/core -run '^$' -bench BenchmarkIdle -benchmem -benchtime=200ms -count=3 -v
go test ./internal/api -run '^$' -bench '^BenchmarkIdlePolling$' -benchmem -benchtime=200ms -count=3
go test ./internal/api -run '^$' -bench '^BenchmarkIdlePollingRates$' -benchmem -benchtime=1x -count=3
```

The core benchmark logs `runtime.Version()`.
The before matrix was repeated with the original production file and all proposed preservation tests.
Those tests passed before and after. They are characterization evidence, not a failing TDD cycle.

The API fixture uses the same eight ten-node groups and task dependencies.
It uses numeric ticket refs so `ticket.journal` can parse each ref.
All unfinished web tickets are held; eight ready tasks belong to the paused project.
The API test checks 80 ticket responses and 56 ready, eight waiting, and 16 canceled tasks.
It checks stored P3 through HTTP and inherited P0 through the public core API.

`pollIdle` follows `topRows` in `internal/cli/top.go`: ticket.list, run.list, task.list,
then one ticket.journal request per ticket during the refresh.
There are 83 HTTP requests per polling operation. No external tracker is configured.
The API does not calculate inherited priority during ticket.list.
This experiment measures daemon request cost through ServeHTTP.
It excludes terminal rendering, network transport, and unrelated daemon loops.
It does not change the TUI requests owned by #508.

## Before and after counters

The tables give medians of three samples. Bytes are rounded to the nearest byte.
No benchmark workload below contains TUI traffic unless its name says polling.

| Operation | Tickets | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
|---|---:|---:|---:|---:|---:|---:|---:|
| TicketPriorities | 10 | 30407 | 23277 | 16379 | 13509 | 147 | 139 |
| ticket list | 10 | 21002 | 22983 | 15223 | 15223 | 130 | 130 |
| task list | 10 | 23361 | 24418 | 12709 | 12708 | 118 | 118 |
| TicketPriorities | 80 | 484640 | 131547 | 133341 | 105101 | 960 | 870 |
| ticket list | 80 | 123734 | 150256 | 119278 | 119286 | 861 | 861 |
| task list | 80 | 134626 | 403244 | 99155 | 99158 | 765 | 765 |
| TicketPriorities | 320 | 6640782 | 954869 | 535901 | 423093 | 3710 | 3371 |
| ticket list | 320 | 469175 | 694447 | 471407 | 471414 | 3362 | 3362 |
| task list | 320 | 516501 | 3578575 | 399122 | 399339 | 2979 | 2979 |
| claim: no ready tasks | 80 | 133698 | 66365 | 88956 | 776 | 890 | 23 |
| claim: only held or finished work | 80 | 266616 | 467315 | 194609 | 197328 | 1640 | 1633 |
| claim: only paused-project ready work | 80 | 914369 | 774601 | 357090 | 201895 | 3104 | 1663 |
| claim: global pause | 80 | 1532139 | 754931 | 486137 | 228999 | 5503 | 1666 |
| claim: paused and available projects | 80 | 1126404 | 2440941 | 466697 | 350358 | 3537 | 2600 |
| API polling refresh | 80 | 2852633 | 3723499 | 1440679 | 1441995 | 11244 | 11244 |

The host had substantial timing variation in the after samples, including unchanged list reads.
For 320-ticket priorities, the before range was 6.60–6.97 ms and the after range was 0.79–2.58 ms.
For paused claims, the before range was 0.88–0.93 ms and the after range was 0.57–0.81 ms.
After task-list samples at 320 tickets ranged from 1.52 to 3.60 ms.
Mixed claim and held claim timings do not establish a latency improvement.
The allocation counters and removed profile stacks give stronger evidence of the work removed.
The held case retains a small graph map allocation in place of its previous withholding map.

The fixed-rate experiment uses the same API fixture for both cases.
Each operation requests 100 claims, one per 10 ms.
Each of two polling clients requests five refreshes, one per 200 ms.
The benchmark joins all workers before it returns and reports each operation count.
Ticker delays extend a sample when the host cannot sustain the requested rate.
The ns/op values include idle intervals and are not claim latency.

| Workload per operation | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
|---|---:|---:|---:|---:|---:|---:|
| 100 claims, no clients | 1006645166 | 1003595333 | 35699640 | 20168312 | 308709 | 165517 |
| 100 claims, 10 refreshes from two clients | 1005574417 | 1015626459 | 51362432 | 35714208 | 423799 | 279876 |

Removing claim graph work reduced allocations both alone and with polling.
Polling itself still allocates about 1.44 MB per refresh.
Do not infer the original installation's CPU percentage from these timings.

## CPU and allocation profiles

Capture profiles in separate processes, one at a time:

```text
go test ./internal/core -run '^$' -bench 'BenchmarkIdleGraph/priorities/32$' -benchtime=2s -cpuprofile=/tmp/509-priority-before.cpu -memprofile=/tmp/509-priority-before.mem -o /tmp/509-core-before.test
go test ./internal/core -run '^$' -bench 'BenchmarkIdleClaims/paused$' -benchtime=2s -cpuprofile=/tmp/509-claims-before.cpu -memprofile=/tmp/509-claims-before.mem -o /tmp/509-core-before.test
go test ./internal/api -run '^$' -bench '^BenchmarkIdlePolling$' -benchtime=2s -cpuprofile=/tmp/509-polling-before.cpu -memprofile=/tmp/509-polling-before.mem -o /tmp/509-api-before.test
go test ./internal/core -run '^$' -bench 'BenchmarkIdleGraph/priorities/32$' -benchtime=2s -cpuprofile=/tmp/509-priority-after.cpu -memprofile=/tmp/509-priority-after.mem -o /tmp/509-core-after.test
go test ./internal/core -run '^$' -bench 'BenchmarkIdleClaims/paused$' -benchtime=2s -cpuprofile=/tmp/509-claims-after.cpu -memprofile=/tmp/509-claims-after.mem -o /tmp/509-core-after.test
go test ./internal/api -run '^$' -bench '^BenchmarkIdlePolling$' -benchtime=2s -cpuprofile=/tmp/509-polling-after.cpu -memprofile=/tmp/509-polling-after.mem -o /tmp/509-api-after.test
go tool pprof -top /tmp/509-core-before.test /tmp/509-priority-before.cpu
go tool pprof -top -alloc_space /tmp/509-core-before.test /tmp/509-claims-before.mem
go tool pprof -top /tmp/509-core-after.test /tmp/509-priority-after.cpu
go tool pprof -top -alloc_space /tmp/509-core-after.test /tmp/509-claims-after.mem
```

All six local CPU and allocation profile pairs above were captured and inspected.
The binaries and profiles stay outside the worktree.
Profiles include untimed fixture construction and validation; benchmark counters exclude them.
Total profile bytes depend on the operation count. Compare stacks and per-operation counters, not profile totals.

| Workload | Before dominant stacks | After dominant stacks |
|---|---|---|
| Priority CPU, 320 tickets | TicketPriorities.func1: 62.58% cumulative; repeated map scans and slices.Contains | Recursive stack removed; ticketPriorities: 2.85% cumulative; priorityTickets: 50.00% cumulative; SQLite.List: 39.87% cumulative |
| Priority allocations | TicketPriorities: 28.08% flat; full ticket map copies plus per-root traversal | ticketPriorities: 8.00% flat; priorityTickets: 7.98% flat; decoding and SQLite reads remain |
| Paused claim CPU | TicketPriorities.func1: 4.32% cumulative; SQLite locks and reads dominate | No priority calculation or claim admission stack; SQLite and decoding remain |
| Paused claim allocations | TicketPriorities: 35.66% cumulative; withheldTickets: 26.26% cumulative; repeated ticket reads | priorityTickets: 48.63% cumulative; one ticket read; no priority propagation or claim admission |
| Polling CPU | SQLite shared-memory locking reaches syscall.rawsyscalln: 66.45% flat | Same locking stack; syscall.rawsyscalln: 70.83% flat |
| Polling allocations | Request construction, JSON, views, SQLite.List and decoding; bufio.NewReaderSize: 22.39% flat | Same stacks; bufio.NewReaderSize: 24.78% flat |

ServeHTTP benchmarks include httptest request construction and response buffering.
Those allocations are visible separately from SQLite and JSON in the profiles.
The profiles do not establish the daemon's production CPU utilization.

## Implementation and preservation checks

One fresh graph holds only priority, needs, finished state, and withholding state.
Priority starts at the stored or configured default value.
An unfinished ticket sends each priority improvement to its needs.
Each ticket can improve at most three times across P3 to P0, including in stored cycles.
Finished tickets receive inherited priority but do not transmit it.
Holds and project pauses do not remove inheritance sources.
There is no cache across calls or retries, and stored priorities do not change.

ClaimReadyIn checks role and project candidates before reading tickets.
It uses the same decoded graph for withholding and priorities.
It returns before priority calculation when all remaining candidates are paused.
Reviewer publication checks retain their original refusal precedence.
Mixed available and paused candidates retain priority sorting and refusal order.
Final claim admission, dispatch version guards, ticket version guards, and lease operations remain in place.

Public SQLite tests check literal priority maps, task inheritance, age and ID ties, and claim sequences.
Mutation cases cover priority changes, completed and canceled sources, completed intermediaries, and setting and clearing holds.
Idle cases cover global and project pause changes, roles, project restrictions, and nil versus empty project lists.
Rejected work keeps its state and attempts and creates no lease or task.claimed event.
A channel-coordinated public clock stops a claim before Append while a pause or hold commits on real SQLite.
The claim loses its version guard, retries, and observes the committed refusal.
After resume, tests check token, owner, lease deadline, renewal, release, and rejection of the old lease.
Existing concurrency, busy-ticket, limits, and expiry tests remain part of the final suite.
