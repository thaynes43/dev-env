# DESIGN-074 | Resize a suspended session

[OP1474](https://work.haynesnetwork.com/work_packages/1474) adds a grow-only
resize for a Session with its original HOME and no pod. Authority and scope
come from the coordinator's work order and [OP950 note 13713](https://work.haynesnetwork.com/work_packages/950/activity#activity-13713).
[ADR-036](../adrs/036-suspended-session-resize.md) records the storage contract.

## API and lifecycle

`POST /v1/sessions/{name}/resize` accepts exactly one of `size` (S, M or L)
and `home` (a positive Kubernetes storage quantity). Changing compute and
HOME uses two requests so each has its own result. An equal value is an
idempotent read of the accepted state. A lower value is refused. S may
advance directly to L. A request for a session with a pod receives “Suspend
the session before resizing it.” A suspended intent by itself is insufficient:
the operator must already report Suspended, there must be no pod at the
session name on a live read, and the owned HOME claim must exist. A reap,
archive, summoned session, fixed canary or sealed pilot, shared-workspace
session, or task-budget worker is outside this route. Owner,
identity, conversation, HOME, archive timers and lifecycle fields carry over.
The API also refuses an active Codex stop, private HOME stop or expiry, or a
current failed rescue with a notification record bound to its generation.

Human callers, trusted clients and workbench sessions may resize any session
that meets the route's lifecycle requirements. Ordinary sessions may resize
only their direct children. Coordinators may resize only their direct task
children, with S and M as the allowed presets and HOME changes refused.
Other callers receive a forbidden response. Read the target Session directly
once per resize. Check its parent from that snapshot, check for a live pod
and verify its ownership for coordinators, and compare-and-swap on the Session
resource version. A conflict asks for a fresh request. Keep the resume-side
host, task-budget, original-HOME and named/bounded admission restrictions.
Changing compute cannot reserve a launch slot. Resume makes its normal
independent decision before building a pod. Kubernetes scheduling still
decides whether nodes have room for the larger preset, with the normal Pending
reason if scheduling cannot place it.

There are no new caller classes, grants, Roles or admission policies. The CRD
cannot distinguish existing trusted Kubernetes resource writers by identity.
The existing Session writer boundary is essential: using the session API
gives no Kubernetes permission to mutate the Session. A status subresource
patch ignores spec, and the original `spec.size` rule `self == oldSelf`
remains. Before install, verify the writer boundary against deployed
authorization.

## Compute and audit

Keep the creation value in `spec.size`. Write the previous preset, selected
preset, HOME claim UID, authenticated caller and UTC time together in
`spec.sizeResize`. Log successful changes with the Session UID and both
presets. The first proposal used status to preserve generation. The proposed
Codex acknowledgement policy compares every status field and its controller
test enforces that coverage. The spec fields avoid a security-policy change.
Kubernetes advances generation after a spec write. Entry requires no live
pod or active generation-bound preservation operation. Existing rescue
records still identify the pod and generation where each rescue ran.
The CRD permits the first record or an
advance only when both versions of the Session are Suspended, report no pod
and have no archive record. Each advance starts from the previous selected
preset or the creation preset. The record cannot be cleared. The controller
uses the override only for regular pod compute. A rescue hold still uses S.
The HOME claim keeps its name, UID, storage class and request across compute
resize. Both resize records bind the same claim UID. Resume and pod
construction check that claim before starting a resized session. Loss,
replacement or termination of that claim prevents the start.

## HOME

Use the current bound, owned claim and read its current requested storage.
This has the operator's existing PVC patch permission. A server dry-run
increase on that claim checks the same Kubernetes admission used for the
eventual change, including `PersistentVolumeClaimResize` and any applicable
quota. Rely on that enabled admission to require a class with
`allowVolumeExpansion: true`. This avoids adding a cluster-wide StorageClass
read. Surface the refusal reason. [Kubernetes PVC expansion](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#expanding-persistent-volumes-claims)

On a successful preflight, record the claim UID, previous and desired
request, caller, time and Pending state in `spec.homeResize` with an optimistic
lock. Pending keeps the Session in suspended intent. The session reconciler
processes the pending request before its normal pod, hold, archive or HOME
work. It confirms the current intent, pod absence and claim identity live,
then patches only the storage request with a claim resource version
precondition. It records Requested after the write, or Refused and a reason
after a definitive failure. Resume can proceed once the controller has
resolved the request. An ambiguous write is resolved by rereading the same
claim. A request that was overtaken by a larger request never lowers storage.
Kubernetes may expand the backing volume asynchronously and may require the
next regular mount to expand the filesystem.

The API and reconciler require a configured HOME maximum and each refuses
a request above it. HOME growth ships off by default. OP1479 enables it by
connecting `resourceCeilings.home`. Existing Kubernetes storage quotas and
policy still apply. A transient read failure leaves the request Pending for
retry.

## Client and review

`agent-run resize <name> --size L` and `agent-run resize <name> --home 40Gi`
have text and JSON output. The existing Session view's `size` value shows the
next compute preset. `show` can opt into resize details and reads a different
current preset from the live owned pod's size label, including a hold at S.
The portal's existing view of the lifecycle phase stays read-only. No default
Session or usage export response gains a key.

Before install, reviewers check these items in order.

1. Confirm the exact CEL rules fit the cost budget and verify main resource
   writer permissions, pod absence and the resize caller gate. Check that
   resize records cannot be supplied at creation or through status.
2. Confirm PVC patch admission rejects non-expandable storage classes and
   verify the default-off HOME setting and relevant namespace quotas.
3. Apply the generated CRD through the deployment repository before the new
   operator image. Publish the agent image to distribute the new client.
   An old client still reads the existing views. An old operator ignores the
   size override on any pod it next builds, so a rollback needs resolved
   HOME requests and an explicit check of which sessions require their raised
   preset before resuming them. The old operator can neither resume a session
   with a Pending HOME request nor resolve that request. Keep the new schema
   so it preserves records. With that schema, whole-object writes by an old
   operator, including raise and Codex remote control, are refused on a resized
   Session because the writes omit its resize records.
4. Compare the running-session baseline across rollout. In a separate approved
   acceptance, suspend and resize one test session, compare Session and HOME
   UIDs, resume it, and confirm the preset and same conversation.
