# Working with istari

This repository is run by istari: work goes through tickets, and a ticket
gets into work only when it meets the ticket standard of this repository
(`.istari/ticket-standard.md` and `.istari/ticket-standard.toml`).

## Writing tickets

- `istari ticket check --file ticket.md` shows how a draft deviates from the standard, without changing anything.
- `istari ticket create --file ticket.md` creates the ticket; `--file plan.yaml` creates a set of linked tickets.

## Working on a ticket

When istari starts you as an agent, your identity is in the environment:
`ISTARI_PROFILE`, `ISTARI_ROLE`, `ISTARI_TICKET`, `ISTARI_TASK` and
`ISTARI_TOKEN`, the run token for `istari` commands.

- `istari whoami` — your role, ticket, task and permissions.
- `istari ticket show $ISTARI_TICKET` — the ticket.
- `istari ask` / `istari assume` — questions and assumptions go to the ticket journal. A choice that only a human can make is a question too: give the options and your recommendation, then stop on `needs_input`.
- `istari checkpoint` — record progress; istari runs the checks itself.

You have no GitHub token: pushing and opening pull requests go through istari.

## Requests and recovery

When the project configures `[requests]`, put progress in a checkpoint. Ask one question in the project language.
Use `istari ask "<question>?" --kind technical --context "<evidence>"` for a technical blocker.
After a failed format checkpoint, use `--kind format`. Leave the files unchanged and stop on the hold.
Use `--kind dependency --dependency <ref>` for an open hard need.
Use `--kind owner` with context, two or more `--option "choice | consequence"` values, `--recommend <number>` and `--reason "<reason>"` for an owner decision.
A technical answer cannot authorize a change to requirements. Keep the spec approval process.
Save the remaining work after the semicolon in a checkpoint. A checkpoint does not replace accepted completion.
