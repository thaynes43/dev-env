# DESIGN-080 Retained hold pods

Draft for review, 2026-12-28. OP222 under epic 99. The proposals need independent review and Tom's approval before any build or use on retained HOME. The archive hold also applies to the OP683 recovery plan.

## 1. What `NoCloneProof` proves

A version 1 proof describes the declared repository. Agentd found zero entries, including hidden entries, under `~/repos` and `~/work`. It read a versioned bootstrap record in a recognized incomplete state. A listed repository must have a recognized state other than `Ready`. An unlisted repository needs a recognized catalog failure reason. A missing root counts as empty. An unreadable root or record leaves the proof unavailable.

The controller also needs a stop report with no agent still running. The rescue must carry no discovered clones, bundle or empty-volume claim. A valid proof supports the diagnosis `BootstrapInterrupted`. The record stays `Failed`, `RescueFailed` stays True, and the reap keeps HOME. Agentd 2.45.0 sends no `noClone`. Empty `repos` and `CleanAndPushed: true` alone produce `NotProven`.

This is evidence about the scanned roots and the recorded bootstrap. Git elsewhere on HOME, ignored files, transcripts and other HOME-only data stay unproved. The proof carries counts and codes. It gives no inventory of those files and no evidence that any of them are safe off the volume.

[Agentd producer](../../../../internal/agentd/rescue_bootstrap.go) · [Proof format](../../../../internal/agentd/protocol/rescue_bootstrap.go) · [Verdict check](../../../../internal/controller/rescue_bootstrap.go) · [DESIGN-001, D-55](001-dev-env-v2.md)

## 2. Getting a current agentd on the exact HOME

A D-55 hold pod runs `agentd hold` with the image from its creation. It starts no agent. A new templates image or operator rollout leaves a Running hold on its old image. A terminal hold can be replaced through the existing controller path. The API refuses resume once reap is pending, as it is for OP222.

All replacement options need the archive hold in section 3 before attempting a rescue that may succeed. Use fresh reads to bind the Session, its generation, the old pod and the owned, Bound HOME claim and PV. Check the claim UID again before starting the new pod, after it starts and after rescue. Keep the same claim and backing volume. Never provision an empty substitute. Serialize against rescue, resume, archive and any other HOME operation. RWO permits two pods on the same node to mount the claim. Wait for confirmed termination and unmount of the old consumer, no other consumers and safe attachment before creating a replacement. A disappeared pod object alone cannot prove a lost node stopped its writer. An unknown identity, termination or attachment keeps HOME and pauses the swap.

### A. Replace the D-55 hold through the controller

Require a Running, owned hold, a current failed rescue in that pod with a recognized permanent reason for which the target build can help, no rescue in flight, and an approved newer templates image pinned by digest. A different image string alone cannot establish a newer compatible build. The replacement can run automatically on eligible sessions or require a one-use request for one Session, old pod, claim and target digest. Prefer the explicit request. Automatic replacement would affect other holds after a templates update and need additional fleet and concurrency controls.

Persist the request and its phase before deleting the old pod with a UID precondition. Keep the failure visible during the gap. Once the old pod is confirmed gone, create the usual `agentd hold` from the approved digest on the same claim. Match the new pod and its image before allowing its first rescue. Keep the replacement fence across restarts and through that report. Missing templates, a changed digest, a failed start or a conflicting lifecycle action leaves the original claim held. Consume the request once. A restart or retry may finish its recorded step only for the same identities.

The private HOME expiry controller already replaces a stale hold after a source-change refusal. It removes the owned hold, creates another from current templates and keeps the refusal until a fresh export answers. That is a precedent for ordering and for retaining the refusal. It belongs to a different controller path. DESIGN-061's terminal task cleanup also gets fresh holds, under its own policy.

`DevEnvRescueFailed` continues firing across the swap. On OP222 a compatible report can change the recorded reason and message from missing-clone `NotProven` to `BootstrapInterrupted`, with HOME retained. The alert's session grouping, routing and repeat frequency stay the same. For a different Session, a genuinely successful rescue clears the failure through normal alert evaluation while the archive hold protects HOME. Test permanent versus transient failure, the current pod and generation, a digest change, exact claim identity, competing operations, restart during the gap, failed scheduling and the condition and alert series across replacement.

