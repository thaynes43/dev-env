# CLI and model upgrade checklist

The promotion checklist starts with the shared Codex model table and the offline
catalog test.

1. Read the admission table in [codex_models.go](../internal/agentd/protocol/codex_models.go).
   It records exact model IDs, effort restrictions and the reasons catalog models
   are held back. The operator, agent-run and agentd use the same definitions.
2. On a Renovate Codex pin PR, refresh the matching snapshot and run the protocol
   package tests. A changed pin with the old snapshot fails with the version that
   needs a refresh. The test checks the agent and login helper snapshots for
   undecided IDs, including retained agent versions. It also names permitted IDs
   missing from a snapshot at or after their recorded qualification pin. Record
   a reason for holding an ID back or make the separately authorized admission
   change. A covered catalog passes silently.
3. For promotion, compare the official exact ID and release guidance with the
   installed Codex native catalog. Record its CLI version, catalog fetch time,
   supported efforts and default. Compare these with the shared validators and
   the API, agentd and CLI tests. Use an explicit supported effort. An authorized
   pilot still needs corrected images and available capacity to record what the
   provider actually served.

## Refresh a snapshot

Each [snapshot](../internal/agentd/protocol/codex-catalogs/) records all slugs
from `codex-rs/models-manager/models.json` at the exact CLI source commit. Read
`ARG CODEX_VERSION` from `images/agent/Dockerfile` for `agent.json` and
`images/codex-login/Dockerfile` for `login-helper.json`. Resolve the
`rust-v<version>` tag to an immutable commit, download the manifest at that
commit, and verify the slug extraction and hash. For example, with `pin` set to
the pinned version and `manifest` set to a temporary file:

```sh
commit=$(gh api "repos/openai/codex/commits/rust-v$pin" --jq .sha)
curl -fsSL "https://raw.githubusercontent.com/openai/codex/$commit/codex-rs/models-manager/models.json" -o "$manifest"
sha256sum "$manifest"
jq '[.models[].slug] | sort' "$manifest"
```

Record the version, commit, raw file SHA-256 and complete sorted slug array.
Go tests check the hash's format and read the snapshots and both Dockerfiles
locally. To verify the hash and slugs during review, run these commands from
the repository root. Set `snapshot` to the agent or login-helper file under review.

```sh
snapshot=internal/agentd/protocol/codex-catalogs/agent.json
commit=$(jq -er '.commit' "$snapshot")
manifest=$(mktemp)
curl -fsSL "https://raw.githubusercontent.com/openai/codex/$commit/codex-rs/models-manager/models.json" -o "$manifest"
printf '%s  %s\n' "$(jq -er '.sha256' "$snapshot")" "$manifest" | sha256sum --check
expected=$(mktemp)
actual=$(mktemp)
jq '.models' "$snapshot" > "$expected"
jq '[.models[].slug] | sort' "$manifest" > "$actual"
diff -u "$expected" "$actual"
```

For installed-image evidence, add an official agent image's immutable digest
to `agentImageDigests` after checking its OCI configuration's `CODEX_VERSION`
against the snapshot version. Preserve a replaced agent snapshot as
`agent-<version>.json` in the same directory so a retained or rolled-back host
can still be checked. The login-helper snapshot has no agent-image digests. The
recorded digests cover published agent image releases 2.111.0 through 2.114.0.
An unrecorded digest produces an `unknown` installed check, even when its tag
looks familiar.

## Agent and login helper pins

The agent image runs Codex inference. The login helper handles sign-in and is
pinned separately. `agent-run preflight` prints both catalog observations and
the image the platform reports. The helper's catalog is informational. A model's
presence in source and in an image is separate from what the provider makes
available to the account.

## Historical Codex 0.160.1 discovery

Model catalog, requested model, configured model, and served model are
different evidence. An earlier native discovery with Codex 0.160.1 listed
`gpt-6.1-terra` with low as native default and low, medium, high, xhigh, max and
ultra as supported efforts. The `model.installed` check uses the image's bundled
`models.json` catalog. The bundled 0.160.1 snapshot lacks `gpt-6.1-terra`, so
that check reports `not ready` for the model on the recorded 0.160.1 image.

A coordinator moving a bounded task from Sol 6.1 to Terra 6.1 can explicitly
request `--model gpt-6.1-terra --effort medium`. Empty effort leaves the native
default intact. A served model requires evidence from a model turn.

## CLI currency checks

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
