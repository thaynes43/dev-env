# CLI and model upgrade checklist

Model catalog, requested model, configured model, and served model are different evidence. The existing Codex 0.160.1 native discovery lists `gpt-6.1-terra` with low as native default and low, medium, high, xhigh, max and ultra as supported efforts. A coordinator moving a bounded task from Sol 6.1 to Terra 6.1 can explicitly request `--model gpt-6.1-terra --effort medium`; do not infer a served model from the request or discovery. Empty effort leaves the native default intact. This source admission does not prove account entitlement or a successful model turn.

For each future model promotion, compare the official exact model ID and release guidance with the installed Codex native catalog: record its CLI version, catalog fetch time, supported efforts and default. Do not substitute API-surface defaults for native evidence. Compare those facts with the common `ValidateCodexModel` and `ValidateCodexEffort` checks and the API, agentd and CLI regression tests before promotion; update the existing checks and tests only when needed, and select an explicit supported effort. Discovery or a request does not prove the model served. A real pilot also requires separately authorized, non-disruptive capacity and the corrected operator and agentd images.

For future CLI currency work:

1. Check image source pins and installed artifacts separately. The agent image source pins Codex standalone 0.177.3. The login helper stays at 0.160.1 pending its separate keeper prerequisite. An image tag alone does not prove the version installed in an existing session.
2. Renovate's annotated ARG manager tracks the agent image's Codex and Claude pins and proposes updates for the separately pinned codex-login helper on the overnight America/New_York schedule; tool pin updates do not auto-merge. Review and coordinate both Codex pins explicitly under D-78. The official Codex standalone installer checks the downloaded archive digest; Claude uses an exact npm package pin. Verify the normal published OCI signature and identity.
3. A Codex bump must also update and qualify the exact native version guards, offline schema exports, source audit and agent-image qualification. Keep codex-login and its CI expectation at their separately approved pin. Test protocol/readback, managed launch, and single remote-control daemon compatibility before adoption; an ARG update alone does not establish compatibility. Do not self-update a running user HOME or change credential ownership.
4. Busy or attached sessions are protected by the current drain checks. Idle, unattached outdated eligible sessions can automatically drain after prepare-restart proof; a global template change is therefore not a new-sessions-only update. Source and simulated tests do not prove a safe live rollout, retained history, or pairing. Plan an explicitly authorized safe handoff and verify those properties before adoption.
5. Managed Codex tasks require both an operator accepting the model and an agentd image accepting it, plus the existing project and profile gates. The current PilotAgent selector covers Claude remote/local and Codex remote, not Codex tasks. An exact isolated managed-task installation route and capacity remain prerequisites for a pilot; no global template change or task pilot is implied by this checklist.

Cursor's inspected local HOME version symlink points to `2026.10.22-27dcf5f`; that is local artifact provenance, not a verified executable version or managed Cursor integration. The inspected agent image and Renovate pins do not track it. An owner must establish its production tracking and supported update route separately.


The [agent-only 0.177.3 audit](codex-177-upgrade-audit.md) records the exact
catalogue, access-only refresh review, offline protocol evidence and retained
host tests. The platform admits explicit `gpt-6.3-astra` with its existing
effort range and keeps the host default at `gpt-6-astra` / `max`. Agentd and
the operator both need to admit the model for managed requests. Pin matching
images during a separately authorized installation.

Retained 0.160.1 and 0.169.1 hosts qualify for bounded
[package replacement](codex-coordinator-hosts.md#retained-client-upgrade)
after the existing absence and lifecycle checks. The
[0.169.1 audit](codex-169-upgrade-audit.md) preserves the earlier source,
catalogue and CI evidence.

The [OP921 gate and compatibility audit](codex-62-audit.md) records the
2026-11-18 explicit 6.2 probes, complete source-gate inventory and the first
stable upstream catalog containing both IDs (0.169.1). Ordinary source admission
for `gpt-6.2-sol` and `gpt-6.2-astra` does not establish provider availability:
the installed 0.160.1 probes sent both IDs and received provider refusals.
Upgrading the login helper requires a separate keeper schema prerequisite;
Renovate's two-pin bump is insufficient. No default or privileged coordinator
model is promoted by ordinary admission.
