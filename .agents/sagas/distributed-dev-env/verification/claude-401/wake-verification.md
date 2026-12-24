# Claude wake verification

DESIGN-069 §5.5 Part A uses the Claude Code 2.1.354 pin. The launch settings
start a command inside the pod for an authentication failure or a resume.
The command waits on agentd's local wake state. Claude treats the wake as a
system notification.

## Pinned CLI

Run from the repository root on Linux x86-64 with Claude Code 2.1.354, tmux,
Landlock ABI 4 and seccomp notifications. The fixture uses scratch settings,
synthetic credentials, a private tmux server and a loopback Messages API.

```sh
GOMAXPROCS=2 nice -n 19 go build -p 2 -o bin/agentd ./cmd/agentd
nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/wake.py --agentd bin/agentd --acceptance
nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/wake.py --agentd bin/agentd --long-wait
```

The agentd command cases exercise the main 401, a fresh CLI with the same
conversation on `--resume`, exactly one wake on the new login, idle wake,
disabled hooks, a second CLI on the same settings directory, and a hook
ended by the CLI. They check that the user hook runs and compare the user
settings byte for byte. The long run releases the login after 601 seconds
with the launch timeout set to 86,700 seconds.

The composer cases use a fixture command with the same `asyncRewake` form.
The fixture simulates the owner's draft, question, permission dialog, and
running turn. The renewal interval sends zero pane input. The fixture owner
dismisses the test dialogs after checking that they stay open and unanswered.
The expected wake follows the dismissal or the completion of the running turn.

## Go

The tests cover the December 24 timeline, a delayed 401, a failed credentials
write, a lost write timestamp, an unknown request start, a rejected replacement,
and a changed account. The claim cases cover a newer turn or failure, duplicate
callbacks, two refreshes, a dead CLI, a subagent, a fork, compaction, a crash
after a claim, and restart with the CLI alive. Other cases cover the persistent
24-hour deadline, held reports for missing or dead hooks, legacy receipt
validation, and continued launch after a settings write failure.

The credential write succeeds on the first poll while another process holds
the wake lock. The command from the launch settings returns status 2 after a
durable claim. A panic, a missing binary, a killed helper and an unknown argument
all produce a different status. Full daemon polling preserves the request time
of a delayed 401 after its request leaves the transcript tail. It waits for that
evidence when the wake lock blocks the hook's first registration. The tests also
cover an interrupted transcript write, an unreadable state file, a new conversation
on an existing volume, cleanup of old settings and the five-second transcript poll.
A full claim ledger reports a hold and preserves its recorded claims.

Run `make envtest` first. Run the full `internal/agentd` and
`internal/sessiontitle` packages on the final head.

## Installed evidence

Installed checks cover a natural refresh with Remote Control registered, the
real model's response to the notice, and a resume on the previous image.
