# ADR-036 | Keep a suspended session's resize in operator-owned status

- **Status:** Proposed.
- **Date:** 2026-12-24.
- **Tracking:** [OP1474](https://work.haynesnetwork.com/work_packages/1474).
- **Design:** [DESIGN-074](../designs/074-suspended-session-resize.md).

The creation preset stays immutable. The operator stores a grow-only next-pod
preset in Session status because changing spec would invalidate
generation-bound preservation proofs. The normal lifecycle caller checks and
existing status writer permissions fence the change. Requests require a
confirmed suspension and the retained HOME. A request gives no permission to
operate a pod or change a profile.

HOME grows in a separate request on the existing bound claim. The Session
records a pending request until its reconciler confirms the PVC write or a
refusal. The Kubernetes PVC resize admission plugin checks storage expansion
policy. Its enabled state, existing authorization and the HOME maximum
decision are review gates before installation.