### B. Run a one-shot rescue pod

Use the same identity, image and ordering checks as A. After the old hold has safely gone, start a short-lived pod with the rescue-only mounts and permissions of a hold. Give it a single attempt ID and bind its report to the attempt, new pod UID, Session generation and original claim. Fence the normal hold creator until the one-shot pod is gone. On a timeout, uncertain completion or a bad report, retain the claim and keep the failure. Restore ordinary hold handling only after the one-shot pod is confirmed gone. This adds a second pod and report path to maintain.

`DevEnvRescueFailed` keeps firing during the attempt. It can show the same new reason and message as A. The repeat frequency follows the same route, including if the attempt fails to start. A genuine success resolves through normal alert evaluation with HOME still held. Test overlap with the normal hold builder, timeout and restart, stale or replayed reports, refused claims, and the same RWO, lifecycle and alert cases as A.

### C. Keep the current hold

Leave the Running hold and claim together. The current guard blocks removal while proof fails. A natural terminal hold can be replaced through D-55 using the same HOME. Retain the requirement for an effective archive hold before enabling any rescue that may succeed on these volumes. Missing compatible evidence keeps the current failure. OP222 has no resume route.

While the old pod remains, `DevEnvRescueFailed` continues firing with the current `NotProven` message and the same repeat frequency. Under current behavior, natural replacement can change the diagnostic once the new hold runs. Test that changing templates leaves a Running hold in place, a terminal hold is replaced in order, and an older report leaves the condition and removal block in place.

**Recommendation for review.** Choose A with an explicit request. It uses the ordinary hold path and limits a change to one approved HOME. Tom must approve this choice before any build. Until then, keep C. The failure condition and Prometheus session grouping continue across a change of reason. `agent-run show` supplies the current diagnostic. Alertmanager determines repeat delivery.

[Hold builder](../../../../internal/controller/pod.go) · [Hold and archive guards](../../../../internal/controller/guard.go) · [Private expiry](../../../../internal/controller/private_expiry.go) · [Lifecycle API](../../../../internal/apiserver/lifecycle.go) · [DESIGN-001, D-55 and D-57](001-dev-env-v2.md) · [DESIGN-061](061-task-session-cleanup.md)

## 3. Hold HOME before rescue can succeed

OP683 is already past its ordinary archive deadline. OP222 is already reaping. A hold must be acknowledged on each exact claim before a compatible producer can return a successful rescue, including a producer reached by a resume and suspend. Rescue may finish and preserve work while the hold is active. The claim stays until Tom explicitly releases it.

| Existing control | What it does today | Who sets it and how it is shown |
| --- | --- | --- |
| `spec.lifecycle.archiveAfter` | Sets a positive duration from `status.suspendedAt`. It moves the suspended archive deadline. It expires, the reap path bypasses it, and it cannot undo a committed archive. | The caller supplies it on `POST /v1/sessions`. `agent-run show` prints timer overrides. The schema permits a later lifecycle edit, but there is no operator HTTP route to edit this timer on an existing Session. A direct edit would need Kubernetes `patch` or `update` on `agentsessions` in `dev-agents`. |
| Codex host `dev-env.haynesops.com/protected` and hands-off config | Exclude hosts from pool selection and capacity accounting. The archive and PVC guards do not consult them. | The annotation requires a Kubernetes writer. The hands-off list is operator config. Neither is a hold shown by the archive path. |
| `dev-env.haynesops.com/home-expiry: hold` | Holds DESIGN-025 private HOME expiry, including that path's volume deletion. The ordinary D-55 archive and reap guards do not consult it. `release-now` skips that expiry's grace only. | An authorized human with Kubernetes write access sets or removes it, under the owner admission rule. No operator HTTP route sets it. The private path shows `HomeExpiry: Held`. |
| `dev-env.haynesops.com/original-home-binding` | An existing sticky guard does block ordinary archive and reap-side PVC removal when present. It also restricts original-HOME startup. Its scoped verification excludes a deleting Session. | The supported operator write is a configured binding via `POST /v1/sessions/{name}/resume`, which refuses a reap. It shows as original-HOME refusal or `RemovalBlocked` when applicable. There is no independent hold/release route. This is a startup guard for an exact Codex HOME, with no supported release contract for the two cases here. |

