# Check scheduling measurements

Run the runner scenario with:

```
go test ./internal/runner -run '^TestThreeStepsMeasureTheProjectCheckSchedule$' -v -count=1
```

This scenario uses three steps through the public runner checkpoint API,
then the PR API. External commands log arguments instead of running Go tools.
Slice tests use real shell processes. These times measure fixture scheduling,
not production verification cost. CLI coverage remains to be added.

Before the change, the scenario logged 19 commands in 2.236513041 seconds.
Each checkpoint ran `go vet ./...`, `go test -short ./tests`,
`sh scripts/flaky.sh tests/stepN.sh`, and the format command.
Each step also ran the test command on the previous snapshot.
PR verification ran full, format, lint and tidy once each.
The assertion then failed for typecheck and flaky at all three checkpoints.

After the initial schedule change, checkpoints run test and format only,
plus previous-snapshot verification. Full-change flaky selection, prerequisite
scheduling, concurrency, cancellation, reuse and CLI evidence remain pending.
