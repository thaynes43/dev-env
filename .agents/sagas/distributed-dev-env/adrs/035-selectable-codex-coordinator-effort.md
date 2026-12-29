# ADR-035 | Selectable effort on the named Codex workbench coordinator

- **Status:** Proposed.
- **Date:** 2026-12-13.
- **Tracking:** [OP1089](https://work.haynesnetwork.com/work_packages/1089).
- **Design:** [DESIGN-067](../designs/067-named-codex-workbench-coordinator.md).
- **Supersedes:** The fixed launch pairs in
  [ADR-034](034-model-and-effort-pairs-on-the-named-codex-workbench-coordinator.md).

Tom asked to choose the effort. Meatball relayed his words on 2026-12-12 at
23:45 UTC, “It should be able to pick the effort level I want high for this work”.
ADR-034 records the subsequent decision to ship Astra at `high` first.
[OP858 comment 11859](https://work.haynesnetwork.com/work_packages/858/activity#activity-11859)

## Decision

Require a full model ID and an effort on every named coordinator launch.
The CLI, operator API, agentd and launch preflight use
`protocol.CoordinatorModelEffort` for the same decision and refusal sentence.
The request must match an allowed model ID and an entry in the ordered offered
list `low`, `medium`, `high`, `xhigh`, `max`. The shared rule removes a model's
explicit exclusions and any effort that `ValidateCodexEffort` refuses for it.

| Model | Allowed efforts | Reason |
| --- | --- | --- |
| `gpt-6.1-sol` | `medium` | Keep the established coordinator pair. Exclude `low`, `high`, `xhigh` and `max` pending qualification for this route. |
| `gpt-6.3-astra` | `low`, `medium`, `high`, `xhigh`, `max` | Offer the coordinator client's existing explicit effort range for the Astra choice. |

The offered list follows the native wrapper's existing effort range.
`ultra` is outside that range. Empty values, aliases, case changes and added
whitespace are refused. The native client receives the chosen effort unchanged.

The pinned agent catalog snapshot records model IDs only. Tests verify that
both allowed model IDs are in that snapshot. The existing platform effort
validator supplies the per-model effort check; the snapshot supplies no
independent evidence of effort support or provider availability.

## Scope

The route still requires coordinator intent, the reserved host and a fresh
unique name. Operator routing, caller authorization, live pod ownership,
workbench account, Session and Pod UID fences, ordinary-pool exclusion and the
one-use Remote Control boundary stay in force. Requests that fail a check end
without fallback or retry.

The planned coordinator Session still declares `gpt-6.1-sol` and `medium`.
The OP1033 commissioning request still chooses `gpt-6.3-astra` and `high`.
Fixtures can show that effort reaches the native client. Serving a turn and
phone acceptance require separate authorized commissioning.
