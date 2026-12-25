# Passive subagent record

[DESIGN-069 part C](../../designs/069-shared-claude-token-invalidation.md#part-c-a-record-of-interrupted-subagents-op1491) records observations from the current launch. The record stays on the pod in `~/.agentd/claude-subagents.json`. The history exporter excludes it.

The loopback fixture ran Claude Code 2.1.354 with scratch credentials. Three background children each wrote a terminal authentication error under a distinct agent ID. Each transcript had a prior accepted response. The parent wrote launch results and failure notifications that named the children. The Go fixture keeps the selected fields with synthetic identifiers, relative times and a synthetic worktree path. It removes prompts, answers and tool payloads.

A foreground Explore call wrote an authentication failure result without an agent ID. It also wrote a child transcript whose metadata linked it to the parent tool use. The test uses the captured shape and checks the join. It uses the same result with its child files removed for the synthetic parent-only case.

The request count covers retained rejection observations. A provider may retry a request several times before the CLI writes one terminal error. Each child ID contributes at most one current incident. A clipped tail can cover the interval between scans. Coverage is incomplete when that interval has a gap or the scan reaches a directory limit. The record also flags its own limits of 64 incidents, 32 rejection keys per incident and 64 KiB.

The Go tests require a newer verified credential write before marking a child answered. They cover an older request that answers late, a manual retry, a child still stopped after another refresh, long transcripts and scan gaps, missing and partial evidence, a restart, a launch change and expiry. A persistently invalid record is rebuilt after three scans. The tests also check shared worktrees, missing worktrees and checkout references outside the pod's work directories. The checkout reference records what agentd saw when it inspected the path.

To regenerate the scrubbed fixture on a host with the pinned CLI and the loopback fence:

```sh
python3 .agents/sagas/distributed-dev-env/verification/claude-401/subagent_record.py \
  internal/agentd/testdata/claude-subagent-2.1.354.json
```

Natural refreshes and tool side effects in a deployed session remain part of installed acceptance.
