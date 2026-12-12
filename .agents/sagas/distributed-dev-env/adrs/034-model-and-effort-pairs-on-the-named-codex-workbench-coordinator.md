# ADR-034 | Model and effort pairs on the named Codex workbench coordinator

- **Status:** Proposed.
- **Date:** 2026-12-12.
- **Tracking:** [OP1088](https://work.haynesnetwork.com/work_packages/1088).
- **Design:** [DESIGN-067](../designs/067-named-codex-workbench-coordinator.md).
- **Supersedes:** Only the fixed `gpt-6.1-sol` and `medium` decision in
  [ADR-030](030-named-codex-workbench-coordinator.md).

Tom asked to be able to choose the effort for this work. Meatball relayed his
words on 2026-12-12 at 23:45 UTC, “It should be able to pick the effort level I want high for this work”.
[OP858 comment 11859](https://work.haynesnetwork.com/work_packages/858/activity#activity-11859)

## Decision

Require an explicit full model ID and an explicit effort on
`agent-run thread start --coordinator`, the matching operator API request and
the agentd coordinator entry. All three use the same table.

| Model | Allowed efforts |
| --- | --- |
| `gpt-6.1-sol` | `medium` |
| `gpt-6.3-astra` | `low`, `medium`, `high`, `xhigh`, `max` |

Refuse every pair outside the table, including empty values, aliases, `ultra`,
`persistent` and capitalized efforts. The CLI reports `invalid_input`, the API
reports a `coordinator` field error and the agentd entry returns false. There is
no fallback or retry. The native client receives the requested effort unchanged.
The commissioning request in OP1033 is `gpt-6.3-astra` with `high`.

## Scope of the change

Coordinator intent, the explicit reserved host and fresh unique client name,
operator API routing, requester authorization, live pod ownership and workbench
account, and the Session and Pod UID fences all still apply. Ordinary-pool
exclusion, ordinary thread admission and the one-use RC boundary stay in force.
Host defaults remain `gpt-6-astra` and `max`. Session configuration and agent-run
defaults remain as configured.

The draft source proposal is held for Tom's review of the exact table. Test
fixtures can establish that the native client receives the requested effort.
Provider service and phone acceptance still require authorized commissioning.
