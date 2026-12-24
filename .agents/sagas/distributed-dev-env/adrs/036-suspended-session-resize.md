# ADR-036 | Keep a suspended session's resize in the existing spec write path

- **Status:** Proposed.
- **Date:** 2026-12-24.
- **Tracking:** [OP1474](https://work.haynesnetwork.com/work_packages/1474).
- **Design:** [DESIGN-074](../designs/074-suspended-session-resize.md).

The creation preset stays immutable. The operator stores a grow-only next-pod
preset and the HOME request in operator-authored spec fields. The proposed
Codex stop acknowledgement policy compares every status field. Using spec
keeps that policy intact. The existing Session writer boundary and lifecycle
caller checks fence the change. The generation advances only while there is
no live executor or active preservation operation to invalidate. Requests
require a confirmed suspension and the retained HOME.

HOME grows in a separate request on the existing bound claim. The Session
records a pending request until its reconciler confirms the PVC write or a
refusal. The Kubernetes PVC resize admission plugin checks storage expansion
policy. Its enabled state, existing authorization and the HOME maximum
decision are review gates before installation.
