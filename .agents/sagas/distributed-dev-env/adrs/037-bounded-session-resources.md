# ADR-037 | Use bounded per-session raises over resource presets

- **Status:** Proposed.
- **Date:** 2026-12-24.
- **Tracking:** [OP1476](https://work.haynesnetwork.com/work_packages/1476).
- **Design:** [DESIGN-075](../designs/075-bounded-session-resources.md).

S, M and L remain the starting presets. Permit independent raises for CPU,
memory, `/tmp` and HOME under explicit template ceilings. That supports a
memory-heavy coordinator on the same CPU profile. Request at least one quarter of an
explicit memory limit, following the existing presets' burst profile. D-21 leaves
placement to Kubernetes.

Keep creation choices immutable. Extend ADR-036's operator-owned resize
record for suspended compute changes and grow the retained HOME claim
through its existing pending-write procedure. Require a configured HOME
maximum before growth. This preserves the Session generation and its
preservation proofs. The pod builder and reporting use the same resolver.
Live observations describe the current pod and claim, while saved intent
drives the next build.

Enable choices after the CRD, operator and client support are in place.
Legacy reads retain their wire shape. Ceiling changes govern future
admission and leave the pod revision alone. Roll back to compatible code
while any retained Session depends on the new fields.
