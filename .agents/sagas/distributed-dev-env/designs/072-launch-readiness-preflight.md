# DESIGN-072 · Read-only launch readiness

OP831 asks for a check before someone submits a launch. The CLI checks the exact
selectors under the existing caller identity. It reports one sentence per check.
The JSON document is `launch-preflight.v1` with an ordered `checks` array. Each
check has an `id`, a `state` (`ready`, `not ready`, or `unknown`), and a
`reason`. A separate `note` states that provider availability is unchecked.
Exit 0 means all applicable checks are ready, 1 means at least one is not ready,
and 8 means a check is unknown with no definite refusal. Usage errors exit 2.

The operator's accepted catalog has no read that resolves a proposed project and
repo. Existing create errors combine unknown projects, ambiguous repo selection
and unreadable catalog data. An additive authenticated GET at
`/v1/launch-preflight` supplies those distinctions, the running operator's model
validation, and the template image and profile. It returns only catalog names
needed for an explicit selection, and only on an existing caller's allowed
project scope. The CLI uses the existing fleet and opt-in session dispatch views.
The new route does not appear in any legacy response. It reads no Secrets and
creates no session, host, thread, lease, pairing code or approval. It is a
point-in-time diagnostic, with no guarantee about a later launch.

The shared Codex model table holds admission and role restrictions. The shipped
CLI catalogs are independent, offline records of upstream release source. CI
compares each snapshot's version with its own Dockerfile pin and requires a
decision for each slug in the agent image catalog. The agent image catalog is
required to serve the model. The login helper's catalog is shown for comparison
because the helper handles sign-in. Its model inventory is informational for
launch readiness. An installed image can only be tied to a catalog when its
reported release is covered by the checked-in image evidence. A fleet template
revision alone does not establish a model's presence, especially on existing
hosts. The phone app's view of the target is currently unobservable.
