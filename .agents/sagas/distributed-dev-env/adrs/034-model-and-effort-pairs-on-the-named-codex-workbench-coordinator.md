# ADR-034 | Model and effort pairs on the named Codex workbench coordinator

- **Status:** Proposed. [ADR-035](035-selectable-codex-coordinator-effort.md)
  supersedes the fixed launch pairs.
- **Date:** 2026-12-13.
- **Tracking:** [OP1088](https://work.haynesnetwork.com/work_packages/1088).
- **Design:** [DESIGN-067](../designs/067-named-codex-workbench-coordinator.md).
- **Supersedes:** Only the fixed `gpt-6.1-sol` and `medium` decision in
  [ADR-030](030-named-codex-workbench-coordinator.md).

Meatball relayed Tom's ruling on 2026-12-13 at 00:57 UTC.

> Start with high and get the dashboard going and then have fable do selectable effort while Astra works independly

Meatball specified the initial scope in the same comment.

> First release slice: exact gpt-6.3-astra / explicit high on the existing guarded workbench path only, preserving Sol/medium, defaults, all access/identity restrictions and rollback.

[OP858 comment 11873](https://work.haynesnetwork.com/work_packages/858/activity#activity-11873)

Selectable effort is tracked in [OP1089](https://work.haynesnetwork.com/work_packages/1089)
under [OP831](https://work.haynesnetwork.com/work_packages/831). The Dev Env
Hardening lead owns that follow-up, which builds on the shared predicate.

## Decision

Require an explicit full model ID and an explicit effort on
`agent-run thread start --coordinator`, the matching operator API request and
the agentd coordinator entry. All three use the same table.

| Model | Effort |
| --- | --- |
| `gpt-6.1-sol` | `medium` |
| `gpt-6.3-astra` | `high` |

Compare both fields byte for byte. Refuse every pair outside the table. The CLI
reports `invalid_input`, the API reports a `coordinator` field error and the
agentd entry returns false. Refusals end the request without fallback or retry.
The native client receives the requested effort unchanged.

## Scope of the change

Coordinator intent, the explicit reserved host and fresh unique client name,
operator API routing, requester authorization, live pod ownership and workbench
account, and the Session and Pod UID fences all still apply. Ordinary-pool
exclusion, ordinary thread admission and the one-use RC boundary stay in force.
The ordinary host config keeps `gpt-6-astra` and `max`. The planned coordinator
Session in DESIGN-067 keeps its declared `gpt-6.1-sol` and `medium`. OP1033's
fresh commissioning thread explicitly selects `gpt-6.3-astra` and `high`.

Before commissioning an Astra thread, verify that agent-run, the operator and
the host's agentd support the pair and that the host has Codex CLI 0.177.3.
Test fixtures can establish that the native client receives the requested effort.
Provider service and phone acceptance still require authorized commissioning.
