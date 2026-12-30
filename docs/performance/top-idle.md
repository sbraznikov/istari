# Idle top measurements

Fixture seed: 508. The fixture has 263 tickets across billing and search,
2600 completed tasks, 1200 completed runs and four ready tasks.
The API server has no runner. No agent starts.
Each independent TopModel uses the real HTTP transport over a Unix socket.
Frames have 160 columns and 36 rows. NO_COLOR is set.

Environment: Darwin arm64, Apple M2, eight logical CPUs. The module requires
Go 1.27.3. The benchmark uses eight Go processors and a normal test build.
The fixture records use 2026-12-13 12:00 UTC. The daemon clock uses the next day.
Bootstrap constructs the clients. Warm polls exclude construction.
Cadence polls wait 500 ms between updates. Each poll also renders a frame.
Results below use three measured iterations per case.

```text
go test ./internal/cli -run '^$' -bench '^BenchmarkTopIdle$' -benchtime=3x -benchmem -o /tmp/istari508-baseline.test -cpuprofile=/tmp/istari508-baseline-cpu.out -memprofile=/tmp/istari508-baseline-mem.out
```

Baseline before production changes:

| Clients | Phase | ns/op | B/op | allocs/op | Requests/op | Response bytes/op |
|---|---|---:|---:|---:|---:|---:|
| 1 | bootstrap | 80,853,264 | 58,541,605 | 307,721 | 280 | 2,539,472 |
| 1 | warm | 84,013,861 | 51,428,717 | 257,621 | 271 | 2,080,244 |
| 1 | cadence | 579,783,153 | 51,699,866 | 257,680 | 271 | 2,080,244 |
| 2 | bootstrap | 174,966,695 | 116,202,717 | 615,137 | 560 | 5,078,944 |
| 2 | warm | 151,077,583 | 102,525,410 | 515,126 | 542 | 4,160,488 |
| 2 | cadence | 654,150,889 | 102,891,280 | 515,190 | 542 | 4,160,488 |

A warmed poll makes two run.list, two task.list, two ticket.list,
one budget.daily, one events and 263 ticket.journal requests.
Store measurements include hidden reads: three run lists, four task lists
and two ticket lists per client per poll.
The transport regression test failed on all three duplicate list operations.

The saved baseline used the same six benchmark cases. At that time,
`BenchmarkTopIdle` was the only benchmark with that name prefix.
The explicit test binary path keeps generated binaries outside the worktree.

After the monitoring change, use the same command with `comparison` in place
of `baseline` in the three output paths. The fixture, clients, warmup,
cadence, measured iterations, dimensions and build remain the same.
The daemon cache is warm before client bootstrap measurements.

| Clients | Phase | ns/op | B/op | allocs/op | Requests/op | Response bytes/op |
|---|---|---:|---:|---:|---:|---:|
| 1 | bootstrap | 26,606,500 | 34,150,533 | 125,262 | 1 | 1,081,205 |
| 1 | warm | 1,558,403 | 1,208,266 | 5,963 | 1 | 152 |
| 1 | cadence | 503,060,639 | 1,219,152 | 5,968 | 1 | 152 |
| 2 | bootstrap | 52,003,945 | 68,284,797 | 250,501 | 2 | 2,162,410 |
| 2 | warm | 2,979,042 | 2,410,242 | 11,916 | 2 | 304 |
| 2 | cadence | 506,346,153 | 2,412,906 | 11,923 | 2 | 304 |

Each warm poll now makes one top.poll request. No projection List calls occur.
The store reads an indexed sequence range in one transaction.
The client applies replacements to spend, active-run and per-ticket history
indexes. Unchanged ticket rows reuse cached metadata and time anchors.
Run history rows are built and cached when the operator opens them.
Only a change to that ticket's runs invalidates its history cache.
Client construction still loads complete retained history once.
No poll reads a transcript. Only the explicit log action calls run.logs.

