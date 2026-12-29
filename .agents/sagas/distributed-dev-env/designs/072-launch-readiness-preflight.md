# DESIGN-072 · Read-only launch readiness

OP831 asks for a check before someone submits a launch. The CLI checks the exact
selectors under the existing caller identity. It reports one sentence per check.
The JSON document is `launch-preflight.v1` with an ordered `checks` array. Each
check has an `id`, a `state` (`ready`, `not ready`, `unknown`, `info`, or
`not applicable`), and a `reason`. A separate `note` states that provider
availability is unchecked. Exit 0 requires evidence that every applicable
check is ready. `info` and `not applicable` do not affect the exit code.
Exit 1 means a definite refusal and 8 means an applicable check is unknown
with no definite refusal. Usage errors exit 2. Authentication and authorization
failures exit 3 with a diagnostic on stderr. An unavailable operator connection
or a failed read exits 5 and prints the first line of the cause on stderr with
the bearer token redacted. An older operator's missing route can still leave
individual facts unknown.

The operator's accepted catalog has no read that resolves a proposed project and
repo. Existing create errors combine unknown projects, ambiguous repo selection
and unreadable catalog data. An additive authenticated GET at
`/v1/launch-preflight` supplies those distinctions, the running operator's model
validation, and the template image and profile. A new session naming only a
repository cannot reach exit 0 because it has no accepted project catalog lookup.
For a selected host, the operator
uses the existing host policy and reports the running pod's configured image.
The host check verifies that the operator has pod exec support without running
any commands. The thread task budget gate stays unknown for a budget-bound
host because evaluating it can update the ledger. For new sessions the profile
check refuses budget-bound session callers and counts their unfinished children
per agent when the caller can dispatch. It also checks Cursor enablement or the
Codex remote host policy where those apply.
The client joins host dispatch and Remote Control status on the session UID.
Catalog lookup returns only names needed for explicit selection within the
caller's scope. Outside the workbench, a session can check only its own accepted
project, a narrower scope than create. The CLI uses the existing fleet and
opt-in session dispatch views.

The coordinator line uses the launch's model and effort check and gives the
same reason when it refuses a pair.
[ADR-035](../adrs/035-selectable-codex-coordinator-effort.md) lists the allowed
efforts.

Legacy responses keep their current shape. The endpoint reads no Secrets and
creates no session, host, thread, lease, pairing code or approval. The client uses
an existing token file. The report describes the platform at the time of the reads.

The shared Codex model table holds admission and role restrictions. The shipped
CLI catalogs are independent, offline records of upstream release source. CI
compares the current snapshots with their separate Dockerfile pins. Each current
and retained snapshot requires an admission decision for every slug and must
include every permitted ID qualified for its pin. The agent image serves the
model. The login helper handles sign-in, and its catalog line is informational
because launch readiness does not depend on which models it lists. The installed
Codex catalog check applies to Codex launches and requires an exact digest in the
checked-in OCI configuration evidence. The installed catalog line describes the
image's Codex catalog, and the coordinator model and effort rule is checked
separately. A fleet template revision describes the new-session template. Phone
visibility remains unknown for Remote Control and existing-host threads because
the operator has no read for the phone app's view.
