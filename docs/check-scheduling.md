# Check scheduling measurements

Run the runner scenario with:

```
go test ./internal/runner -run '^TestThreeStepsMeasureTheProjectCheckSchedule$' -v -count=1
```

This scenario uses three steps through the public runner checkpoint API,
then the PR API. External commands log arguments instead of running Go tools.
Slice tests use real shell processes. These times measure fixture scheduling,
not production verification cost.

Before the change, the scenario logged 19 commands in 2.236513041 seconds.
Each checkpoint ran `go vet ./...`, `go test -short ./tests`,
`sh scripts/flaky.sh tests/stepN.sh`, and the format command.
Each step also ran the test command on the previous snapshot.
PR verification ran full, format, lint and tidy once each.
The assertion then failed for typecheck and flaky at all three checkpoints.

After the scheduling change, the runner scenario logs 16 commands in
3.069640875 seconds. The three checkpoints finish in 1.694356167 seconds.
Each checkpoint runs format and fast tests, plus previous-snapshot verification.
PR verification runs format, full, vet, lint, race, module checks and flaky.
Flaky receives the resolved base and tests from steps 1, 2 and 3.

Run the public CLI comparison with:

```
go test ./cmd/istari -run '^TestCheckpointAndPRCommandsMeasureThreeStepsBeforeAndAfterScheduling$' -v -count=1
```

The scenario runs these commands through a stepped daemon and real Git repositories:

```
istari checkpoint "Step 1; next step"
istari checkpoint "Step 2; next step"
istari checkpoint "Step 3; next step"
istari pr open --title "Add the feature" --body-file -
```

The selected tests are `tests/step1.sh`, `tests/step2.sh` and `tests/step3.sh`.
Each checkpoint selects its step. Final selection includes all three steps.
External tools log their commands. Fast tests use actual shell test files.
Both configurations run on the same fixtures, without network services.

| Check | Legacy checkpoints | Project checkpoints | Project PR |
|---|---:|---:|---:|
| format | 3 | 3 | 1 |
| fast test | 3 | 3 | 0 |
| verify_red | 3 | 3 | 0 |
| vet | 3 | 0 | 1 |
| flaky | 3 | 0 | 1 |
| full, lint, race, tidy (each) | 0 | 0 | 1 |

Measured CLI elapsed times were 7.538408875 seconds for legacy scheduling and
7.538025708 seconds for project scheduling. These fixture times include daemon
startup and Git operations; they do not estimate production tool cost.
The command logs contain 21 legacy invocations and 16 project invocations.
The context sample reported 285 seconds in 53 flaky invocations after a fast
failure. `TestFailedPrerequisitesSkipDependentChecksAtCheckpoint` now verifies
that a failed fast prerequisite starts zero dependent invocations.

Additional runner scenarios cover bounded overlap, exclusive admission,
child-process cleanup, reuse invalidation and first/last tests after a main merge.
The CLI comparison verifies that local success cannot complete required CI.
The pipeline test verifies the PR/delivery union and the full-to-test fallback.
#528 supplies candidate submission; #573 covers integration and end-to-end direct verification.

`concurrency` bounds independent readers. `needs` names required successful
prerequisites. Exclusive checks run alone. A required failure stops admission
and cancels running work. Skipped and canceled outcomes retain reasons and
durations, and cannot satisfy final gates.

`reuse = true` is an explicit reproducibility promise. Supported read-only Go
tests can reuse only identical input identities. Unsupported commands, ignored
files, module dependencies, workspaces and local module replacements cause misses.
This conservative version reuses dependency-free Go checks only. Race and flaky always run.
Eligible commands use local package paths and optional `-short`, with modules
enabled, `CGO_ENABLED=0`, empty `GOFLAGS` and regular source files only.
The cache remains local and disposable; CI still runs independently.

The partial implementation checkpoint used main's unchanged configuration:

```
istari checkpoint "Added three-step runner schedule evidence and checkpoint selection boundary; next add pipeline execution settings and public CLI coverage"
```

Its required checks passed. Vet took 1.865869167 seconds. Fast affected-package
tests took 92.730201459 seconds. Flaky took 99.955725833 seconds. Formatting
took 0.073482958 seconds. The daemon reads check configuration from main;
this ticket's configuration cannot change its own required check schedule.

## Integration diagnostics

After integration with main `b4f617a`, `go test ./...` failed in the pending
and failure cases of `TestOptionalCIVerifiesARecoveredPullRequest`.
Both cases reported `no_ready_task`. The runner package passed in 391.282
seconds. The recovered-PR fixture manually claimed a task while automatic
runner slots could claim the same task. The fixture now makes the harness
unavailable, so only its explicit task commands can claim work.
The three cases then passed in an isolated run.

The targeted runner schedule passed without race in 14.874 seconds.
The schedule under race passed in 80.037 seconds while other verification
processes ran. An isolated 45-second diagnostic of the reuse test timed out
at its explicit `git fetch` in the proposal-base change. Its stack showed
a child-process wait, not a scheduler lock wait. This diagnostic changed no
required check limit. These failures remain evidence; they do not establish
twenty successful race repetitions.

The subsequent full-proposal runner selection timed out at 600.427 seconds
during a later repetition. Tests were active at the deadline. The early-exit
child fixture kept an output pipe open and consumed the five-second wait
delay on each repetition. The fixture now closes that child's output pipes
and still requires the child's PID to disappear. Its isolated race run
passed in 2.872 seconds; no check limit or repetition count changed.

A process regression also showed that a valid multiline test signature
produced `flaky: no new or changed tests` with exit zero. The test failed
before the parser correction and passed after it. Signature selection no
longer requires the test parameter on the function's first line.

A separate helper-only test file also produced an empty successful selection.
Its process regression failed before the correction and passed after it.
Changes outside test functions now select all tests in the package, including
tests in other files. Changes confined to a test function retain that selection.