One client transfers 99.99% fewer response bytes per warm poll.
Warm allocations fall by more than 97%. Warm elapsed work falls from about
84 ms to 1.6 ms. Cadence times include the required 500 ms wait.
The request body measurement is 79 bytes per warm poll after the change.
The baseline did not record request body bytes. The byte counters exclude
HTTP headers. They measure JSON payloads, not socket framing.

Use the local profiles to separate daemon and client call stacks:

```text
go tool pprof -top -cum -nodecount=3 -focus='internal/api' /tmp/istari508-baseline-cpu.out
go tool pprof -top -cum -nodecount=3 -focus='internal/api' /tmp/istari508-comparison-cpu.out
go tool pprof -top -cum -nodecount=3 -focus='internal/cli.topModel|internal/cli.TopModel|internal/tui.Model' /tmp/istari508-comparison-cpu.out
```

| CPU sample time, all six cases | Before | After |
|---|---:|---:|
| Whole test process | 10.47 s | 6.01 s |
| Daemon ServeHTTP call stacks | 1.55 s | 0.11 s |
| Client construction and Update/View call stacks | 0.30 s | 0.14 s |
| Profile wall duration | 14.96 s | 12.36 s |

These are sampled CPU times from one process, not separate operating-system
process counters. Fixture writes, garbage collection and test startup are in
the whole-process totals. They are outside the measured benchmark iterations.
The short profiles include bootstrap and have 10 ms sample resolution.
Use the allocation and payload columns to compare warm polls precisely.
Elapsed times depend on other work on the host. Tests assert no time ratios.

For history scaling, keep the same queue and double completed runs and tasks:

```text
go test ./internal/cli -run '^$' -bench 'BenchmarkTopMonitoringStore|BenchmarkTopIdleHistoryScale' -benchtime=100x -benchmem -o /tmp/istari508-scale.test -cpuprofile=/tmp/istari508-scale-cpu.out -memprofile=/tmp/istari508-scale-mem.out
```

| Warm operation | Completed runs/tasks | ns/op | B/op | allocs/op |
|---|---:|---:|---:|---:|
| TopModel Update/View | 1200/2600 | 1,463,178 | 1,198,161 | 5,955 |
| TopModel Update/View | 2400/5200 | 1,430,542 | 1,193,876 | 5,951 |
| Store Monitor | 1200/2600 | 57,759 | 6,167 | 170 |
| Store Monitor | 2400/5200 | 53,280 | 6,154 | 170 |

TestTopIdleTrafficDoesNotGrowWithCompletedHistory observes the transport.
Both sizes return 152 idle bytes and 767 bytes for one fixed run update.
The test also checks that the next frame shows the active run.
The protocol test checks that unchanged deltas contain no run records.
The store test checks that unchanged deltas contain no projection records.
The sequence index avoids a scan through completed records.
The daemon indexes current task checks separately from historical events.

To assess rendering after the data change:

```text
go test ./internal/cli -run '^$' -bench 'BenchmarkTopIdle/clients=1/warm$' -benchtime=1000x -benchmem -o /tmp/istari508-warm.test -cpuprofile=/tmp/istari508-warm-cpu.out -memprofile=/tmp/istari508-warm-mem.out
go tool pprof -top -cum -nodecount=3 -focus='internal/tui.Model.View' /tmp/istari508-warm-cpu.out
go tool pprof -top -alloc_space -nodecount=12 -focus='internal/tui' /tmp/istari508-warm-mem.out
```

The rendering profile followed the client data change. It preceded the final
removal of duplicate client map construction. View accounted for 680 ms of
sampled CPU over 1000 frames, or about 0.68 ms per frame.
View allocated about 114 MB over those frames, or 114 KB per frame.
At two frames per second, that CPU cost is about 0.14% of one core per client.
Rendering does not account for the reported idle CPU load after this change.
Keep the frame layout unchanged. A frame cache is not justified by these
measurements. Age, animation, themes, resize, selection and editing keep their
existing invalidation and rendering paths.