Ordinary agent identities can read AgentSessions in `dev-agents`. They lack write access under the dev-env RBAC and admission rules. The operator ServiceAccount has namespaced AgentSession write access, including status. Existing suspend and resume routes change operating mode. The reap route is `DELETE /v1/sessions/{name}`. None of these routes can set or release an archive hold across both cases.

**Proposed typed hold.** Add one optional, versioned `status.archiveHold` record for an ordinary retained HOME. Bind it to Session UID and HOME claim UID, with a hold ID, actor, decision reference, timestamps and a `Held` or `Released` state. The narrow proposed `POST /v1/sessions/{name}/archive-hold` and `POST /v1/sessions/{name}/archive-hold/release` routes require Tom's authenticated owner authority for the named Session and exact claim, including while deletion is pending. The operator writes via `agentsessions/status` with a resource-version precondition. There is no new agent RBAC. An agent or client token is insufficient. Show `ArchiveHeld` separately from rescue in the Session status and `agent-run show`. Include the hold's reason and state, with no HOME contents. Status must confirm `Held` for the exact claim before maintenance can proceed.

Check the live hold before `archiveDue` can lead to archive, before `recordArchive` and on the reap path even when the timer is bypassed. The final volume guard must also check it before both PVC delete and finalizer release. Keep the Session finalizer while an active hold has missing or uncertain storage. A malformed, pruned, mismatched or unreadable record at any expected hold boundary blocks progress. Stage the schema and all guarding readers before accepting holds. Keep the guards active on rollback until all holds are explicitly resolved.

Use one compare-and-swap boundary on the Session to arbitrate hold acquisition against archive committing to remove HOME. Refuse acquisition if archive has already committed or the claim is terminating. Acquire the fence before recording archive or touching the claim. A simultaneous hold and delete decision cannot both win. Recheck the Session, hold and claim from the API server at the destructive boundary and on retries. Use UID and resource-version preconditions for the claim and confirm no pod can mount it after the delete decision. Preserve the hold through a rescue success, a resume, a new pod and a restart. A successful rescue may let a D-55 pod go under its usual guard. The archive hold still protects the claim.

Release only after a separate explicit Tom decision for the same hold ID and claim. Persist the actor, decision and exact accepted evidence with the release. For OP222 use section 4. For OP683 require the accepted Git rescue and a decision covering any HOME-only content before re-evaluating the ordinary archive timer. No timer, request expiry, rescue result or operator rollout releases the hold.

Test both archive and reap, an already due timer, a successful rescue with the hold active, stale reads, a concurrent acquisition and delete, restored state after a crash, a recreated claim, a replay or unauthorized release, and an API error between PVC deletion and finalizer release. `ArchiveHeld` never changes `RescueFailed`. The alert follows actual rescue outcomes, with its existing repeat frequency. A held HOME remains visible after a genuine success resolves the rescue alert.

