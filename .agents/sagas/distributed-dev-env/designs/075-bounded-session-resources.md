# DESIGN-075 | Bounded resources per session

**Proposed, 2026-12-24.** [OP1476](https://work.haynesnetwork.com/work_packages/1476) under [OP1475](https://work.haynesnetwork.com/work_packages/1475). [ADR-037](../adrs/037-bounded-session-resources.md) records the decision. This extends the OP1474 contract. [DESIGN-074](https://github.com/thaynes43/dev-env/blob/13de2488de667fdc32554a03065fdf19b45c3d8d/.agents/sagas/distributed-dev-env/designs/074-suspended-session-resize.md) · [ADR-036](https://github.com/thaynes43/dev-env/blob/13de2488de667fdc32554a03065fdf19b45c3d8d/.agents/sagas/distributed-dev-env/adrs/036-suspended-session-resize.md)

## 1. Choice and bounds

Use the existing S/M/L preset as the base, M by default, with optional per-session raises for the CPU limit, memory limit, disk-backed `/tmp`, and initial HOME. An M session with `--memory 16Gi` gets a 4Gi memory request and 16Gi limit with M's 250m CPU request and 4 CPU limit. The same choice on S keeps 100m and 2 CPU. These are examples, subject to the installed ceiling.

| Preset | CPU request / limit | Memory request / limit |
|---|---|---|
| S | 100m / 2 | 1Gi / 4Gi |
| M | 250m / 4 | 2Gi / 8Gi |
| L | 1 / 8 | 6Gi / 24Gi |

The recorded defaults are 8Gi for `/tmp` and 20Gi for new HOME claims. The pod builder uses 8Gi when a preset omits `tmpSizeLimit`. [Storage](001-dev-env-v2.md#66-repos-worktrees-and-storage) · [Size classes and scheduling](001-dev-env-v2.md#72-size-classes)

Put optional per-field ceilings in top-level `resourceCeilings` in the operator's templates, with keys `cpu`, `memory`, `tmp` and `home`. Each key enables new explicit choices for that field only. An absent key refuses a submitted choice. An empty block, `resourceCeilings: {}`, is valid and enables nothing. Requests without choices use the legacy rendering path byte for byte. Clear `resourceCeilings` in the template copy before hashing either the pod revision or the finite review revision. Finite builds cannot use the feature. Keep the preset sizes and the existing HOME hash normalization.

Use one quantity validator at template load, API admission and persisted-record decoding. Accept bounded Kubernetes quantity strings and normalize exactly to whole millicores or bytes. Store the canonical quantities in the CRD, whose schema checks that form. Refuse nulls, empty overrides, unknown or duplicate keys, fractional units at that precision, nonpositive values and overflow. Cap explicit CPU at 8 and memory at 24Gi in source and in the schema of both `spec.resources` and `spec.resourceResize`, independently of the pod-CREATE ceiling in `dev-env-require-cpu-limit`. Reuse the 64Gi template hard bound for `/tmp` in the same places. HOME has the approved configured maximum and the integer storage range. A create override must exceed its preset value and fit its field's ceiling. A resize increase must exceed the current resolved value and fit the current ceiling. A ceiling below a preset disables raises for that field on that preset. Preset selection keeps its existing contract. Validate the entire submitted change before admitting any part.

Only new choices consult ceilings. Persist accepted quantities across ceiling removal or lowering. Refuse a rebuild if a record is malformed or exceeds a hard bound.

When the resolved memory limit comes from an override, request the greater of the effective preset's request and one quarter of the resolved memory limit, rounded up to a whole byte. This follows the S/M/L ratio and tells the scheduler how much to reserve while leaving burst room. When the preset supplies the limit, keep its request. A pod using more than its request remains an earlier eviction candidate under node memory pressure, as L is today. CPU requests stay at the effective preset's request. A CPU override buys burst capacity within its limit. The agent pod's `DEV_ENV_CPU_LIMIT` follows that limit using the existing rendering. [Kubernetes node-pressure eviction](https://kubernetes.io/docs/concepts/scheduling-eviction/node-pressure-eviction/#pod-selection-for-kubelet-eviction)

## 2. Persist intent once and resolve it in one place

- **Create.** Accept `resources` as an `omitempty` pointer in the ordinary Session create request. Map chosen `cpu`, `memory`, `tmp` and `home` fields to immutable `spec.resources`. Keep `spec.size` immutable. The flags `--cpu`, `--memory`, `--tmp` and `--home` apply to fresh creates, including interactive remote mode. Refuse choices on reuse or attachment when no new pod is allocated. Hash the canonical choices with the create request. After caller authorization, return the original Session for an identical accepted retry before checking current ceilings. A different payload under the same key conflicts. Clients preserve explicit choices on retries.
- **Resize.** Keep DESIGN-074's `spec.sizeResize` for S→M, S→L and M→L and `spec.homeResize` for PVC growth. Extend its POST to accept exactly one of `size`, `home` or `resources` (one or more of CPU, memory and `/tmp`). Commit compute increases atomically in a separate `spec.resourceResize`. It holds the cumulative overrides and the latest before/after values for changed fields, authenticated caller, UTC time and HOME claim UID. Equal values are idempotent and leave the record alone. Omitted fields retain their accepted values. A decrease refuses the whole request.
- **Resolve.** Share one `EffectiveResources` function across validation, preflight, rendering and requested-resource views. Select the preset from `spec.size` and `spec.sizeResize`. For each compute field take the maximum of the preset value, `spec.resources` and `spec.resourceResize`. Apply §1 for requests. Initial HOME uses the create override or template size with the creation preset's storage class. Once provisioned, the owned claim's request is authoritative for HOME. Show pending growth separately. Live pod observations never drive the next build.

Use one transition rule on `spec` to refuse addition, change and removal of `resources` after create:

```cel
has(self.resources) == has(oldSelf.resources) &&
  (!has(self.resources) || self.resources == oldSelf.resources)
```

Both `raise.go` and `codex_rc.go` update whole Sessions. An older replica can omit an unknown field, so removal must fail admission.

At the Session root, refuse `spec.resourceResize` on create. An addition or change requires suspended intent, phase `Suspended`, no pod and no archive record on both old and new objects. Cumulative overrides can only stay equal or increase, and at least one must increase on a change. Keep each recorded override and require `!has(oldSelf.spec.resourceResize) || has(self.spec.resourceResize)` to prevent whole-record removal. Use bounded quantities in CEL and check growth against the prior resolved values at the API. The claim UID is immutable and must match `spec.sizeResize.homeUID` and `spec.homeResize.claimUID` whenever present. Unchanged records carry through ordinary updates and resume. A compute record advances generation under the same preservation restrictions as DESIGN-074.

Bind the retained claim UID at the first accepted resize or HOME growth. Check any existing original-HOME proof and enforce the recorded UID on regular and hold pod mounts. Reuse the existing create and lifecycle authorization for ordinary private-HOME Sessions. Summoned, finite canary/pilot and shared-workspace routes stay outside this feature. The portal uses its existing read authorization. The coordinator caller kind can still create only S or M and must omit `resources`. Allowing choices for that caller requires its own decision.

A Refused HOME record releases its own UID binding for resume and mounts when an owned replacement claim exists. If the claim is missing, the rebuild waits for recovery and `show` names the missing claim. The installed schema still preserves the recorded UID. After manual recovery onto another claim, a later HOME or preset increase that would change or contradict that UID is refused and names the recorded claim. Any separate size, compute or preservation binding still applies.

Direct-parent resize authority requires the child to have been created at or after the current parent Session. A restored or recreated parent cannot resize children that predate it.

| Lifecycle event | Resource decision |
|---|---|
| Normal resume, approved image move, or replacement after eviction | Resolve the same Session intent for its next pod. Use ordinary resume, preservation and Pod admission checks. Reuse the owned HOME and conversation. A missing or replaced HOME holds the rebuild for recovery only when `spec.sizeResize`, `spec.homeResize` or `spec.resourceResize` records a claim UID, or an existing preservation proof already requires that claim. A Session with only `spec.resources` keeps the existing missing-claim path, so a fresh create never waits for a claim it has not made. |
| Rescue hold | Render S for CPU, memory and `/tmp`. Mount the same retained HOME. Show the regular next-pod intent alongside the hold's actual resources. |
| Restore from a rescue bundle | This is a new Session and claim. Use the caller's new preset or validated explicit choices and the existing restore checks. Bundle contents do not supply resource intent. |

## 3. HOME and races

An owned, already bound HOME can only grow while its Session is fully suspended. Check the current claim request and the configured `resourceCeilings.home`. A missing maximum refuses growth, including the legacy `--home` form. DESIGN-074's enabled PVC resize admission must accept a server dry run on the existing class. The controller records a pending request, patches that same claim with UID and resource-version preconditions, and resolves the request on a read of that claim after an ambiguous write. Keep the PVC name, UID, class and binding. A successful write means Requested. Show backing capacity and mounted filesystem size separately until CSI and the filesystem catch up. Preserve the normal mount that lets filesystem expansion complete. Never attempt a compensating shrink.

Before setting a HOME maximum, use a capacity reading from an authorized storage operator (§7). Resolve the pool from the actual StorageClass (`gasha01-rbd` maps to `k8s-rbd` in the documented deployment). Record the timestamp, `ceph df detail` pool **MAX AVAIL**, health and quota. Compare writable logical bytes with planned allocations and growth plus an agreed reserve. Unknown or inadequate headroom holds the HOME maximum and the HOME proof. [Ceph pool capacity](https://docs.ceph.com/en/latest/rados/operations/monitoring/)

The server reads the Session live and checks authorization, confirmed suspension, pod absence and the retained claim as in DESIGN-074. Resize compares and swaps on that Session resource version. A competing change yields 409 and the caller may submit a fresh request. If resume wins, resize is refused. If resize wins, resume rechecks the current record. A pending HOME write fences resume, mount, replacement and archival until resolved. The reconciler rechecks live intent, and a repeated suspend preserves the pending request.

## 4. Requested, configured and actual

Use the same projection for the CLI and read-only portal. **Requested** shows the next regular pod's preset, CPU and memory requests and limits, `/tmp` limit and HOME request. Include a pending HOME target separately. **Configured** reads the bound pod spec and the owned PVC request. **Actual** reads the running agent container's CPU and memory from `containerStatuses[].resources` and shows the current agentd sample's working set and cgroup limit where available. If a resize is pending, the pod spec can lead the kubelet. Label both and identify the difference from requested intent. Use the bound pod's `emptyDir.sizeLimit` for the `/tmp` cap and the claim's reported capacity and current mount's filesystem size for HOME. The `/tmp` size limit shares node disk and does not reserve it. [Kubernetes container resize status](https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/) · [Kubernetes emptyDir](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir)

Reuse `fleet_resources.go`'s bounded live reads and Session/Pod UID ownership checks. Check claim identity and the sample's executor UID too. A missing, replaced, unstarted or stale source yields Unknown for its measurement. A Pending pod can still show configured resources and its scheduler reason. Suspended `show` can still show intent and claim evidence. Keep fleet's existing phase filter. An out-of-band pod change is visible as drift and has no effect at the next pod build.

Extend the `?resize=v1` view to include resource sizing and use the same opt-in query on fleet. Text `show` and `fleet`, explicit JSON `show --resources` and `fleet --resource-sizing`, and authorized portal reads use it. Absent sizing details mean Unknown in text and unavailable for explicit JSON. Keep ordinary JSON, `show --json --once`, usage export and the existing fleet `--resources` payload unchanged. Reject `show --resources --once` before connecting. Only preset promotions change the existing `size` field.

Fleet text summarizes each bound pod on one line and counts sessions without a bound pod. Text `show` and the portal put current use first, then compare the three sources per resource. Use binary units in the display and exact byte counts in JSON.

## 5. Capacity and warnings

Under D-21, preflight reports the resolved requests and limits. Create reports any scheduler reason already available, and `agent-run show NAME -o text` shows later observations. Keep the existing non-preempting priority of −10 and check worker ephemeral-disk headroom before enabling larger `/tmp`. [D-21](001-dev-env-v2.md#73-capacity-the-scheduler-not-a-fleet-cap)

We recommend accepting the burst risk under D-21's existing placement and eviction policy. On an otherwise empty worker with 15 allocatable CPUs and about 101Gi allocatable memory, the scheduler can place 16 M sessions raised to 24Gi (250m CPU and 6Gi memory requested each). They request 4 CPU and 96Gi in total and could demand 384Gi together. At L, CPU requests cap the worker at 15 sessions, with 360Gi of combined limits. Other workloads reduce headroom. The kubelet evicts low-priority sessions above their requests ahead of higher-priority household pods that also exceed their requests. Sessions can still be evicted when browser swarms peak together. Soft anti-affinity for pods above M's limit could spread them when space permits and would never leave a pod Pending on its own. An explicit larger request could reserve room for known sustained use and make that pod wait if it cannot fit. Keeping D-21 as it stands preserves L pod placement and the template revision.

Start OP1480 with warning rules and unit fixtures against existing Prometheus series. For each session agent container, warn when `container_memory_working_set_bytes` divided by the configured memory limit from `kube_pod_container_resource_limits` exceeds the threshold. During an in-place resize, the configured limit can lead the limit the kubelet enforces. Prefer an enacted limit series when the installed scrape has been qualified for that case. Check current Pod UID, container, node and sample age at the join. For HOME use the mounted owned claim and `kubelet_volume_stats_*` available/capacity bytes and free/total inodes. Reuse the deployed `KubePersistentVolumeFillingUp` and `KubePersistentVolumeInodesFillingUp` coverage where it already warns on Session HOME. Check selectors, prediction windows, thresholds and severity before adding a rule for a gap. This slice needs only a rules change. [Kube-state-metrics pod metrics](https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/pod-metrics.md) · [Upstream volume rules](https://github.com/prometheus-operator/kube-prometheus/blob/main/manifests/kubernetesControlPlane-prometheusRule.yaml)

Use the same working-set measure in the resource views. Extend agentd's existing cgroup sampler to report `memory.current` less `inactive_file`, floored at zero, alongside `memory.max`. Preserve the Codex host pool signal. Store memory and the already reported HOME byte and inode `statfs` samples under `status.agent` for CLI and portal. `codex_stop_ack_policy_test.go` requires a policy comparison for every top-level status field, and that policy compares `status.agent` as a whole. Bind samples to the authenticated Pod UID and running container start, validate finite ranges and timestamps, and guard concurrent updates. Missing, stale or invalid measurements are Unknown.

Per OP1547 note 15235 (2026-12-29), use the existing one-minute allowance for clock skew. Clamp a sample ahead of the receiving operator's clock within that allowance to its receipt time. Apply the same allowance when another replica reads it. Use samples from after the container's start second, since Kubernetes records that start at whole-second precision.

Per OP1547 note 15222 (2026-12-29), the read-only views use the current fresh sample. Mark memory at 85% or higher. Mark HOME below 15% available bytes or 10% available inodes, and mark it critical below 3% bytes or 2% inodes. Bind the evidence to the current executor and, for HOME, its claim. The mark clears when the current reading recovers or expires after three minutes. Deployed warning rules follow their own intervals and thresholds. Keeping the session alive through a runaway child belongs to OP1482. [DESIGN-076](https://github.com/thaynes43/dev-env/pull/1345)

Meatball and the session owner read active rules in Prometheus/Grafana. The rule annotation names the Session and gives `agent-run show NAME -o text` to verify the live limit and see the action when the resource view is installed. Warnings also appear in CLI and portal resource views. The rules and views are read-only. Any later push notification requires an explicit routing decision.

Render commands with the real Session name and an admissible target. For memory, double the greater of the enacted and intended limits, capped at the enabled maximum. For low HOME bytes, double the current claim request, capped at its maximum. For example, an 8Gi memory limit and 20Gi claim with sufficient ceilings yield:

```sh
agent-run suspend example-session
agent-run show example-session -o text
agent-run resize example-session --memory 16Gi
agent-run resize example-session --home 40Gi
agent-run resume example-session
```

Show only the relevant resize line, tell the operator to wait for confirmed suspension before resize, and wait for any pending PVC write before resume. When growth is unavailable, print the reason and a command for inspection. Use `agent-run show NAME --resources` for memory and `df -h "$HOME"` or `df -i "$HOME"` from inside the session for HOME bytes or inodes. Inode shortage calls for identifying and reducing file count. Confirm filesystem behavior before recommending growth for inode pressure.

A task's memory limit is fixed for its current run. For a task that can use a higher limit, show a capped `--memory` value for a new task. For a fixed launch or preservation contract, use the same refusal as the resize operation and give the inspection command.

## 6. Install and rollback

Tom must approve OP1481 before its first step. Record the running-session roster, Pod UID, agent image and restart count before and after each step. A changed pre-existing running executor stops the rollout. Keep the installed automatic drain hold matched to each selected image. Remote sessions also keep their existing drain exclusion. Prove capacity-only template changes leave the desired revision unchanged.

1. Apply the additive generated CRD copy through GitOps. Verify persisted fields survive validation on fixtures. Keep ceilings absent.
2. Roll all operator replicas to the supporting image before adding the `resourceCeilings` key. Verify the legacy render and wire shapes, the installed CREATE-only Kyverno ceiling and the PVC dry-run fence. Keep bounded mutation disabled until all writers support it.
3. Publish the matching client/agent image through the held new-sessions-only rollout. Qualify the read-only portal and warning rules. Existing pods keep their image and may have Unknown telemetry.
4. Enable approved ceilings after the disk checks. On one disposable Session, verify disabled-choice refusals, a memory-heavy and CPU-light create, suspension, and grow-only compute and HOME changes. After resume and again after one more pod replacement, record the new Pod UID, the agent container's CPU and memory requests and limits from `status.containerStatuses[].resources`, and the cgroup `memory.max`. Compare with requested values and confirm the same Session UID, HOME claim UID and conversation in both pods. Record the scheduler reason if Pending and verify the mounted filesystem. Prove warnings with synthetic readings and a bounded disposable sample below its limit. Stop at a refusal or unexpected executor change.

An older operator strictly rejects the whole templates file when `resourceCeilings` is present, even empty. Any rollback to that operator stops new sessions and resumes while the block exists. Running pods stay up. For rollback, remove the keys inside `resourceCeilings`, keep the empty block as a fence while any Session carries `spec.resources` or `spec.resourceResize`, and keep the expanded CRD. Use a supporting operator to resolve pending HOME writes and retain service. Remove the block only after an inventory finds neither field on any Session. DESIGN-074's rollback checks still apply to its own records. Prove on the disposable Session that accepted resources and the grown HOME survive a resume with empty ceilings under the supporting build.

## 7. Build order and decisions

Land this design after cross-family review before implementation. Treat the OP1474 contract as an input to OP1478. Land OP1474 and OP1478 before OP1479. OP1474 ships with HOME growth off. It can be installed before OP1479 for S, M and L changes, and OP1479 turns HOME growth on by connecting `resourceCeilings.home`. OP1480 can build alerts against existing metrics before its telemetry and display work. Integrate its requested-resource projection against the OP1478 resolver and test it against OP1479 before installation. OP1481 waits for signed images, green main CI and Tom's approval.

| Story | Files and evidence |
|---|---|
| [OP1478](https://work.haynesnetwork.com/work_packages/1478) | `internal/templates/templates.go`, `api/v1alpha1/agentsession_types.go`, generated CRD and deepcopy, `internal/apiserver/{apiv1,validate.go,sessions.go}`, `internal/controller/{pod.go,volume.go}`, and create/preflight in `internal/agentrun`. Test refusal of `spec.resources` addition, value change and removal on update, including an older whole-object writer. Test cap boundaries, create retries, legacy bytes and hashes, hold, resume, replacement and restore. |
| [OP1479](https://work.haynesnetwork.com/work_packages/1479) | DESIGN-074 resize handler, `internal/apiserver/lifecycle.go`, shared resolver, `internal/controller/reconciler.go`, schema and `internal/agentrun` resize. Test first raise and later increase, refusal at create or outside the suspended window, lower and removed fields, whole-record removal by an old writer, claim UID mismatch, conflicts with resume and other requests, idempotent retries, dry-run refusal and the same claim through expansion. |
| [OP1480](https://work.haynesnetwork.com/work_packages/1480) | First, a future haynes-ops rules PR with metric-join, stale-series and recovery fixtures and a check for duplicate HOME warnings. Then `internal/agentd/{codex_host_memory.go,home_headroom.go,protocol}`, `internal/apiserver/{heartbeat.go,fleet_resources.go}`, `status.agent` schema, `internal/agentrun/sessions.go` and `web/portal/session`. Test drift during in-place resize, sample expiry and replacement, command bounds and frozen wire fixtures for old clients. |
| [OP1481](https://work.haynesnetwork.com/work_packages/1481) | Future haynes-ops CRD, operator, templates and portal deployment manifests. Record the approved settings, before/after evidence, disposable proof, rollback result and signed digests. Record source, tested, installed and accepted separately. |

An ordinary Codex host created with more memory can be offered to another eligible caller. `codexhost.go` builds candidates from the Session list, and `select.go` filters by profile, repository, readiness, lease and observed headroom without a creator check. A raise can therefore increase shared host headroom within the existing rules. It buys no thread-specific reservation. Test reuse by a different eligible caller and preserve the existing host and thread authorization.

| Open decision or gate | Owner |
|---|---|
| Verify exact authorization for trusted callers or directly managed objects outside the ordinary create and lifecycle routes. Keep those paths outside the feature where current checks do not cover them. Qualify CEL, storage admission, controller races and old writer behavior before enabling. | Implementation agents |
| Identify who already has authorized read access to the backing Ceph pool. Obtain the headroom evidence in §3 before setting a HOME maximum. Verify worker disk reserve and confirm disposable evidence within delegated acceptance. | Meatball (OP1481) |
| Verify whether deployed `KubePersistentVolumeFillingUp` applies to Session HOME PVCs in `dev-agents`, and verify the inode rule too. Record the relevant selectors and volume series before deciding whether to add coverage. | OP1480 implementation owner, with Meatball coordinating |
| Approve the first install and its ceilings. Decide separately whether a protected active session may ever be moved to durable sizing. Any future increase above 8 CPU or 24Gi requires a separate policy decision. | Tom |
