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

Human callers, trusted clients and workbench sessions can resize any eligible
session. Ordinary sessions can resize their direct children. Coordinators
can resize their direct task children to S or M only and cannot request HOME
growth. Other callers receive a forbidden response.

HOME grows in a separate request on the existing bound claim. The Session
records a pending request until its reconciler confirms the PVC write or a
refusal. Both the API and reconciler require a configured HOME maximum and
enforce it. HOME growth ships off until OP1479 connects
`resourceCeilings.home`. The Kubernetes PVC resize admission plugin checks
storage expansion policy. Its enabled state and the existing Session writer
boundary are review gates before installation.

Keep the new CRD on rollback. The old operator's whole-object writes, including
raise and Codex remote control, are refused on resized Sessions because those
writes omit the resize records. An old operator cannot resume a Session with
a Pending HOME request or resolve that request.
