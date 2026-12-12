# DESIGN-072 · Read-only launch readiness

OP831 asks for a check before someone submits a launch. The CLI checks the exact
selectors under the existing caller identity. It reports one sentence per check.
The JSON document is `launch-preflight.v1` with an ordered `checks` array. Each
check has an `id`, a `state` (`ready`, `not ready`, or `unknown`), and a
`reason`. A separate `note` states that provider availability is unchecked.
Exit 0 means every check is ready, 1 means at least one is not ready, and 8 means
a check is unknown with no definite refusal. Usage errors exit 2.

The operator's accepted catalog has no read that resolves a proposed project and
repo. Existing create errors combine unknown projects, ambiguous repo selection
and unreadable catalog data. An additive authenticated GET at
`/v1/launch-preflight` supplies those distinctions, the running operator's model
validation, and the template image and profile. For a selected host, the operator
uses the existing host policy and reports the running pod's configured image.
The client joins host dispatch and Remote Control status on the session UID.
Catalog lookup returns only names needed for explicit selection within the
caller's scope. The CLI uses the existing fleet and opt-in session dispatch views.

Legacy responses keep their current shape. The endpoint reads no Secrets and
creates no session, host, thread, lease, pairing code or approval. The client uses
an existing token file. The report describes the platform at the time of the reads.

The shared Codex model table holds admission and role restrictions. The shipped
CLI catalogs are independent, offline records of upstream release source. CI
compares each snapshot version with its Dockerfile pin and requires a decision
for each slug in the agent image catalog. The agent image serves the model. The
login helper handles sign-in and has a separate catalog check under the same exit
rule. An installed image check requires the exact digest to appear in the
checked-in OCI configuration evidence. A fleet template revision describes the
new-session template. The phone app's view has no operator read.
