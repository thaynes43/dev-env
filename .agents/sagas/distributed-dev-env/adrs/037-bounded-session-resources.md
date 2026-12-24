# ADR-037 | Use bounded per-session raises over resource presets

- **Status:** Proposed.
- **Date:** 2026-12-24.
- **Tracking:** [OP1476](https://work.haynesnetwork.com/work_packages/1476).
- **Design:** [DESIGN-075](../designs/075-bounded-session-resources.md).

S, M and L remain the starting presets. Permit independent raises for CPU,
memory, `/tmp` and HOME under explicit template ceilings. When an override
supplies the resolved memory limit, request the greater of the preset request
and a quarter of that limit. Keep D-21's placement and eviction policy. Several
sessions can burst above their requests and face eviction on the same worker.

Keep `spec.resources` immutable after create. Add a separate grow-only
`spec.resourceResize` bound to the retained HOME claim on a suspended Session.
Keep ADR-036's `spec.sizeResize` and `spec.homeResize` records. Bind the claim
on the first accepted resize or HOME growth. OP1474 ships with HOME growth
off and can be installed before OP1479 for S, M and L changes. OP1479 enables
HOME growth by connecting `resourceCeilings.home` to the existing pending-write
procedure. Resolve each compute field from the greatest of the selected preset,
creation override and resize override. Extend `?resize=v1` for reporting and
keep default wire shapes. Store memory and HOME readings under `status.agent`.

Roll out the CRD and supporting operator before adding `resourceCeilings`.
Exclude the block from revision hashing. An older operator rejects the whole
templates file while the block exists, stopping new sessions and resumes while
running pods stay up. Roll back ceiling values by emptying the block. Remove
the block only when no Session carries `spec.resources` or `spec.resourceResize`.