[Lifecycle schema](../../../../api/v1alpha1/agentsession_types.go) · [Archive code](../../../../internal/controller/reconciler.go) · [PVC guard](../../../../internal/controller/guard.go) · [Original-HOME binding](../../../../internal/homeguard/binding.go) · [DESIGN-001, D-62 and RBAC](001-dev-env-v2.md) · [DESIGN-025, section 9](025-private-home-expiry.md#9-owner-overrides-hold-and-release-now)

## 4. OP222 disposition

> (1) may a volume that carries a valid `noClone` proof count as rescued, and
> so become archivable or deletable?

[DESIGN-001, question 1 under D-55](001-dev-env-v2.md)

A yes would need a separately approved disposition for this HOME. A clean clone list and an incomplete bootstrap establish only section 1. Require a live, current `NoCloneProof` from the compatible image on the exact stopped HOME. Bind the report to the Session UID, generation, rescue pod UID, original claim UID and PV identity. Check those identities before and after rescue, record the result before allowing a pod to leave, and reject any stale, superseded or contradictory proof. Check for Git elsewhere on the retained filesystem, including hidden paths and bare or nested repositories. Any Git the approved rescue cannot account for keeps HOME held.

For HOME-only work, propose an operator-only entry on the protected history shelf, scoped to this disposition. Use the DESIGN-025 plan, stream and read-back pattern. This requires a separate implementation and a storage/access review for an ordinary retained HOME. Inventory the stopped filesystem, including hidden and ignored files, without crossing mounts or following links. Preserve all in-scope work and history. Account for every skipped item under an approved, explicit policy. Unknown or unreadable entries, credentials, unsupported links or metadata, or any unaccounted work keep HOME held. Copy bounds for review are 2 GiB total, 100,000 files and 512 MiB per file, using DESIGN-025's smaller 16 MiB operator plan cap as well. Exceeding a cap refuses the attempt. No partial copy qualifies. Commit an immutable manifest and read back every copied file and its digest from the shelf. Verify the intended reader can restore the data from the sealed entry. For an empty preservation set, require the same inventory and a verified zero-payload receipt. Store contents and inventory only on the protected shelf and retain the entry under the owner-approved retention policy independent of the Session's deletion.

Persist a versioned disposition linked to the hold ID. Include the Session and HOME identities, proof and attempt identity, producer digest, coverage policy, preserved counts, shelf receipt and manifest digest. Keep the receipt and approval audit available after the Session is gone. At release require that evidence, the exact owner decision and an unchanged HOME with no writer. Recheck the receipt and archive contents at volume removal and again before lifting the claim finalizer. Check the fresh Session, hold release and claim identities, generation, no pod or other consumer, and no newer writer or superseding proof. A stale report, changed claim, missing archive, conflicting operation or uncertain check leaves the hold or finalizer in place. Let the existing reap finish through the controller when all checks pass. Keep a durable archive/removal receipt. The rescue failure resolves through normal evaluation only once the qualified disposition is accepted.

Test a disposable HOME with work and history outside the scanned roots. Verify a restore from the shelf. Exercise refused Git, unknown files, all copy bounds, an incomplete transfer, a changed digest, a replaced HOME and a superseding writer. Check that each refusal blocks release and keeps the claim and finalizer. Then exercise an accepted receipt through ordinary reap and confirm the hold release is consumed for that claim only.

Tom's options are to keep the volume as it is, to get the newer diagnosis and keep the volume, or to let the existing reap finish after the exact HOME and its saved work are verified. The first two preserve the retained slot. The third needs the separate release decision. This draft leaves all three open.

## 5. Retry pace

Deferred under OP950 #14711.

## 6. Retained Codex host slot

OP222 uses one of profile `full`'s two retained ordinary Codex host slots. The owned hold pod supplies `full` for a legacy Session without an explicit profile. `RetainedInProfile` counts the ordinary unarchived row during deletion, even if account resolution is incomplete. The row cannot be reused. A new diagnosis or a replacement hold leaves the slot charged. Archive or Session object removal frees it. For this pending reap, confirm safe claim removal and normal finalizer release before recording the slot as free. Keep the hold out of the pool's reserved, workbench, protected and hands-off exclusions.

[Capacity counter](../../../../internal/codexhostpool/select.go) · [Admission check](../../../../internal/apiserver/codexhost_capacity.go) · [DESIGN-070, G4](070-codex-host-capacity.md)

## 7. Order and owner decisions

1. The coordinator checks this draft and the synthetic tests. Record the source revision and test results. Obtain a review by an independent model family. Keep the PR draft. There is no build or rollout decision in that review.
2. Tom decides whether the explicit stale-hold replacement and typed archive hold may be built. The coordinator scopes the approved work. Prove refusals, restarts and preservation on disposable HOME before any installation decision. Record the built revisions and signed image digests separately from installation.
3. Tom approves any installation and each exact retained-HOME plan. Confirm `Held` on both claims before enabling a rescue that could succeed. The coordinator brings the two decisions below separately, when their safe plans and evidence are ready. A release is a separate recorded decision for the accepted evidence.
4. The coordinator records acceptance separately. For OP683 this means a verified Git rescue and original HOME still held. For OP222 record the bound proof and preservation receipt, the approved release if given, the archive/removal receipt, and finalizer and capacity results. Keep the hold when evidence or a decision is pending.

**A — OP683.** May we start the old Claude session once on its own storage, then stop it again so the fixed backup can save its work? Its storage stays held until you explicitly release it.

**B — OP222.** The Codex probe ran for 30 seconds. Once we prove it holds no unsaved Git work and safely copy any other work or history, may the existing reap finish removing its storage?
