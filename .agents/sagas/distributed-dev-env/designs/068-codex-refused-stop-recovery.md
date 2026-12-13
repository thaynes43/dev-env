# DESIGN-068: Recover a named Codex host after a refused stop

- **Status, 2026-12-13:** Proposed. Slice A protocol, protected rescue and
  schema source are delivered. Installation and owner acceptance remain held.
- **Date:** 2026-11-18.
- **Tracking:** [OP877](https://work.haynesnetwork.com/work_packages/877), under
  epic #91 in the distributed dev-env saga. OP858 slice (d) waits for OP877 to
  close. This design does not close the build or installed-proof acceptance.
- **Decision:** [ADR-031](../adrs/031-codex-refused-stop-recovery.md), proposed.
- **Source pin:** dev-env main
  `ffb6af5ce118b243c5c6820c235f104f4159c08b`, fetched 2026-11-18. Every
  current-code link below uses this pin. The three historical releases and
  upstream runtime evidence have their own explicit pins. Proposed behavior is
  identified as such.
- **Owner:** coordinator `dev-env-fable-coordinator-1109` owns the story, review
  and install gates. Round-3 fix worker `dev-env-1118-194708` owns this docs branch.
  Reviewed head `70c673d7af86b75493b2f2a9900eed7868246d24` remains an ancestor;
  main `4f3ef3d9bf02ec9b9f4172b06345751d15389be2` is already its ancestor.
  The cited lifecycle files are unchanged between that main and the source pin.
  Another model family must review the final head before merge.

## 1. Problem and boundary

At the pin, a named host's stop publishes its HOME fence **before** quiescing.
Quiesce freezes the supervisor and leaves it frozen on failure. Agentd returns
an error without a rescue report when that stop fails.
([codex_remote_stop.go:190–239][agent-stop],
[codex_remote_processes.go:387–425][freeze], [rescue.go:49–66][agent-rescue])

The controller records no rescue on that error. A later resume selects ensure,
which keeps a present pod. Observation can report Running from kubelet readiness
and clear RemovalBlocked. The characterization test demonstrates those API
facts with a fake rescuer; it does not demonstrate frozen kernel processes.
([reconciler.go:712–728,852–867][reconcile],
[reconciler.go:1395–1402][ensure], [reconciler.go:1780–1801][conditions],
[reconciler.go:2005–2006][phase],
[codex_remote_stop_resume_test.go:18–80][m4-test])

Proposed rule: after the operator confirms a durable stop operation for a
qualifying pod, a resume queues service after that pod's stop, completed rescue
and removal. A positively verified ended pod instead follows section 5: remove
the ended pod, rescue in a hold on the original HOME, then complete recovery.
A resume cannot return the original pod to service. A completed operation permits
one replacement on the same original HOME. A refusal or missing evidence keeps
service pending. There is no deadline that changes failure to success.

This design covers the bounded status and protocol, compatibility, manual
recovery, phone wording, build slices and proofs. Slice A supplies the code and
generated CRD for its source boundary. Installation, live experiments, enrollment
and native thread selection are separate. DESIGN-067 section 14 points here.

Inputs: the private `op858/c1-m4-proposal.md` is a rejected starting proposal;
`slice-c1-recheck1-crossfamily.md` part D supplies nine objections answered in
section 9. Recheck 2 records M4 as still open. OP858 comments 8750 and 8765
establish the default-empty name gate and hold installation until OP877 closes
and the authorized disposable-host proof passes. These are coordinator rulings,
not new quotations or approvals from Tom.

## 2. Eligibility and old images

Today `--codex-remote-stop-hosts` names at most 16 exact host names in the session
namespace. Its zero value names none. Only construction writes the explicit
`AGENTD_CODEX_REMOTE_STOP_SESSION_UID` entry. Changing the list does not mutate
a running pod. Agentd reads the entry, requires its Session UID, and takes the
legacy path when the entry is absent or empty.
([remote_stop.go:13–48][names], [controller/codex_remote_stop.go:14–39][decision],
[agentd/codex_remote_stop.go:27–46][agent-decision])

Recovery naming is a **pod construction decision**. The operator requires one
literal agent-container `AGENTD_CODEX_REMOTE_STOP_SESSION_UID` entry equal to
the owning Session UID and the recovery bit in the explicit `AGENTD_SESSION`
document. Agentd receives the resolved environment and uses the operator-owned
document to distinguish recovery naming from the original c1 decision. A c1
pod built without that bit keeps its original stop path. An existing pod's
decision survives flag changes because the operator reads the built pod.
Construction reports an error if an eligible named pod's recovery document
does not fit the inline transport.

A task, local session, shared workspace or private-history lifecycle is outside
this operation. A missing/empty entry or a different nonempty Session UID is not
a named pod: send no bound request and preserve today's route. A matching capable
status binding with contradictory pod identity/env is instead a conflict: retain
the block, never fall back or stop the different target. Section 5.4 and J41
give its incident exit. A matching UID resolved from envFrom, valueFrom or
duplicate entries alone still uses the legacy route. The raw pod/config writer
boundary is unchanged.
([controller/codex_remote_stop.go:14–39][decision],
[agentd/codex_remote_stop.go:27–46][agent-decision])

For a named pod, verify the actual binary with section 2.1's version probe. Before
**any** stop request after a successful qualification, persist and confirm
`status.codexRemoteStopCapability`, bound to the exact pod and original HOME
(section 3.1). A recovery hold admitted by an active record has no legacy
fallback while its own version confirmation waits. Once capable, the pod stays
on this route for its lifetime,
including before its first stop and after flag removal. The operation then
requires uncached Session UID/generation, owned pod UID, original owned HOME
claim name/UID and node name/UID. Never acquire the original claim UID from a
later same-name replacement. An active operation is authoritative even if a
later capability probe fails or the current capability binding names its
recovery hold.

The private-history path stays separate; remote sessions are not newly latched
by that feature today.
([private_history.go:34–46][private-history])

### 2.1 Version capability before stop, never a destructive probe

At the pin, `/usr/local/bin/agentd version` and `--version` return one plain
build-identity line, without rescue or any capability field. Extra arguments
are rejected before settings or stop code. The formatter falls back to `dev`.
([cmd/agentd/main.go:217–223][version-command],
[version.go:34–71][version-format])

Source checks of the three running releases show the same route and formatter:

| Release / immutable commit | Plain answer shape; no capability member |
| --- | --- |
| 2.103.0 / `3cb7bc19c2e358ae86e42e18a838e3a9bd4bd227` | `agentd VERSION (commit COMMIT, GO, PLATFORM)` ([command][old103-command], [formatter][old103-format]) |
| 2.104.0 / `fc895515aa00c2e5b277458f72059827ed08fa89` | Same shape ([command][old104-command], [formatter][old104-format]) |
| 2.109.0 / `4576341cafd2b68eb436deb6598c5ffe6b4cb90a` | Same shape ([command][old109-command], [formatter][old109-format]) |

VERSION is the embedded stamp. Release publishing supplies the image stamp from
release metadata and the CLI stamp from the tag. CI exercises parser rejection
with synthetic lines in both `v2.x.y` and `2.x.y` spellings. The pinned source
inspection and those parser tests cover the output shape. Running the released
binaries, exercising their rescue output and testing the released controller's
decoder remain compatibility evidence to collect before installation.
([publish-agent.yml:162,254][version-stamps])

**Compatibility departure from a changed plain answer:** adding a field to that
line would break today's strict host selector, which rejects suffixes and extra
parenthetical fields. Heartbeat also uses the common plain formatter. Keep both
unchanged, including for old clients/operators.
([select.go:517–546][strict-version], [status.go:50–58][status-version])

Proposed opt-in version answer: `/usr/local/bin/agentd version --format=json`.
This is a format of the version command, not a stop or capability side effect.
The new agent prints exactly one bounded JSON object, for example:

```json
{"binary":"agentd","version":"dev","codexStopRecovery":1}
```

The three members are required; `binary` is exactly `agentd`, `version` is a
nonempty printable token of at most 64 bytes, and `codexStopRecovery` is an
integer, exactly 1. The compiled recovery implementation sets that member
independently of its release stamp, including `dev` and prereleases. An old
agent rejects `--format=json` under the cited extra-argument check. Its plain
text, even with a large/mis-stamped version number, never contains the required
object/member and cannot qualify. Reject duplicate keys, wrong types, unknown
protocol values, extra objects/trailing data, over-limit output and nonzero exec
status. Unknown additional JSON members may be ignored within the output bound.
Missing field or any parse/transport failure means **not capable** before a
binding, never a guessed capability from a semver or diagnostic string.

Keep one `minimumCodexStopRecoveryVersion` constant for the **installer**
(section 7.2), assigned by the later build to the first complete release. It is
not a per-stop veto of a truthful capability field: a capable development or
prerelease binary can still be stopped. The installer separately requires a
qualified released image before naming hosts. Neither assertion is independent
kernel attestation.

Exec through the existing route with a 15-second bound, 4 KiB stdout cap and no
logged raw output. Read pod UID, explicit decision, container imageID and restart
count uncached before and after; confirm the same target/image during the probe.
A changed target discards the result and is reread before any request. A template
revision, heartbeat, current template image or missing receipt proves no support.

There are two cases, distinguished **before** dispatch:

- **No capable binding or active recovery operation admits this pod:** a
  missing/invalid capability field, failed probe or old plain answer attempts
  today's rescue/stop semantics using the absolute command in section 2.2,
  after fresh same-target reads. Do not require a receipt, create an operation or
  block indefinitely on probe classification. An old binary runs its current stop;
  that includes c1's known M4 limit, not a repair of old code. A new recovery binary
  receiving this unbound command must refuse before any lock, fence, freeze or
  Git operation, returning no report. The suspend stays pending with that clean
  refusal; this supported fallback freezes nothing. A transient failure may
  qualify on retry; a persistently invalid answer stays visibly pending until
  the binary/probe fault is repaired. `dev` with the valid field qualifies now.
- **A capable binding already exists:** never downgrade. Confirm/reuse the
  operation before any stop-bearing dispatch. A failed version probe or request
  is the conservative case “the request may not have reached the agent”. Retain
  StopPending and the replacement cost in section 3; use the confirmed binding
  for original node identity if that Node is now unreadable. Resume cannot
  reuse the possibly stopped pod. Retry at the normal cadence. A correctly bound request,
  not today's unbound command, is the only possible stop for that pod.

No upgrade restarts a host to learn its version. Unnamed old pods need no probe.
Installation must not rely on an unqualified c1 pod: suspend by its existing
route and later resume onto a qualified image only when separately authorized.
This design cannot eliminate M4 in an old binary's legacy implementation.

**Round-1 coordinator clarification, 2026-11-18:** in reply to `op877f1-q1`, verified
parent session `dev-env-fable-coordinator-1109` confirmed this reading of R1:
naming is recorded at build in pod spec; actual capability is first verified and
persisted after the binary answers, before any stop. No build-time image-version
declaration is required. This is the coordinator's design ruling, not Tom's
approval. J21/J28/J29/J33/J34 cover the four clarified boundaries.
Round-2 S3 supersedes the version-only test with the explicit field above;
S2 adds a retained pullable digest. Neither is a build-time declaration in
place of probing the binary.

### 2.2 Executable and report trust

Today RescueCommand starts with bare `agentd`. Pod exec passes that argv directly
to Kubernetes, without resolving a trusted path or invoking a shell. The image
PATH begins `/home/dev/.local/bin:/usr/local/bin`, deliberately allowing a HOME
wrapper to shadow image tools. HOME is mounted writable; the container root is
read-only and disallows privilege escalation.
([rescue.go:30–37,103–108][exec-rescue], [podexec.go:65–86][exec-route],
[Dockerfile:502–518][image-path], [pod.go:528–534,631–635][root-security])

For runtime resolution, the upstream runc v1.3.3 exec initializer calls
`exec.LookPath` on argv[0] inside the container before exec. Thus a bare name
can resolve through that PATH to `$HOME/.local/bin/agentd`. This is source
evidence for that runtime path, not a check of the installed runtime revision
or a live exec in this task. The installer verifies the actual runtime/protected
paths; the design never depends on a bare-name resolver being safe.
([runc setns_init_linux.go:115–119,157][runtime-lookup])

A session process can today install that shim and return invented versions or
an entire fabricated rescue report to the bare RescueCommand. The proposed
receipt would be equally forgeable if dispatched that way. **Every operator
command for this feature**, including both version formats, legacy fallback,
bound rescue and recovery-hold startup, must name `/usr/local/bin/agentd` in
the read-only image. No shell, HOME wrapper or PATH lookup supplies the trusted
entry point. Validate that no volume/subpath shadows it. Owned root and native
control already use this absolute path.
([owned_root.go:41][owned-root], [owned_native_control.go:66][owned-control])

For hold startup retain the image's absolute
`/usr/local/bin/tini -- /usr/local/bin/agentd hold` entrypoint chain, not a new
direct-PID-1 agentd launch: c1 verifies precisely that supervisor shape.
([Dockerfile:529–535][image-entrypoint],
[codex_remote_processes.go:173–182][hold-supervisor])

After that rule a HOME `agentd` shim cannot answer the probe, fabricate its
receipt/report or redirect the fallback. Leave the generic RescueCommand for
unrelated lifecycles unchanged; its bare-name exposure predates this feature and
needs separate follow-up. Within this feature use an absolute legacy argv too.

The real receipt/report is constructed in agentd memory and encoded to stdout,
not read from a replaceable receipt file. Its HOME/runtime stop fence is
session-writable evidence checked by agentd, never an independently trusted
operator receipt. There is another replaceable producer today:
`$HOME/.local/bin/git` can shadow the bare `git` calls used to assemble rescue
data. The runner resolves commands before applying per-command environment;
changing only Cmd.Env PATH cannot fix that lookup.
([main.go:907–914][report-stdout], [codex_remote_stop.go:200–239][agent-stop],
[clone.go:189–202][rescue-git], [rescue.go:373,413,470][rescue-git-direct],
[runner.go:119–134][runner-lookup])

For this recovery rescue, bind every Git invocation, including direct rescue,
submodule and bundle calls, to `/usr/bin/git` in the image. **That does not
neutralise session-controlled Git configuration.** Global/system/repository
config, includes, attributes, hooks, filters, aliases, fsmonitor, credential,
SSH, editor and pager programs are another producer boundary. They can start
*after* c1's final no-writer inventory, inside rescue: `status` can invoke
fsmonitor, `add -A` clean filters, `update-ref` a reference-transaction hook,
and `fetch` credential/transport helpers. They can change the snapshot or lie
about preservation. This exposure predates this feature.
([rescue.go:321,468–476,515][git-rescue-config],
[clone.go:101–107,189–202][git-policy],
[codex_remote_processes.go:568–592][final-inventory])

**G-068-01 at the source pin.** This table records the producer paths and
requirements that preceded the Slice A Git policy below.

| Surface | Current code and required build closure |
| --- | --- |
| Environment | `gitEnv` sets only `GIT_TERMINAL_PROMPT=0`. ExecRunner otherwise inherits `os.Environ()` unless BaseEnv is supplied. `privateGitUnsetEnv` strips repository/index/object selectors plus `GIT_CONFIG`, `GIT_CONFIG_PARAMETERS`, `GIT_CONFIG_COUNT` only for privateProjectGit; it explicitly retains credential helpers. Direct rescue calls bypass even that helper. Require an explicit environment allowlist for recovery Git, with only the rescue-owned temporary `GIT_INDEX_FILE` when needed; exclude inherited `GIT_CONFIG_*`, `GIT_EXEC_PATH`, `GIT_SSH`, `GIT_SSH_COMMAND`, `GIT_ASKPASS`, `SSH_ASKPASS`, `GIT_EDITOR`, `GIT_SEQUENCE_EDITOR`, `GIT_PAGER`, `PAGER`, `EDITOR` and `VISUAL` except reviewed protected replacements. The complete allowlist is unresolved. |
| Hooks and fsmonitor | Existing `projectGitPolicyArgs` has `core.hooksPath=/dev/null` and `core.fsmonitor=false`, but ordinary remote `Settings.git` does not apply it; checkoutStaging disables hooks only for checkout. Apply and test those two overrides on every recovery Git call. |
| Global/system config | Proposed isolation is `GIT_CONFIG_GLOBAL=/dev/null` and `GIT_CONFIG_SYSTEM=/dev/null`; neither is set by these calls today. This does not suppress repository config or attributes. |
| Repository config and executable producers | No complete policy exists here for `include.path`, `includeIf.*.path`, `filter.*.clean/smudge/process/required`, `alias.*`, `credential.helper` and scoped helpers, `core.sshCommand`, `url.*.insteadOf/pushInsteadOf`, remote helpers, `core.editor`, `sequence.editor`, `core.pager` or `pager.*`. The build must reject or isolate untrusted values and attributes, supply any necessary protected credential/transport program, and prove ref coverage and snapshot fidelity. The exact per-call config and filter/attribute handling remain unresolved; silently dropping a required filter is not preservation proof. |

The current environment and partial policies are in
[clone.go:19–36,94–107,150–170,189–202][git-policy],
[projects.go:248–255][project-git-policy],
[runner.go:127–148][git-runner-env] and
[rescue.go:371–373,413,468–470][rescue-git-direct]. The proposed config isolation
uses Git's documented [config controls][git-config-doc] and
[environment controls][git-env-doc]; those docs do not establish a complete
rescue policy. Close G-068-01 with source and adversarial fixtures (J42) before
activation. No HOME script produces an accepted receipt. Raw exec, mutable
repository data and a false human exit assertion remain trust limits; this is
not independent kernel attestation.

#### Slice A recovery Git policy

A bound stop installs this policy after the final c1 inventory and fence check.
Every rescue Git call uses `/usr/bin/git`, including fetch, worktree and
submodule inspection, WIP, temporary-ref and bundle commands. Git inherits no
ambient environment. Its child PATH is `/usr/bin:/bin`, HOME and
XDG_CONFIG_HOME are the session HOME and its `.config` directory, and LC_ALL
is C. The allowlist fixes GIT_CONFIG_GLOBAL and GIT_CONFIG_SYSTEM to
`/dev/null`, GIT_ATTR_NOSYSTEM and GIT_NO_REPLACE_OBJECTS to 1, and
GIT_TERMINAL_PROMPT and GIT_OPTIONAL_LOCKS to 0. The commit author and committer
come from Settings. GIT_INDEX_FILE is supplied only for the rescue-owned
`rescue-index-*` under the session state directory.

Every invocation disables hooks and fsmonitor, clears askpass and resets the
credential helper. HTTPS transport is allowed. Every other transport is
disabled, as are redirects, recursive fetch and automatic maintenance.
The existing protected project sync helper reads the keeper projection only
for github.com. It runs with the fixed child PATH. The source fixtures use a
simulated fetch and exercise the real snapshot and bundle verifier.

The Git runner checks its repository and worktree metadata before operative
Git. It reads regular config files of at most 64 KiB through the protected
`git config --file --no-includes` parser. Linked worktree Git and common
directories must stay under the original HOME without symlink components.
Linked worktrees may sit outside HOME, including on ephemeral storage, when
both metadata directories are inside HOME. Operative Git receives the checked
Git directory and worktree explicitly to prevent discovery of an ancestor.
Initialized index submodules pass the same checks before recursive inspection.
Object alternate files and grafts cause refusal. Legacy `remotes/` and
`branches/` files in the common Git directory cause refusal before operative
Git. A missing or empty directory passes. An explicit fetch requires Git to
resolve `origin` to an HTTPS URL before it may run.

- Repository config allows the ordinary clone and checkout keys
  `core.repositoryformatversion`, `core.filemode`, `core.bare`,
  `core.logallrefupdates`, `core.ignorecase`, `core.precomposeunicode`,
  `core.autocrlf`, `core.eol` and `core.symlinks`. An explicit
  `core.worktree` must resolve to the same checked worktree.
- The allowed extensions are `extensions.worktreeconfig` and
  `extensions.objectformat`. Remote sections allow `url`, `fetch`,
  `promisor`, `partialclonefilter` and `tagopt`. Remote URLs require HTTPS
  without embedded credentials, a query or a fragment. Branch sections allow
  `remote`, `merge` and `rebase`. Submodule sections allow `path`, `url`
  and `active`. The submodule URL is used as data for inspection.
- Other local keys, including includes, filters, helpers, aliases,
  `remote.*.pushurl`, LFS keys and repo-local commit identities, cause
  refusal. A nondefault XDG_CONFIG_HOME causes refusal. The normal global
  config files are inspected only for includes or overrides that would change
  ignore rules, attributes or the saved file representation after isolation.
  The usual XDG ignore and attribute files still apply. An active filter
  attribute on a candidate file causes refusal before it can be staged.

A policy refusal blocks a successful rescue report. A completed stop can still
report a failed Git rescue under section 3.2. The original HOME stays available
under the existing failed-preservation rules. J42 covers the protected argv,
configuration refusals, initialized submodule inspection, and a verified
bundle containing the preserved snapshot. The source worktree and index keep
their original contents.

## 3. Cost of an undelivered stop and the durable contract

Check cache currency **before** creating an operation. Today cacheBehind causes
a requeue before rescue; the existing writer uses whole-status Update, and a
separate private-history helper already compares intended status with both the
write response and an uncached read.
([reconciler.go:845–851,1047–1058][cache],
[reconciler.go:805–815][status-update], [private_history.go:63–98][ack])

Proposed order for a newly qualified target: uncached eligibility reads;
optimistic status write; compare the intended record with the write response; uncached confirmation of the record and
all target bindings; then stop-bearing exec. Failure, conflict, pruning, missing
ACK or cache uncertainty sends no stop. Never acknowledge a pruned record by
comparing two already-pruned objects. A later reconcile reads the durable record
before doing anything else that could start or remove a pod.

There is a deliberate conservative cost. **After a confirmed record, even an
exec request that never reaches agentd commits this pod to replacement.** A lost
reply cannot establish that no signal ran. Retrying that operation finishes stop
and rescue even when the owner has asked to resume. A cache-behind requeue before
the write costs no replacement. A failure after the write costs the full stop,
rescue, removal and restart; any turn still running when the stop finally reaches
it is cut. The phone must say this before the owner treats resume as recovery.
No claim of agent-side entry is inferred from a controller timestamp.

### 3.1 Exact proposed status shape

Add optional operator-owned `status.codexRemoteStopCapability`, one bounded
current-pod binding, independent of whether a stop has begun:

| Member | Type and validation |
| --- | --- |
| `version` | Required integer enum 1 (recovery protocol). |
| `sessionUID`, `podUID`, `homeClaimUID` | Required strings, min 1, max 128; exact owning Session, current pod and original owned HOME. |
| `homeClaimName` | Required DNS subdomain string, min 1, max 253. |
| `nodeName` | Required DNS subdomain string, min 1, max 253; node at qualification. |
| `nodeUID` | Required string, min 1, max 128; exact node identity, not exit evidence. |
| `agentVersion` | Required printable version token, min 1, max 64; diagnostic stamp, including dev/prerelease. Capability comes from the explicit version-answer field, not this token. |
| `imageID` | Required string, min 1, max 512; observed container image identity. |
| `imageDigest` | Required pullable repository reference, min 1, max 512, ending `@sha256:` plus exactly 64 lowercase hex digits; exact agent image confirmed during the probe. No tag. |
| `containerRestartCount` | Required integer, minimum 0; observation when verified, never permission to forget capability after restart. |
| `verifiedAt` | Required date-time string, max 64; observation time, not exit evidence. |

Confirm this intended binding in both the write response and an uncached read,
with the same pod/HOME checks, before a stop. Once confirmed it is immutable for
that pod UID; a later restart/probe failure cannot erase/downgrade it. A matching
active stop independently preserves capability even if this current-pod slot
later binds a recovery hold. Replace the slot only for a newly owned current
pod, after exact previous-pod absence and completion of any active stop, or for
the one recovery hold explicitly admitted by the active record. Ordinary-hold
resume with no stop retains its D-55 removal exception. Keep the old slot until
replacement; never delete it to reclassify a still-existing pod. An invalid or
unknown-version capable binding blocks with a reason, not legacy fallback.

Capture the agent container's imageID and a pullable **manifest digest** for
that same running image during the before/after probe checks. Prefer the pod's
already digest-pinned image, checked against its runtime identity. If a tagged
pod or runtime-specific imageID cannot be unambiguously mapped to that pullable
digest, do not invent one by concatenating a repository and a config ID. Leave
qualification unconfirmed with a reason; the no-binding fallback stays safe
but cannot stop a capable binary (J48).
Registry/template claims alone are not capability. Once confirmed, imageDigest
is immutable for that pod, and any operation copies it as recoveryImageDigest.

Add optional `status.codexRemoteStop`. This is an operation record, not a
condition, rescue verdict or deletion permission by itself. The enclosing
AgentSession UID is checked on every read. Example values below are placeholders.
All object members are listed; there are no unbounded lists or maps.

| Member | Type and validation | Meaning |
| --- | --- | --- |
| `version` | required integer, enum `1` | Contract version. |
| `operationID` | required string, UUID syntax, max 36 | New random ID for each new stop, reused for its retries. |
| `sessionUID` | required string, min 1, max 128 | Immutable owning Session UID. |
| `podUID` | required string, min 1, max 128 | Original stop target; never rebound to a replacement. |
| `podRole` | required string enum `Executor`, `Hold` | Original target role. |
| `homeClaimName` | required DNS subdomain string, min 1, max 253 | Exact mounted original HOME claim. |
| `homeClaimUID` | required string, min 1, max 128 | Original owned PVC UID. |
| `nodeName` | required DNS subdomain string, min 1, max 253 | Original target's node name. |
| `nodeUID` | required string, min 1, max 128 | Original node identity, not evidence of writer exit. |
| `recoveryImageDigest` | required string, same bounds/pullable digest syntax as capability.imageDigest | Immutable copy of the original target's confirmed imageDigest, used for recovery holds; never today's template image. An incident replacement is only the pending owner question Q-068-03, not an ordinary transition. |
| `startedAt` | required date-time | Operation creation time, not a stop receipt. |
| `lastAttemptAt` | required date-time | Stored before dispatch; limits retries after restart. |
| `phase` | required enum `StopPending`, `RemovalCommitted`, `RecoveryRequired`, `RecoveryHold`, `Complete` | Steps defined below. |
| `receipt` | optional object with required `version` = 1, `operationID`, `sessionUID`, `podUID`; string bounds as above | Agent-reported stop completion for the current removal target. |
| `rescue` | optional object with required `podUID` (1..128), `generation` (int64, minimum 1), `stamp` (1..128), `result` (enum `Verified`, `CleanAndPushed`, `Failed`) | Reference to the completed `status.rescue`, not a copied generic success flag. |
| `removalCommittedAt` | optional date-time | Acknowledged decision to remove the receipt's pod, after its completed rescue. |
| `terminated` | optional object, exact shape below | Controller-confirmed kubelet termination evidence for the original pod; not a rescue. |
| `recoveryHoldTerminated` | optional object, same shape | Separate termination evidence for the current recovery hold. |
| `recoveryAck` | optional object, exact shape below | Authorized human assertion of the old writer's exit when machine evidence is unavailable. |
| `recoveryHoldRescueAttempted` | optional boolean; required for RecoveryHold, explicitly initialized false before hold Create | Durable writer-admission bit; set true before any hold rescue dispatch. Absence is unknown. |
| `recoveryHoldRemovalPending` | optional boolean, true if present | Ordinary removal decision for this exact and explicitly unadmitted recovery hold. A retained decision prevents writer admission for the same hold UID, including after a lost Delete reply. It proves neither exit nor rescue. |
| `recoveryHoldUID` | optional string, min 1, max 128 | Distinct current rescue hold; cannot equal original pod UID. |
| `recoveryHoldNodeName` | optional DNS subdomain string, min 1, max 253 | Current recovery hold's node name. |
| `recoveryHoldNodeUID` | optional string, min 1, max 128 | Current recovery hold's node UID. |
| `recoveryHoldAck` | optional object, same members and bounds as recoveryAck | Separate assertion for an unexpectedly lost recovery hold. |

`terminated` has required `version` (integer enum 1), `podUID`, `nodeUID`,
`podResourceVersion`, `nodeResourceVersion`, `leaseResourceVersion`
(strings, min 1, max 128), `leaseRenewedAt`,
`observedAt` (date-time strings, max 64), `nodeReady` and
`allContainersTerminated` (booleans, only true). Pod/node UIDs equal the original
binding. `recoveryHoldTerminated` uses the current recovery-hold binding instead.
No raw container list is retained. Section 5 defines the uncached checks that
must precede this controller assertion; the timestamp never proves exit.
Keep confirmed source termination evidence through Complete. Replace a current
hold's termination evidence only when section 5 permits replacing that hold.

`recoveryAck` has required `operationID`, `sessionUID`, `podUID`,
`homeClaimUID`, `nodeUID` (same bounds and equality to the containing record),
`at` (date-time), `actor` (string, 1..253), `evidenceRef` (string, 1..512),
and `writerExit` (boolean, only `true`). The reference names a private incident
record, never credential material, a transcript or a phone session link. An
actor string grants no authority. Kubernetes authorization and the incident's
recorded authority govern the write. The audit record identifies its caller.

For `recoveryHoldAck`, the pod/node UIDs equal recoveryHoldUID and
recoveryHoldNodeUID; operation/Session/HOME IDs still equal the record. Require
both recovery-hold node members before recoveryHoldRescueAttempted becomes true;
a newly created hold may not yet be scheduled. Retain the
original recoveryAck after a lost hold; it is not overwritten by recoveryHoldAck.

The controller owns the capability binding and all operation members except `recoveryAck` and `recoveryHoldAck`, which
the incident actor writes only under section 5 after the owner
and access decisions described there. No new custodian role is assumed. Heartbeat
input cannot write any of them. Preserve them through status observation and every status writer.
At the pin heartbeat uses a merge patch; this does not make other whole-status
writers safe with an unknown field.
([heartbeat.go:155–175][heartbeat], [agentsession_types.go:915–947][status-type])

Both removal checks live on AgentSession, where CEL can see the immutable
agent, mode and workspace fields. For each record, the checks apply only if
the previous status contained that record on a Codex remote Session without
a shared workspace. One rule requires status to remain present. The other
requires a present status to retain the record. The operation messages are
“Codex stop evidence cannot be removed” and “Codex stop evidence cannot be
erased with status”. The capability messages substitute “capability” for
“evidence”.

The rules protect Complete. The API server refuses a remove/null patch or an
older typed status Update that omits the key. A status patch which preserves
it can still succeed (section 7). An operator can clear a stray record on
another agent, a task, a local session or a shared workspace. A mutable
status value cannot unlock a protected Codex host's latch.

Validation must bound every string used by CEL. Within an active operation,
source identity members, recoveryImageDigest, role and startedAt are immutable;
lastAttemptAt cannot move backwards. Only section 5's confirmed
lost/ended/never-ran hold recovery may change the
current recovery-hold identity. Receipt operation/Session IDs equal the record. Its pod UID is either
the original pod or the bound recovery hold. Rescue and receipt pod UIDs agree.
RemovalCommitted requires receipt, rescue and removalCommittedAt in one write;
StopPending and RecoveryHold contain no receipt/rescue reference authorizing
removal. RecoveryRequired may stay in recovery or enter RecoveryHold.
RecoveryHold may stay, return to RecoveryRequired if evidence is lost, or
commit removal. RecoveryHold requires either matching source termination evidence or
recoveryAck. A recovery hold additionally requires a successful rescue before
RemovalCommitted, whatever the requested mode. An original ordinary hold keeps
the D-55 distinctions in section 5. Complete after the ended/lost-source route
requires the recovery hold's successful rescue and confirmed removal. Complete
requires the completed removal evidence. A new operation may replace a Complete
record only with the same Session and HOME
binding, a fresh operationID and a different currently owned pod UID. An invalid
or unknown-version record fences construction and deletion; it never means absent.
An independent operation starts with fresh recovery evidence. A capability
replacement keeps the same Session and HOME binding.
Every date-time string has MaxLength 64; role, phase and result enums also have
MaxLength (8, 16 and 14 respectively). All other strings, including nested
receipt, rescue, acknowledgement and termination evidence, have the bounds in
this section. There are no maps or lists; each nested object has only the listed
members. Test the root and status rules against the generated CRD in envtest,
including its API-server CEL cost budget. Tests must show legal transitions and
rejected contradictions. Do not use CEL alone to infer process exit.

**Clear the active stop by writing `phase: Complete`, not by deleting the JSON
key.** Keep this one bounded completed record as the HOME identity latch across
a delayed resume or operator restart. Complete asks for no pod removal. It lets
ensure build only on the recorded claim name/UID, never create/adopt a new HOME.
A later independent stop replaces it with a fresh operation on that same HOME.
Normal archive, if requested and otherwise allowed after completion, remains a
separate terminal path; an archived Session cannot resume. Do not let an active
operation reach archive, releaseIfEmpty or a finalizer release. This design does
not extend a suspended host's normal retention period after completion.
([reconciler.go:708–711,750–780][reconcile],
[guard.go:312–345][volume-guard])

### 3.2 Receipt and completed rescue

Extend the future `protocol.AgentStop` with optional `codexRemoteStop`, shaped
exactly as the status receipt above. The qualified stop request is:

```text
/usr/local/bin/agentd ctl rescue --stop-agent --codex-stop-operation OPERATION_UUID --expected-session-uid SESSION_UID --expected-pod-uid POD_UID
```

All three identity arguments come from the confirmed operation, not a new pod
read after a failed exec. OPERATION_UUID is operationID and SESSION_UID is
sessionUID. For the original executor or original hold, POD_UID is podUID. For
rescue in a confirmed recovery hold, POD_UID is recoveryHoldUID; its own agent
must match that target. Never send the original podUID to a recovery hold or
replace the immutable source podUID with the hold's UID.

Before acquiring a lifecycle lock, writing a fence or
signalling, the new agent validates their bounded syntax and compares both
expected UIDs with its actual Session document and Settings.PodUID. A mismatch
returns no report and performs no stop. This prevents a name-based exec that
lands in a replacement pod from freezing it before the controller notices the
UID change. A controller post-exec UID check alone would be too late. Keep that
existing check as well; section 2.2 specifies the absolute legacy fallback. The
qualified rescuer must receive the confirmed request binding explicitly.

A recovery-capable agent with its construction decision enabled refuses **any
stop-bearing rescue without all three valid binding arguments** before acquiring
a lock, publishing any fence, freezing/signalling or running Git. Return a fixed
bounded refusal and no report. This includes the legacy RescueCommand received
after a failed first version probe. This unbound fallback cannot freeze a pod
without a recorded operation from the supported operator sender.
An absent/different decision retains the legacy agent path and rejects a bound
request as ineligible before mutation.

The new agent accepts a bound request only for an enabled, identity-matched
remote stop. Emit the receipt only after c1's final inventory and fence recheck, then return
it in the rescue report. Retry uses the same operationID. An unrelated invocation
or a copied old receipt cannot satisfy it.

**Known limit (N5):** an in-pod process, or a caller with raw exec, knows the
Session/pod UIDs and can invoke a bound command with an invented operationID.
Agentd cannot ask the API whether that operation exists. It can freeze its own
pod without an operator record. This is self-inflicted denial of service, not
permission to remove it or start another writer. The next real operator stop
first records its own new operation and repeats stop/rescue in that same pod;
c1 intentionally permits a repeated same-pod stop after interruption. Suspend
(or repair then retry that stop) followed by completed rescue/removal and resume
recovers it. Do not thaw it, clear its fence or reuse the invented receipt.
([codex_remote_stop.go:190–194][agent-stop])

A receipt means **an agent implementing c1 reported a completed stop** over the
same exec channel as rescue. It is neither an independent kernel observation nor
an attestation against malicious raw exec. At the pin AgentStop contains no such
receipt; the rescue decoder tolerates unknown JSON keys. An old operator would
ignore a new receipt.
([protocol/rescue.go:131–143][stop-type],
[controller/rescue.go:207–223][decode],
[codex_remote_processes.go:568–592][final-inventory],
[codex_remote_stop.go:217–239][agent-stop])

Keep the full existing verdict, ref coverage, pod identity and HOME checks.
For a report eligible for removal, persist `status.rescue`, the validated receipt,
its reference, `phase: RemovalCommitted` and removalCommittedAt in **one**
optimistic status transaction, then compare the response and uncached read with
the intended whole decision. There is no durable StopPending-with-receipt middle
state. Before this write there is no removal decision; after it the whole
RemovalCommitted decision exists. If a hold's completed report is ineligible
because a successful rescue is required, store only `status.rescue` for its
failure/retry reason, leaving the operation pending with no receipt/reference
that could authorize deletion. A report for an older generation after a concurrent resume
is discarded and retried. No transport error, nil report, missing receipt,
contradictory report or failed status write authorizes delete.
([reconciler.go:1024–1044,1084–1105][record],
[controller/rescue.go:261–289,375–386][verdict])

A completed report with a **failed Git rescue** is distinct from stop refusal.
Preserve D-10 for an executor: that pod may go after its completed stop/rescue,
while HOME stays and RescueFailed blocks archive. Today an ordinary hold goes
on resume even without a successful rescue; while suspension still needs the
hold, a failed rescue retains it. Preserve that distinction after a recorded
ordinary-hold stop finishes. Only a recovery hold has an unconditional
successful-rescue gate, including on resume. The wait for a recorded stop is a
**new** block, not a retained D-55 resume requirement. The new receipt is
additionally required for a qualifying recorded stop. Do not silently require every Git rescue to be Verified in
the normal removal path. The stricter manual recovery path in section 5 requires
a successful hold rescue because it repairs missing original evidence.
([controller/rescue.go:520–536][rescue-predicates],
[guard.go:137–150,289–300][pod-guard])

## 4. Reconcile and the removal guard

Do **not** change `wantsPodGone(s)`. It remains the owner's suspend/reap intent.
At the pin it takes no pod; podRemovalAllowed, holdRemovalAllowed, recordRescue,
phase, idle and other paths consult it. Its broad call surface is why a Session
predicate must not acquire a pod-bound side effect.
([guard.go:75–151][pod-guard], [reconciler.go:1024–1032][record])

Add a separate proposed `codexStopTargetsPod(session, pod)` check. It requires
an active valid operation, exact Session/pod ownership and UID, HOME binding,
and the appropriate original or recovery-hold role. It does not read desired
mode as proof. `codexStopPending(session)` reports any active/invalid operation,
even if no matching pod exists. A mismatch blocks, never stops the different pod.

Insert reconciliation of an existing operation after uncached Session/pod/HOME
reads and before admission-drift early returns, rescue supersession, ensure,
drain, idle, archive or finalizer release. An active operation always owns this
lane, including when spec says Running. Also guard ensure, **hold creation**,
pod deletion, volume deletion and finalizer-release boundaries so another caller
cannot bypass it. Both startHoldPod callers (archive and transient retry) must
refuse ordinary hold creation for the **entire active operation**, even after
source exit and absence. Only the operation lane builds its annotated,
digest-pinned recovery hold. No retry/archive caller may substitute an ordinary
hold for it; those callers resume only after Complete.
([reconciler.go:988–1014][hold-create],
[reconciler.go:1227–1230][archive-hold],
[rescue_retry.go:193–214][retry-hold-create])
Existing private/shared lifecycle gates keep their precedence and may refuse;
this record grants them no exception. The current relevant branch order and
write-before-delete path are the insertion points, not a request to reorder all
lifecycles.
([reconciler.go:584–634,697–790,818–888][reconcile],
[guard.go:96–151,318–365][pod-guard])

For the operation's pod only, adapt removePod/needsRescue and recordRescue to
accept this separate removal cause. Keep current UID, ownership, original HOME,
report and generation checks when recording each attempt. Fresh reads must agree
at the decision; never edit spec to pretend the owner suspended again. No other
caller's `wantsPodGone` answer changes. Other podRemovalAllowed entry points are
revision drain (remote mode is excluded), shared-workspace removal (only shared
sessions), and terminal-task reclaim through deletePod (task/private-history
eligibility). The new branch requires this remote operation; it grants none of
those callers an exception. The later build inventories the full call surface.
([drain.go:62–72][drain-callers],
[workspace_lifecycle.go:316–322][shared-caller],
[terminal_task_reclaim.go:194–199][task-caller])

Confirm the single atomic rescue/RemovalCommitted write from section 3.2 with
the exact report reference and receipt, while that report's generation is
current. That is the durable removal decision. `podRemovalAllowed`
gets an explicit narrow branch for this target before the generic Running/hold
shortcuts. It validates the operation and its recorded decision. No generic
podEnded/podNeverStarted shortcut bypasses the operation. There is one separate
ended-pod branch: section 5's positively verified termination, durably recorded
before ordinary deletion, permits removing the ended original pod so a recovery
hold can rescue its HOME. That is not RemovalCommitted or Complete, and no
rescue is invented for the ended pod. `deletePod` remains the sole ordinary
deletion primitive with pod UID/resourceVersion preconditions and normal grace. It also rereads Session and HOME at this
boundary.
([guard.go:96–151,354–365][pod-guard])

A generation change **before** RemovalCommitted discards the old report. A resume
**after** that confirmed decision queues behind it; it cannot invalidate this
already completed stop or re-admit that pod. This is the new lifecycle rule, not
a general relaxation of rescueRanIn's generation check. Record the generation at
commit; never rewrite an old rescue's generation to manufacture current proof.
The operation-specific branch may finish the committed deletion using that
recorded generation. The legacy guard and all other rescue generations retain
their current meaning.
([rescue.go:520–536][rescue-predicates])

Wait for uncached disappearance, not deletionTimestamp. Require the committed
receipt/rescue, original Session, original HOME still present and no unexpected
same-name pod. A foreign pod at that name blocks with
`CodexStopBindingConflict`. Preserve a consistent committed removal and finish
it if the name clears. A committed record whose decision cannot be validated
blocks with `CodexStopBindingConflict` and has no automatic exit. If the
decision is valid but its matching rescue status is missing or inconsistent,
recovery is required after the name guard passes. Then confirm Complete by an
optimistic write and uncached reread when the committed rescue still matches.
Only a later reconcile may ensure service if desired mode is still Running,
with the retained HOME UID checked at construction. No second pod, no new claim,
no thaw, fence deletion, force delete or shortened grace. The last completed
record remains for the next resume, as section 3.1 specifies.

Store lastAttemptAt before every stop dispatch, including the first. The writer
that confirms that update may dispatch immediately; a reconstructed reconciler
waits until at least one minute after that value before retry. This carries the
current one-minute execution retry across restarts, without claiming that time
proves completion. Keep the existing slower transient Git retry rules where
applicable. Refusals refresh bounded conditions without a tight status-write loop.
When an uncached reread cannot confirm a successful write, the condition directs
the reader to check the AgentSession CRD copy. The reconciler backs off from
five seconds to five minutes for the pod UID and Session generation, including
on watch events. A new suspend generation gets its own qualification attempt.
An unresolved digest starts at one minute and uses the same cap for both the
version probe and unbound refusal.
([reconciler.go:95–96,852–860][retry])

A retry may meet an earlier ctl still executing after its reply was lost. Today
rescue has a ten-minute timeout but execution retries are one minute, and the
exclusive lifecycle lock refuses an overlapping stop as busy. Treat busy as a
safe retryable refusal with no report or delete; never unlock or kill the
previous ctl to advance. J30 tests this overlap with fake time.
([rescue.go:63–65][rescue-timeout],
[codex_remote_stop.go:145–160][busy-lock])

## 5. Ended pods, missing pods, manual recovery and holds

A pod NotFound, missing Node object, NotReady node or elapsed time is not writer
exit. If the source vanishes before a confirmed RemovalCommitted, retain the
binding in RecoveryRequired. A different same-name pod is a conflict, never an
inheritor of the old receipt. The controller creates no executor or recovery hold
until original-writer exit is established. Existing finalizers protect retention;
the operation must also fence archive while this uncertainty remains.
([guard.go:41–52,312–345][volume-guard])

### 5.1 A positively verified ended pod

Today's guard permits removal of a Failed or Succeeded pod without rescuing
inside it; needsRescue returns false and a D-55 hold can later rescue its volume.
The phase-only podEnded helper is weaker than the evidence required here.
([guard.go:128–150,278–300,334–341][pod-guard],
[reconciler.go:988–1014][hold-create],
[reconciler.go:1227–1230][archive-hold])

Proposed: for a still-present original pod in Failed or Succeeded, read the exact
pod and bound Node uncached. Require the original Session/HOME ownership and
UIDs, the original node UID passing **executorNodeLive**, and one current **terminated**
status with a nonzero FinishedAt for every admitted regular, init and ephemeral
container, matched by name with no missing, duplicate, running or waiting entry.
Reject ContainerStatusUnknown and missing status. Use executorNodeLive with
the uncached APIReader: the Node is not deleting, has exactly one Ready
condition and it is True; its non-deleting Lease in kube-node-lease has the
matching holder and Node owner UID, a RenewTime not in the future and at most
40 seconds old. Read the clock after the Lease as that helper does. Require
the returned Node UID to equal the operation's nodeUID. A missing, stale,
foreign, future or unreadable Lease is a failed liveness check, even if Ready
is True. Repeat the same check before recording `terminated` and RecoveryRequired
in one acknowledged status write. No elapsed interval, NotFound, phase alone or
request to shut down a node is termination evidence.
([workspace_stop.go:64–110][node-live])

The existing allContainersTerminated helper supplies strict named-container
checks and rejects per-container restart overrides/rules. It does not itself
check the pod's restart policy or terminal phase; its callers supply their own
lifecycle proof. Ordinary remote pods use Always. Reuse its strict container
checks with terminal phase and executorNodeLive in a new remote-ended
predicate; do not relax its existing callers. That combination is a proposed
proof, not something the helper alone establishes. The kubelet's report is
trusted within Kubernetes' normal status-writer boundary; RBAC alone is not a proof of its provenance.
([workspace_stop.go:123–202][terminated-check], [pod.go:583–595][pod-shape])

After confirming the termination record, revalidate the same live evidence at
the delete boundary, including a fresh executorNodeLive/Lease check. Remove only
that ended pod with ordinary grace and UID/resourceVersion preconditions.
A changed/unreadable status or failed node liveness before delete keeps it
present and explains the missing evidence. Persisted exit
evidence survives a lost Delete reply or later disappearance. After uncached
absence, enter RecoveryHold from that evidence without a human acknowledgement.
An unconsumed source acknowledgement leaves this strict evidence route
available and stays in the operation.
A successful rescue in a capable hold on the original HOME and its normal
removal are required before Complete. Thus the ended object can leave, but its
unrescued HOME cannot. This is the narrow ended-pod exception to the ordinary
stop-receipt-before-pod-delete rule; no live or uncertain writer gets it.

Apply the same positive-termination rule to an ended recovery hold, recording
recoveryHoldTerminated before removal. Its failed/incomplete rescue is not
success; only a replacement capable hold's successful rescue can complete the
operation. A missing admitted hold with no such evidence still needs its own ACK.

The Kubernetes **1.35** documentation confirms that failed pod objects remain
until a human/controller removes them, including PodGC; an ended object need not
disappear by itself. It also documents graceful shutdown terminating pods and
not restoring them if shutdown is cancelled. The node-shutdown page describes
the displayed status as Terminated; its exact API phase being **Failed** is
**Unknown from those docs** and is not assumed by this design. Both statements
were checked 2026-11-18, not tested in this task.
([Pod lifecycle, garbage collection][k8s-pod-gc],
[Node shutdown, graceful shutdown][k8s-shutdown])

For a node that stays NotReady, retain the present pod and explain why neither
phase nor absence proves exit. The documented out-of-service taint can trigger
forceful pod deletion and immediate detach; this design authorizes neither that
taint nor force deletion. J12 can reach J13 if an independently authorized
incident or Kubernetes removes the object; that event still needs bound human
exit evidence, not an inferred success. If the node never becomes Ready and the
object remains, the incident stays held. There is no automatic escape by time.
([Node shutdown, non-graceful shutdown][k8s-nongraceful])

Two incomplete-status cases need a human exit if no later strict observation
is possible: an ephemeral container added to an ended pod has no terminated
status, or eviction during re-run init leaves regular containers Waiting.
The strict helper rejects both shapes; no weaker phase-only exception is added.
They wait under J24/J39/J40. An authorized incident must verify the exact
containers cannot write, arrange ordinary source removal under that incident's
authority, and write the bound recoveryAck after absence (section 5.2), or
restore valid strict evidence for J23. A still-present unsafe/uncertain pod is
never removed by this recovery lane merely because a human asked it to move.
If neither evidence nor a safe incident action is available, it remains held.
([workspace_stop.go:148–200][terminated-check])

### 5.2 Missing evidence and the human acknowledgement

Normal manual repair of a still-runnable pod keeps the original pod: Tom or his
expressly authorized custodian resolves the signal/node fault. The controller retries the same stop,
gets its completed rescue, removes it and marks Complete. No human status edit
is needed and a second suspend is not required.

If the original pod has already gone without that evidence, the custodian must:

1. Keep the original Session and HOME. Verify their exact UIDs. Record evidence
   that the original container cannot run again or write HOME: for example the
   node's confirmed power fencing plus storage detach, or verified container
   termination on that node. API absence or an action request is insufficient.
2. Have **the one authenticated identity chosen under Q-068-01**, with
   verified status permission and the approved admission rule (section 7.1), write only
   recoveryAck using a resourceVersion precondition. It binds this operation, source pod, Session,
   HOME and node UIDs to the incident evidence. It does not set Complete or delete
   the field. An ordinary host thread, heartbeat or parent note is not authority to
   acknowledge its own stop; the later access review must prove enforcement. A cluster custodian who lacks status permission stops; this
   design grants neither credentials nor a new route.
3. The controller validates either the termination record of section 5.1 or
   the human acknowledgement, plus uncached absence, then enters RecoveryHold.
   Before Create it confirms recoveryHoldRescueAttempted=false. It creates a
   D-55 hold without agent credentials on the **same original HOME**, annotated
   with the
   operationID, then captures its UID and, once scheduled, node name/UID.
   **Build this recovery hold capable from the active record**, including its
   Session-UID decision and **recoveryImageDigest copied from the confirmed
   original capability**. Override the hold builder's current template image
   with that pullable digest, retaining the original HOME; the template of the
   moment cannot select the recovery binary. Never consult the
   current stop-name list to disable it. A lost
   Create ACK requires uncached discovery of the one owned, operation-bound
   hold; never adopt an executor or different HOME. It verifies/persists the
   hold's own explicit version-capability field and exact image digest, then
   confirms recoveryHoldRescueAttempted=true before any qualified rescue exec.
   A failed hold rescue retains the hold and active record. A mismatching/stale acknowledgement retains the block.
4. Require the hold's stop receipt and a successful Verified or CleanAndPushed
   rescue, recorded before its normal guarded removal. After that hold is gone,
   the controller confirms Complete. This is exactly how a manual recovery
   clears the active record; section 3.1 retains its HOME identity and evidence.
   An authorized status patch alone is not a completed rescue.

The acknowledgement is an explicit human assertion checked against bindings;
software cannot verify a power fence from its evidenceRef. Audit and the incident
record must identify who made it and what they observed. A false assertion is
outside this controller's trust boundary. No automatic fallback treats NotFound
as that assertion. Q-068-01 holds the first use of this manual path.

If that digest cannot be pulled, a hold may exist in Pending/ImagePullBackOff
but must admit no writer. Keep RecoveryHold with admission explicitly false
and the plain reason “Recovery is waiting: its saved recovery image cannot be
downloaded.” No rescue/receipt or Complete is fabricated (J35). The operation
lane may ordinarily remove this exact **never-ran** hold, with UID/RV
preconditions, then wait for image availability or a recorded incident repair.
Before deletion require uncached evidence that no regular, init or ephemeral
container has ever run: no container ID, running/terminated or last-termination
state, nonzero restart count or started bit; complete named Waiting statuses
for every scheduled container, or an unscheduled pod with no execution status.
This is stricter than today's generic podNeverStarted, which short-circuits
on no node and does not fully inventory ephemeral containers. Do not reuse
that shortcut as this new proof. Deletion still completes no rescue and starts
no executor. Ordinary retry creates only on the same retained digest after
the normal retry interval and a new availability indication. Q-068-03 covers
permanent loss; never spin or swap to the current template. Image restoration is external work, not new access here.
([guard.go:154–170][never-started])

A hold that starts must pass its own absolute-path JSON version probe before
the admission bit becomes true (J36). Exec/parse failure, an unmappable image ID
or unavailable node evidence keeps admission false. The controller retries the
same hold with section 4's five-second to five-minute backoff. Only a different
valid pullable digest triggers automatic ordinary removal for an image conflict.
A present hold with the bit **explicitly
false** may also be removed by the ordinary path even while running: only the
no-write hold entrypoint and read-only version probe were admitted, never rescue.
Confirm the false bit, exact operation/hold UID, HOME and unchanged admission
uncached at deletion; use UID/resourceVersion preconditions and normal grace.
Before Delete, persist `recoveryHoldRemovalPending` in the same protected
operation as the false bit. The Session resourceVersion orders this write and
the false-to-true dispatch decision, and the schema prevents clearing it or
admitting rescue for the same hold or carrying the decision to a new hold UID.
Ordinary conditions display the reason.
The operator retains a removed, image-conflicting hold's binding and decision
pending reviewed repair under Q-068-03. No automatic retry starts a replacement
for that recorded conflict. Removal completes
nothing and starts no executor. True/absent/unknown admission does not qualify:
use successful rescue, positive termination (J31), or lost-writer evidence (J18).
The existing hold entrypoint starts and writes nothing
([cmd/agentd/main.go:331–347][hold-command]); this is the same supported-command
reasoning as the missing-hold pre-dispatch case below, not a new phase shortcut.

If the node or protected probe remains unavailable, an authorized incident
responder may arrange ordinary removal using the same exact binding and
explicit non-admission proof above. After uncached absence the controller may
retry on a replacement hold using the same digest and HOME. This exit grants
no new permission and leaves rescue pending.

If the digest is permanently unavailable or its binary can never pass the
probe, retrying it is not an exit. **Q-068-03 leaves an incident-specific
replacement digest to the owner.** Pending that decision, keep the image reason
and retained work visible. The proposed option would record old/new digests and
owner authority in the incident, pass section 7.2's installer check for the exact
replacement, and require its hold's own probe and successful rescue. Original
Session/source/HOME bindings and writer-exit evidence would remain unchanged;
there must be no admitted uncertain hold writer. The immutable field cannot be
patched today under this contract: an approved exception needs a separately
reviewed, audited schema repair/migration before it can be used. No automatic
swap to the current template is proposed. J35/J36 record both the ordinary
false-admission removal and this pending owner exit.
Automatic removal on a confirmed image conflict assumes one plain manifest
per published agent image, as `publish-agent.yml` pushes today. An OCI index
beside its platform manifest would count as a different image and take the
image repair path.

Holds need their own handling. Today a hold has `/usr/local/bin/agentd hold`, no agent credentials
or heartbeats; resume may remove it before a rescue. A named hold receives the
same environment decision, and c1 can freeze its actual hold supervisor. Empty
HOME uses a runtime fence to preserve the empty-volume proof.
([pod.go:303–315][hold], [guard.go:137–150][pod-guard],
[controller/codex_remote_stop.go:30–39][decision],
[codex_remote_processes.go:173–227][hold-supervisor],
[codex_remote_stop.go:195–217,233–237][agent-stop])

Proposed: an ordinary hold with **no recorded stop** keeps today's D-55 resume
shortcut, even if its host was named at construction. Do not create a stop
operation solely to remove that untouched hold on resume. A normal hold rescue
that will send stop must first confirm its operation. A resume racing that
confirmed record treats the stop as possibly dispatched, even before a receipt:
it cannot prove nothing ran. Finish the recorded stop and completed report;
then ordinary D-55 permits removal on resume even if the Git rescue failed,
retaining HOME and RescueFailed. If still suspending, D-55 requires a successful
rescue before ordinary hold removal. **Only a recovery hold** built to finish an
existing recorded stop must successfully rescue regardless of desired mode.
This adds a wait for a recorded stop, not a success requirement for every resume.
Unnamed/unsupported ordinary holds retain today's behavior. A recovery hold is a distinct
target within the original operation; it never overwrites the original pod UID.
Once a **recovery** hold rescue may have been dispatched, its disappearance before a
committed rescue returns to RecoveryRequired, with a new recoveryHoldAck
required for that hold before another hold. Do not reuse the source acknowledgement to assert the missing hold stopped. The second
acknowledgement binds the lost recoveryHoldUID and recoveryHoldNodeUID, while
retaining the source recoveryAck. Only a matching fresh hold acknowledgement and
confirmed absence permit replacing that hold's binding. Section 5.1's matching
positive termination evidence is the machine-verified alternative to that ACK.
Persist and confirm the new hold binding, and clear the consumed recoveryHoldAck, before its rescue.
No active source/hold binding is rewritten merely because a pod name is free.
Status retains one source and one current hold, not an unbounded incident ledger.
A lost replacement hold needs its own new acknowledgement under the same rule.

There is one narrower pre-dispatch case. If the stored admission bit is explicitly
false, no hold rescue could have run: its only supported command, `/usr/local/bin/agentd hold`,
writes nothing. An uncached missing hold after a lost Create ACK may therefore
be replaced without asserting that its process exited. No writer was admitted,
no executor starts, and the original source exit evidence still applies. An
absent bit is not false. Before the bit becomes true, confirm hold UID, node UID,
HOME and operation annotation durably. A restart after true but before exec has
the same conservative recovery cost as any uncertain dispatch. Bind a replacement
hold and reset the bit only after these rules permit it. The same explicit-false
admission proof permits ordinary removal of a present hold, running or never
started, under the checks above. A true/unknown bit
requires the stronger rescue/exit path. Neither false-admission removal nor
section 5.1's ended-hold removal completes the operation.
([cmd/agentd/main.go:331–347][hold-command])

### 5.3 Visible unresolved retention

RecoveryRequired protects the original HOME while writer/preservation evidence
is missing; it does not create a hidden indefinite retention class. Under
accepted [ADR-018](../adrs/018-two-tier-home-retention.md), unresolved
work reaches the visible owner decision batch at 168 hours using its applicable
recorded completion/terminal clock. If no such clock exists, show a named
missing-clock exception rather than inventing one from operation or PVC age.
Show this recovery record, missing evidence, retained HOME and next safe action
in that batch/exception. The batch is an owner decision, not permission to delete,
complete the stop or bypass rescue. Delivery of that visibility is a later build
requirement, not an installed collector claimed here.

### 5.4 Contradictory capability binding

If a stored capable binding conflicts with the same pod's explicit decision,
UIDs, HOME or image digest, block all automatic dispatch/creation/removal (J41).
Never erase or silently rewrite the immutable per-pod capability to get legacy
behavior. An incident first distinguishes a changed target from corrupt status
using uncached pod/HOME/Node identities, the protected binary and audit history.
If an existing operation is independently valid, finish that exact operation
only after its bindings are proved; it is never rebound to the conflicting pod.
Otherwise exit requires an owner-authorized, separately reviewed correction
of the corrupt capability with exact old/new values and UID/RV preconditions,
under the operator's exclusive-writer policy, followed by fresh qualification.
If the immutable-field validation forbids that correction, the exit requires
an owner-approved schema migration with a bounded repair window and audit,
then restoration of the invariant; an ordinary status patch cannot bypass CEL.
This exceptional repair/migration is outside ordinary reconcile and this docs
order. If the original writer is lost, preserve its original binding and use
section 5's exit evidence and recovery rescue as well. Correction alone neither
proves exit nor completes a stop. Unverifiable identity stays held for incident
resolution; there is no timeout or field-deletion escape.

### 5.5 Capable binary with no recordable image digest

A valid capability answer without an unambiguous pullable digest cannot confirm
section 3.1's binding (J48). R1 does **not** allow a successful legacy stop here:
section 3.2 requires this capable agent to reject the unbound fallback before
fence/freeze/Git. Attempt that fallback once per normal retry and expose its
clean refusal plus the missing-digest reason; never claim the host suspended or
invent a digest. No stop operation or new freeze has been admitted.

The owner sees: “Stop is waiting. We cannot identify the recovery image for
this computer. Its files are kept. Tom must name who will repair its image
record before stopping can continue.” Show `CodexStopImageDigestUnresolved` in
the pending detail. Resume with no recorded stop can retain the untouched
instance; no active-stop rule is bypassed. A new capability answer alone does
not clear it.

The only writer of a newly confirmed `status.codexRemoteStopCapability` is the
recovery-aware operator, authenticated as
`system:serviceaccount:dev-env-system:dev-env-operator`. It reruns qualification
and records that binding only when the same actual image's pullable manifest is
proved. It neither accepts a human-supplied guessed digest nor patches the pod's
image. If restoring registry evidence or fixing the image resolver is needed,
**Q-068-04 holds the exact incident responder and repair target**: the owner must
name the identity, registry record or reviewed resolver code change, allowed
write and evidence before that repair. There is no assumed installer/custodian
role. If the original mapping cannot be restored, Q-068-04 also holds any
separate audited image migration, retaining original files and rescue gates.
This design grants no repair access, pod deletion or live image replacement.
Once evidence is repaired, the operator confirms the capability record and
ordinary bound stop proceeds. Until then the owner sees the missing evidence
and pending incident decision, rather than “can never be suspended”. Section
7.2 prevents installing such a named image.

## 6. What Tom sees on the phone

Session detail and `agent-run show` use this wording while a named host's stop
blocks service:

> Resume is waiting. This computer started stopping and cannot restart in the
> same running instance. We are finishing its stop and saving its work. Your
> saved files and history are kept.

On refusal append a bounded plain reason, for example:

> A process has not stopped. We will try again. Resuming again will keep waiting.

For lost evidence:

> Resume needs recovery. We cannot confirm the old computer stopped. Your saved
> files and history are kept. Tom must arrange confirmation that its processes
> are gone and its work is saved before a new computer starts.

While active, PodReady=False regardless of kubelet readiness. When desired mode
is Running and recovery blocks service, phase is Pending. When Suspended, retain
the Suspended phase and show the stop/recovery detail there; a hold still has the
HoldPod detail. Deletion keeps its requested intent with the pending work visible.
Do not claim one Pending phase for all requested modes.
Use `CodexStopPending`, `CodexStopRecoveryRequired` or `CodexStopRecoveryHold` for
the lifecycle step. `CodexStopBindingConflict` names a contradictory binding.
`CodexStopImageDigestUnresolved` names a missing pullable digest.
`CodexStopRecordNotPersisted` names an unconfirmed status transaction and
points to the AgentSession CRD copy. `CodexStopTargetReadUnavailable` names an
unavailable fresh Session, pod, HOME or node read. `CodexStopExitUnverified`
names the missing container termination or node/Lease evidence.
`CodexStopRecoveryHoldCreateFailed` reports a failure building, preparing or
creating the recovery hold. `CodexStopPodDeleteFailed` reports a failure removing
the recorded pod after rescue, verified termination or explicit non-admission. Both include a bounded
error message and retain the current operation and HOME for retry.
`CodexStopRecoveryHoldEnded` reports a terminal recovery hold while the
operation verifies exit or waits for removal. `CodexStopRecoveryImagePullFailed`
reports a saved image the kubelet cannot pull. `CodexStopRecoveryHoldProbeFailed`
reports a failed hold capability probe. `CodexStopRecoveryHoldImageRepair`
reports an image conflict that needs repair. `CodexStopRecoveryAcknowledged`
records the most recent human acknowledgement consumed by the operation.
`CodexStopAcknowledgementRefused` reports a bound acknowledgement that
recovery could not use, with a bounded explanation such as an actor mismatch
or a source pod still present.
RemovalBlocked=True explains the step and last refusal.
`status.pending` repeats the plain message. Suspended desired mode and deletion
still display their requested intent alongside this pending work. Complete
clears only the stop block; preserve any RescueFailed, admission or archive block.
Only normal readiness of the fresh pod may say Running. Repeated resume requests
change no operationID and create no additional stop targets.

The controller projects phase, pending and conditions from the operation
before treating a pod as ready. The API projects the current request mode
from the same record, including when a resume has just patched it. An active
stop adds a `CodexStopWaiting=True` condition to the API's existing conditions
array. Strict clients can still decode the whole view. Repeating resume while
the desired mode is already Running prints the waiting message again. The API
condition carries the operation ID and records `False` after Complete. Attach
instructions wait for ordinary readiness after a read confirms the same
operation completed. An older cached read cannot end that wait.
The Complete marker stays on the Session, so later resumes of that host still
require PodReady=True before printing attach instructions. If admission blocks
a pod on one of those resumes, resume waits up to its `--wait` limit and
prints the readiness refusal without attach instructions.
([sessions.go:386–389][show-conditions], [lifecycle.go:89–112][resume-text])

These words belong in the platform's phone-visible session detail and supported
command result. The native Codex app may show the stopped computer as offline;
this design does not invent an unsolicited push or claim control of its UI.
The phone proof must record where Tom actually saw the message.
([reconciler.go:1767–1801][conditions], [reconciler.go:1986–2009][phase])

## 7. Schema delivery, mixed versions and rollback

A CRD field is required. HOME markers and pod annotations cannot be the
controller's only memory across pod loss. status.rescue alone is insufficient:
it is absent on stop error and deliberately superseded when Running wins.
The current status contract contains rescue and conditions, not this operation.
([reconciler.go:712–721,852–855][reconcile],
[agentsession_types.go:915–947][status-type])

The later build changes the Go API type, deepcopy and generated CRD together.
Then copy the generated AgentSession CRD to haynes-ops
`kubernetes/main/apps/dev-env-system/crds/app/agentsessions.yaml` **before** the
operator image pin. Read back schema preservation with a disposable test object
before any real record. Section 7.1 records the live RBAC read performed for
this revision. Live admission, pins and the haynes-ops CRD copy were not inspected;
those remain installer checks, not installed evidence.

An older operator decodes neither this status member nor the new receipt. Its
typed whole-status Update omits an unknown member. With section 3.1's installed
status/root removal latches, that update is **rejected** once a record exists;
it cannot erase the record, including by replacing all of status. A merge patch
that does not touch the unknown field may still update unrelated fields. An old
replica can nevertheless ignore the operation in its Running/removal paths and
attempt unsafe actions without a status write first. The latch prevents data
loss, not unsafe old control flow. An older agent ignoring a key does
not make this safe. The known source points are whole-status Update, the Running
branch and the non-strict report decoder; mixed-version effects must be tested,
not merely assumed safe.
([reconciler.go:712–728,805–815][reconcile],
[controller/rescue.go:207–223][decode])

Inventory both relevant whole-status surfaces: the reconciler's writeStatus and
recordRescue, and the API's sessiondirectory.KubeStore.writeReceipt, which does
Status().Update on AgentSession. An older API-serving replica has the same
unknown-member omission and rejected-write risk, even when not leader. The
heartbeat path uses a merge patch and is tested separately; it must never accept
this record from heartbeat input. Audit all other status writers in the build.
([reconciler.go:808–815][status-update],
[reconciler.go:1024–1044][status-writers],
[sessiondirectory/store.go:267–275][directory-status],
[heartbeat.go:155–175][heartbeat])

Therefore activation is held until **every controller and API replica that can
write Session status** understands and preserves the field. Existing leader
election is not a compatibility gate: an old standby could become leader. Use
an install window with the stop-name list empty, no pending operations and no
lifecycle use of an already qualified pod while versions overlap. Record image
pins and read back every replica before lifting the hold or naming the disposable
host. Section 7.2 gates every later template/name change as well. On the first
install there must be no c1-only named pod. A service upgrade
must not restart an agent pod. The later installer must prove current RBAC and
admission allow only the intended writers; no new permission is decided here.

Rolling between recovery-aware versions may keep records only when both versions
support this contract. Rollback to a pre-recovery operator is blocked while any
active operation or qualified pod remains. First stop/rescue/remove qualified
pods under the aware operator, retain HOME, checkpoint completed records, and
remove the name setting. The owner must separately authorize retiring completed
status bindings through a separately reviewed schema migration and downgrading;
the removal latches reject ordinary status erasure, and reconcile never deletes them. Reinstalling
an old schema or binary during recovery is not a recovery method.

B1 (#1317) cannot reconcile B2's `RecoveryRequired`, `RecoveryHold` or
`Complete` records. Once B2 writes any of those phases, roll back only to a
reviewed B2-compatible revision that handles all persisted phases and
preserves the original-HOME and deletion guards. If no such revision is
available, keep the compatible operator and repair forward. Retiring completed
records before a pre-recovery downgrade follows the separately authorized
migration above.

For slices E and F, plan the slice C CRD copy and operator pin as one
coordinated rollout, with the CRD first. If B2 reconciles against this CRD
while a foreign pod holds the name of a committed removal target, B2 attempts
the transition to RecoveryRequired. The new retention rule rejects it with
Invalid on every retry, visible only in the operator log. Keep the affected
lifecycle path idle during the cutover and verify that no B2 operator remains
running before resuming it.

### 7.1 Live RBAC observation — 2026-11-18

The first fix revision read only `kubectl get roles,rolebindings --all-namespaces -o json`
and `kubectl get clusterroles,clusterrolebindings -o json` (711 objects). Rules
and bindings grant the following identities update/patch on AgentSession status
in dev-agents, directly or through wildcards. These are live-object references,
not claims about source at the dev-env pin:

| Live binding / role | Bound subjects with matching status-write rules |
| --- | --- |
| RoleBinding `dev-agents/dev-env-operator` → Role `dev-env-operator` | ServiceAccount `dev-env-system/dev-env-operator`; explicit agentsessions/status get/update/patch. |
| ClusterRoleBinding `cluster-admin` → ClusterRole `cluster-admin` | Group `system:masters`; all groups/resources/verbs. The read does not enumerate human members or prove Tom's login membership. |
| ClusterRoleBinding `cluster-reconciler-flux-system` → `cluster-admin` | ServiceAccounts `flux-system/kustomize-controller` and `flux-system/helm-controller`; the same wildcard rights. |
| ClusterRoleBinding `headlamp-admin` → `cluster-admin` | ServiceAccount `frontend/headlamp`; the same wildcard rights. |
| ClusterRoleBinding `system:controller:generic-garbage-collector` → its same-named ClusterRole | ServiceAccount `kube-system/generic-garbage-collector`; wildcard groups/resources, including update/patch. |

The reviewer’s narrower premise (only operator plus Tom) is **not established**:
these infrastructure identities also have RBAC grants. None is a custodian role
or permission for a worker to borrow its identity. No matching grant to ordinary
session or workbench ServiceAccounts was found. One unrelated binding,
`smartctl-exporter`, names a missing role and grants no rights through it.

RBAC is the observed authorization layer only. Admission may further refuse a
write; it was **not read** because this order permits RBAC objects only. Thus
this design does not claim which writes pass live admission, or that a session
can or cannot free itself under all policy. A later access review must prove
that boundary before manual use. No status patch or impersonation probe ran.

No new role is taken by this design. Q-068-01 asks whether Tom will acknowledge
with his own administrator login, or approve a separate narrow right for one
named account. **Either option also needs owner approval of an admission rule**
letting only that exact identity add an acknowledgement. The operator may
preserve it or remove a consumed acknowledgement, never add or change it.
This is a security-policy decision, even when the chosen identity is Tom's
existing administrator login. Cluster-admin through Flux or Headlamp must not
be able to set an acknowledgement merely because RBAC permits status updates.
An actor string is no fence. No such admission rule is claimed installed.

There is **no acknowledgement write path today**: neither proposed ACK field
exists in the current API type or production code. In particular the operator
account also serves session-facing API status writes: heartbeat merges agent
status, decisions patches DecisionAnswer/Outcome, and the session directory
receipt path does a whole-status Update; none sets an ACK. Reconciler writeStatus
and recordRescue also cannot set a nonexistent field. The later build must
preserve existing ACKs on all these paths; the policy must refuse a new API bug
that tries to add one through the operator account, even on a legal phase
transition (J46).
([agentsession_types.go:915–947][status-type],
[heartbeat.go:155–175][heartbeat], [decisions.go:163–176][api-decision-status],
[store.go:267–275][directory-status],
[reconciler.go:805–815][status-update],
[reconciler.go:1024–1044][status-writers])

Exact proposed policy shape, for a separately approved implementation:

- An in-process `admissionregistration.k8s.io/v1` ValidatingAdmissionPolicy
  with CEL and its binding (`validationActions: [Deny]`, `failurePolicy: Fail`,
  `matchPolicy: Equivalent`) matches UPDATE of
  `agentsessions` and `agentsessions/status` in API group `dev-env.haynesops.com`,
  all served versions. Use matchConditions for `request.namespace ==
  'dev-agents'` and a change in presence/value of either protected record
  (`codexRemoteStop` or `codexRemoteStopCapability`), using guarded optional-field
  comparisons. Make the change predicate total over absent status/records using
  `has()` and guarded optional access to bounded fields; no unguarded dereference
  or parsing user text. The proposed total change expression is below.
  Unchanged records skip the policy, including heartbeat and
  unrelated status writes. Root/status updates and attempted whole-status
  erasure get the same comparison; CRD latches still apply. Select by namespace
  name, not a mutable opt-in label. Inline the one approved ACK_ACTOR in this
  reviewed policy; use no parameter object whose absence could deny every write.
  The current API group is [groupversion_info.go:24][api-group].
- The only operator username is
  `system:serviceaccount:dev-env-system:dev-env-operator`. The owner-approved
  configuration supplies exactly one other fully qualified authenticated
  username, **ACK_ACTOR**; it is not selected from `actor`, a group name, a
  cluster-admin role or a session field. No wildcard identities or infrastructure
  exception. When no ACK_ACTOR is approved, no human acknowledgement is admitted.
- Compare presence and value of both `status.codexRemoteStop.recoveryAck` and
  `recoveryHoldAck`, including removal/null. **Only ACK_ACTOR may add an ACK;
  nobody may change a present ACK.** The operator may preserve either unchanged
  and remove only a consumed ACK: recoveryHoldAck when binding its permitted
  replacement hold (section 5.2), or the source ACK when a new operation replaces
  Complete under section 3.1. It never adds/sets one, even during other valid
  transitions. Retain the source recoveryAck through Complete. ACK_ACTOR may only add
  the correctly bound acknowledgement to an active RecoveryRequired operation;
  the corresponding slot must be absent, not replaceable by that actor. Require
  exact operation/Session/source-or-hold/HOME/node IDs, writerExit=true and
  actor equal to the authenticated username. A stale/replayed acknowledgement
  or edit of phase, receipt, rescue or capability is denied.
- For ACK_ACTOR, compare the old/new status after removing only those two ACK
  slots: it must be identical. Spec and other mutable user fields must also be
  unchanged. Implement that comparison as bounded field-by-field CEL predicates,
  including presence checks, covering every non-ACK schema member rather than
  assuming CEL can remove fields from a typed object. A new status member must
  update this predicate and its tests before manual use. Compare every capability/operation field for all other callers:
  they must preserve both records exactly, although unrelated status updates
  may pass. Only the operator owns non-ACK lifecycle fields. RBAC must separately
  allow the chosen actor's narrow status call; admission grants no RBAC right.
- Audit records identify the real authenticated caller. Test unauthorized
  session, workbench, Flux, Headlamp, unrelated administrator and forged actor
  writes as denied; operator ACK addition/change/removal outside consumption
  denied; preserving/consuming operator transitions and the chosen actor's bound add
  as allowed. Test update, patch-to-update, status erasure, replay and deliberate
  validation-expression evaluation error. Prove an unrelated heartbeat/status update still
  passes when protected-record validation is deliberately made to error. This
  uses in-process CEL; there is no external webhook availability dependency.
  Validation errors deny protected changes, including the operator's rescue
  decision, while a correctly evaluated unchanged-record match skips validation.
  Pin/review type checks, cost and the matching expressions before first use;
  approval and effective enforcement remain pending under Q-068-01.

Proposed change matchCondition (each field-presence test guards its value
comparison; no absent parent is dereferenced):

```text
((has(object.status) && has(object.status.codexRemoteStop)) !=
 (has(oldObject.status) && has(oldObject.status.codexRemoteStop))) ||
(has(object.status) && has(object.status.codexRemoteStop) &&
 has(oldObject.status) && has(oldObject.status.codexRemoteStop) &&
 object.status.codexRemoteStop != oldObject.status.codexRemoteStop) ||
((has(object.status) && has(object.status.codexRemoteStopCapability)) !=
 (has(oldObject.status) && has(oldObject.status.codexRemoteStopCapability))) ||
(has(object.status) && has(object.status.codexRemoteStopCapability) &&
 has(oldObject.status) && has(oldObject.status.codexRemoteStopCapability) &&
 object.status.codexRemoteStopCapability != oldObject.status.codexRemoteStopCapability)
```

J45 covers absent status, each absent record, one-sided presence and equal/changed
bounded values. The build must compile/type-check and evaluate this against the
generated schema on the 1.35 API server; this docs edit does not prove CEL execution.

**Matching-expression failure has a wider limit.** Kubernetes 1.35 documents:
if any matchCondition is false the policy is skipped despite other errors;
otherwise an error with failurePolicy=Fail rejects the request before validation.
For this proposed scope, a persistently erroring change predicate could reject
*every* AgentSession main/status UPDATE in dev-agents, including unchanged-record
heartbeats, suspend/resume and the operator's own ordinary/recovery writes. The
operator has no identity exemption. Other namespaces are skipped by the separate
false namespace condition; CREATE/DELETE are outside these UPDATE rules. J47
must inject this error, assert the stall and safe lack of progress, then prove
recovery after reviewed policy repair. No fail-open bypass is an exit. The
namespace-wide lifecycle stall is a remaining policy risk for Q-068-01, even
though no writer is released without evidence. This consequence applies the
[documented 1.35 match-condition semantics][k8s-admission], checked 2026-11-18;
it is not a live admission observation.

Until that owner decision and verification, manual acknowledgement is held.
Do not borrow an infrastructure account, credential or route. The later proof
also needs its own authorized exec and status-write rights; ordinary worker
rights are not assumed sufficient.

The policy's resourceVersion comparison and spec equality are no-ops for
`/status` updates. Admission validation compares the live resourceVersion
and the spec preserved by the status strategy. This is harmless, but the policy
does not enforce section 5.2's caller-supplied resourceVersion precondition.
The incident writer still supplies the explicit JSON Patch test.

The operator identity can write `terminated` or `recoveryHoldTerminated`.
The policy trusts these controller records, so that identity can open the
recovery-hold route without a human acknowledgement. This is a residual
operator-writer risk for Q-068-01.

An admitted ACK that the controller cannot use cannot be replaced in its
bound slot. Derive the policy's ACK_ACTOR and the controller's actor setting
from one reviewed source. Write the ACK only after the source pod is gone
(or the bound hold is gone for a lost-hold ACK). Its `at` is an unauthenticated
claim with a lower bound at the recorded operation start or hold attempt.
There is no future-time cutoff. The operation, Session, HOME, pod and node
bindings prevent replay across those identities.

### 7.2 Installer gate for every naming or template change

The later installer implements a preflight in the dev-env release qualification
and haynes-ops GitOps change validation, before applying any nonempty
`--codex-remote-stop-hosts` or template-image change while that list is nonempty.
It checks the **exact candidate agent-template digest**, not the operator image,
tag text or an already-running different host. Release qualification executes
`/usr/local/bin/agentd version --format=json` from that immutable image in an
isolated **CI container run**, not cluster exec, and records its bounded
answer/digest. In haynes-ops this validation is a **required status check** for
every naming/template change, including Renovate image bumps. The check itself
pulls the exact candidate digest, runs the protected probe in an isolated CI
container and produces the digest-bound evidence in its trusted run. A file or
claimed probe result supplied in the PR is not evidence. It parses
both the explicit capability field and a released semver (optional leading `v`)
at/above minimumCodexStopRecoveryVersion. It refuses a missing/failed probe,
absent capability, unrecognised/dev/prerelease version, below-minimum version,
unresolved digest or evidence for a different digest. No host may be named
until it passes. This release-install gate does not disable runtime recovery
for a capable development binary already present (section 2.1).

This is proposed tooling, not a check today's builder can perform. Today the
builder merely writes the naming env entry from the operator's list.
([controller/codex_remote_stop.go:14–39][decision])

Repeat the gate when adding a host later and on template rollback/upgrade with
names retained; refuse the rollout/change that would combine names with an
incapable/below-minimum image. Read back the applied template digest, list and
every status-writer version before activation. A pre-existing c1-only named
pod keeps today's legacy behavior and known M4; its separately authorized
stop/rescue/removal must precede reliance on this feature. Removing a name
never downgrades an existing capable pod, and template changes never change
an active operation's recoveryImageDigest. Q-068-03 is a separate pending
incident option, not a template-change exception. A merge bypassing the required check, or a direct live cluster edit,
bypasses this installer fence; no runtime digest allowlist is assumed. Runtime
then follows the actual binary: a c1-only old image takes today's stop with known
M4 (refused-stop resume can retain the frozen instance), a capable image uses
the bound rule, and a pre-c1 image lacks c1 itself. The cost is the old image's
existing stop limitation, not permission to clear any durable recovery record.
The narrower “only c1 M4” description therefore assumes a c1-capable old image.

## 8. Restart boundaries and envtest preparation

This is the required state/restart table and the matching envtest plan.
The slice delivery notes identify implemented rows. Each envtest uses
real API storage, a fresh reconciler/APIReader at the stated boundary, fake exec
and clock, and a recording client. It asserts Session, pod and HOME UIDs, condition
text, exec count and status-write-before-delete order. Only one fresh executor
may be created. No table entry authorizes force removal or volume deletion.

| Row / boundary | Recorded state | Next reconcile and required assertion | Named envtest |
| --- | --- | --- | --- |
| J1 Operator restart before record ACK | Absent, pruned or unconfirmed write | No stop sent; reread storage. If stored, treat as StopPending; if absent, retry eligibility. Resume before any stored record retains untouched pod. | `TestCodexStopRestartBeforeAcknowledgementSendsNoStop` |
| J2 Operator restart after ACK before exec | StopPending, original pod/HOME | Wait remaining retry interval; stop/rescue same target even if original request never arrived. No in-place resume. | `TestCodexStopRestartBeforeDispatchKeepsCommittedIntent` |
| J3 Operator restart during exec or after lost reply | StopPending; no confirmed completed report | Retry same operation/target after interval, including safe busy refusal if earlier ctl still runs (J30). A partial/late/missing receipt cannot authorize deletion. | `TestCodexStopRestartAfterLostReplyRetriesSameOperation` |
| J4 Operator restart after report before status ACK | StopPending with no receipt/reference, or the entire atomically stored RemovalCommitted decision | No delete from process memory. Reread and either retry stop/rescue or use exactly the stored RemovalCommitted evidence. No report-only middle state. | `TestCodexStopRestartBeforeRescueAcknowledgementDoesNotDelete` |
| J5 Operator restart after removal decision, before Delete | RemovalCommitted, receipt and completed rescue | Revalidate bindings and normally delete exactly the committed UID. A later desired-generation change cannot cancel this decision. | `TestCodexStopRestartAfterRemovalCommitFinishesExactPod` |
| J6 Operator restart during termination | RemovalCommitted, pod deletionTimestamp | Wait for actual absence. No replacement, even on repeated resume; no grace override. | `TestCodexStopRestartWhilePodTerminatesKeepsHomeAndWaits` |
| J7 Operator restart after absence before Complete ACK | RemovalCommitted, matching receipt/rescue, original HOME | Confirm absence uncached and Complete durably; no ensure in the same reconcile. Pruning/conflict sends no creation. | `TestCodexStopRestartBeforeCompleteAcknowledgementStartsNothing` |
| J8 Operator restart after Complete | Complete, retained original HOME binding | If Running, ensure only that HOME; if Suspended, keep normal retention rules. Same-name replacement/missing PVC refuses creation. | `TestCodexStopRestartAfterCompleteUsesOriginalHomeOnly` |
| J9 Agentd restart in the same pod | StopPending or RemovalCommitted plus HOME fence | Do not infer service from heartbeat or restart count. Fence rejects supported launch; retry/finish same target. Envtest proves controller behavior, agent tests prove fence refusal. | `TestCodexStopAgentdRestartDoesNotRestoreReadiness` |
| J10 Pod gone after authorized removal | RemovalCommitted, matching completed stop/rescue | Absence completes the operation; exactly one fresh pod may follow on original HOME. | `TestCodexStopPodGoneWithCompletedRescueCompletes` |
| J11 Pod gone unexpectedly, or same name/different UID | StopPending or RemovalCommitted | StopPending with a lost target enters RecoveryRequired. A foreign pod blocks committed removal with CodexStopBindingConflict and preserves the decision. An invalid recorded decision also blocks with that reason and has no automatic exit. With a valid decision and absent target, mismatching rescue requires recovery. No adoption of a different UID or clearance from absence alone. | `TestCodexStopPodGoneWithoutProofRequiresRecovery`, `TestCodexStopCommittedRemovalWaitsForForeignSameNamePod` |
| J12 Node gone or fails executorNodeLive; pod still present | Any active state, no confirmed writer-exit evidence | Retain pod/HOME with reason; terminal phase alone cannot permit delete. If node returns Ready, test J23. If a separate incident removes the object, test J13; no forceful-removal action is authorized here. | `TestCodexStopNodeGoneNeverBecomesExitProof` |
| J13 Node gone and pod gone | Active record without completed removal | RecoveryRequired; only the correctly bound ACK from Q-068-01's chosen identity permits same-HOME recovery hold. | `TestCodexStopNodeAndPodGoneNeedChosenActorAcknowledgement` |
| J14 Second suspend of the same target | StopPending or RemovalCommitted | Same operationID, no second record. Before commit generation change discards stale report; after commit finish the decision. | `TestCodexStopSecondSuspendKeepsOperationAndChecksGeneration` |
| J15 Resume after refusal | StopPending | Pending, PodReady=False, RemovalBlocked retained. Retry stop; later completed rescue/removal permits a fresh UID on same HOME. | `TestCodexStopResumeAfterRefusalQueuesFreshPod` |
| J16 Resume races report or committed delete | StopPending then RemovalCommitted | Stale-generation report before commit is discarded; resume after commit waits through delete and Complete. Never relabel old report generation. | `TestCodexStopResumeRaceHonorsCommitBoundary` |
| J17 Restart during manual recovery | RecoveryRequired/RecoveryHold, bound ACK or terminated record/hold | Recover only original HOME after verified exit evidence; discover the one owned hold after lost Create ACK; receipt plus successful hold rescue precede hold deletion and Complete. | `TestCodexStopManualRecoveryRestartClearsOnlyAfterHoldRescue` |
| J18 Recovery hold disappears or is resumed mid-rescue | RecoveryHold with admission bit true/unknown, or its RemovalCommitted decision | Resume cannot bypass rescue. Unexpected absence after admission is true/unknown needs new evidence for that hold; committed removal can finish normally. An explicitly false admission bit follows J20. No stale ACK; positive ended-hold evidence takes J31. | `TestCodexStopRecoveryHoldLossNeedsFreshEvidence` |
| J19 Second suspend after completed replacement | Complete, fresh owned executor on original HOME | New operationID and target UID on same HOME. No inheritance of the old receipt or removal decision. | `TestCodexStopSecondLifecycleCannotReusePriorReceipt` |
| J20 Restart after recovery-hold Create or before rescue dispatch | RecoveryHold, explicit admission bit and possibly observed hold binding | Lost Create ACK discovers only the operation-bound hold. Missing hold with false bit permits only another no-writer hold; true/unknown bit requires recovery evidence. True is persisted before exec, after exact pod/node/HOME reads. | `TestCodexStopRecoveryHoldAdmissionSurvivesLostCreateAndRestart` |
| J21 Name removed while capable original pod still exists, no stop yet | Pod construction decision and confirmed capable binding, no active operation | First suspend/idle/reap still records and sends qualified stop to that UID. No current-flag legacy fallback. | `TestCodexStopNameRemovalBeforeFirstStopKeepsPodEligibility` |
| J22 Recovery agent receives unbound stop | No operation binding in request | Agent refuses before lock/fence/freeze/Git; no report or mutation. Envtest checks controller handles refusal without deleting; agent unit test proves zero signals/files. | `TestCodexStopUnboundRequestCannotFreezeUnrecordedPod` |
| J23 Original pod ended and still present | Active record, same node UID passing executorNodeLive/Lease, every container positively terminated | Confirm terminated+RecoveryRequired before ordinary UID/RV delete; after absence build capable original-HOME hold; successful rescue/removal before Complete. | `TestCodexStopEndedOriginalUsesVerifiedTerminationThenHold` |
| J24 Ended phase with failed node/Lease liveness, unreadable objects or incomplete/unknown container status | Active record, no valid positive termination evidence | Wait with precise missing-evidence reason, no delete/hold/executor/Complete. A later valid observation may take J23; J39/J40 give the two human-only incomplete-status exits. No deadline. | `TestCodexStopEndedOriginalWithoutReadyTerminationEvidenceWaits` |
| J25 Older replica or human tries to erase operation/status | StopPending or Complete already stored | Both removal latches reject Update, remove/null patch or whole-status erasure; a preserving merge patch succeeds. Record survives; no legacy fallback. | `TestCodexStopRemovalLatchesRejectOldWriterAndStatusErase` |
| J26 Ordinary hold resumed before any recorded stop | No active operation for hold, even if named at construction | Today's D-55 shortcut removes hold without a rescue; no stop is manufactured. Failed prior generic Git rescue cannot create a new resume gate. | `TestCodexStopUntouchedOrdinaryHoldResumeKeepsD55` |
| J27 Recovery hold built after name removed | Active operation plus source exit evidence, current flag omits host | Construction uses recoveryImageDigest from the original capability, never the current flag/template; own hold probe before rescue. Pull failure is J35, probe failure J36; success still requires rescue. | `TestCodexStopRecoveryHoldCapabilitySurvivesFlagRemoval` |
| J28 Version probe fails, lacks capability or returns old plain text before binding | No capable binding for this pod, no active operation | Absolute legacy stop is attempted: an old agent runs its existing semantics; a recovery agent refuses before fence/freeze and leaves suspend pending with a reason. No receipt requirement for an old agent; a persistent invalid new answer needs repair. Supported fallback creates no freeze (J22); raw in-pod limit is J43. | `TestCodexStopUnrecordedUnknownVersionAttemptsLegacyStop` |
| J29 Version probe fails after pod recorded capable | Confirmed capable binding; operation absent or active | Confirm/reuse StopPending before any possible stop; treat as uncertain delivery, never downgrade to legacy or reuse pod on resume. | `TestCodexStopRecordedCapabilityNeverFallsBackOnProbeFailure` |
| J30 Retry while earlier ctl still holds lifecycle lock | StopPending after lost reply, clock reaches retry while old exec remains | Busy refusal records no rescue/receipt/decision; original target and HOME stay; later ordinary retry can complete. No simultaneous rescue. | `TestCodexStopLostReplyRetryBusyKeepsOperationPending` |
| J31 Recovery hold ended but remains present | Active record, bound node passing executorNodeLive/Lease, strict current termination of all hold containers | Confirm recoveryHoldTerminated before ordinary removal; bind a new capable hold; successful rescue still required. Missing evidence follows J18/J24. | `TestCodexStopEndedRecoveryHoldRequiresReplacementRescue` |
| J32 Ordinary source hold report completes after resume | StopPending for hold, valid receipt, completed failed Git rescue, desired Running | Atomic RemovalCommitted may remove under ordinary D-55 resume rule; HOME and RescueFailed stay. Recovery hold with same failed report stays. | `TestCodexStopOrdinaryHoldResumeDoesNotRequireSuccessfulGitRescue` |
| J33 Pod's explicit decision has a different Session UID | No matching capable binding/active operation | Treat as not named; no bound request. Today's unbound path only, without inheriting another Session's capability/receipt. A contradictory existing capable binding instead blocks and follows J41/section 5.4. | `TestCodexStopMismatchedConstructionDecisionNeverGetsBoundRequest` |
| J34 Restart around first successful version/capability write | Correct pod construction decision, explicit capability field valid with verified pullable digest; capable binding absent/unconfirmed or confirmed | No stop before confirming the intended capability binding. If stored, use capable route even after flag removal and restart; a lost ACK is reread, not assumed absent. | `TestCodexStopCapabilityAcknowledgementPrecedesEveryQualifiedStop` |
| J35 Recorded recovery digest cannot be pulled | RecoveryHold, admission=false; exact hold provably never ran | Keep pending with download reason; ordinary UID/RV removal completes nothing. Restore same digest for ordinary retry; permanent loss goes to Q-068-03's owner-approved, gated incident replacement/migration, never current-template substitution. Successful hold rescue remains required. | `TestCodexStopUnpullableRecoveryDigestKeepsRescuePending` |
| J36 Recovery hold's own probe fails or contradicts stored digest | RecoveryHold, admission=false, hold present | No rescue/fallback. Retry probe or ordinarily remove the exact false-admission hold, including while running, with section 5.2's serialised admission/UID/RV checks. Persistent binary failure goes to Q-068-03's pending incident replacement; true/unknown admission needs J18/J31. No removal completes rescue. | `TestCodexStopRecoveryHoldProbeFailureNeverAdmitsRescue` |
| J37 Development/prerelease, old plain and malformed version answers | No binding yet; valid explicit field or missing/invalid field | Valid field qualifies regardless of stamp; old text, duplicate/wrong/absent field and large mis-stamp never qualify. Old version option refusal takes absolute legacy fallback. | `TestCodexStopExplicitCapabilityDoesNotDependOnVersionStamp` |
| J38 Ready node with stale/foreign/future/missing Lease, then valid renewal | Active ended source or hold | Same executorNodeLive failures block evidence/delete; valid bound renewal and strict containers permit J23/J31. Repeat liveness at deletion after an earlier successful record. | `TestCodexStopEndedEvidenceRequiresFreshBoundNodeLease` |
| J39 Ephemeral container added to ended source, no terminated status | Active record, strict inventory incomplete | Retain source and reason. Only later complete evidence or separately authorized verified-exit incident removal plus bound ACK after absence reaches same-HOME hold; no automatic phase shortcut. | `TestCodexStopEndedEphemeralGapRequiresIncidentEvidence` |
| J40 Eviction during re-run init leaves regular container Waiting | Active record, strict inventory incomplete | Same held state and human exit as J39; ACK alone cannot delete the still-present uncertain source. Successful recovery-hold rescue remains mandatory. | `TestCodexStopEvictedInitRerunRequiresIncidentEvidence` |
| J41 Capable record contradicts current pod decision/identity/image | Stored capability with or without active operation | Block dispatch/construction/removal. Section 5.4's audited incident repair must prove original bindings; no automatic rewrite/erase/fallback. Fresh qualification after authorized correction, or lost-writer recovery, never correction-to-Complete. | `TestCodexStopContradictoryCapabilityRequiresExplicitRepair` |
| J42 HOME contains agentd/Git shim or executable Git config | Eligible named pod, probe and stop pending | Protected absolute argv and replacement environment bypass shims. Slice A checks Git metadata, legacy remote files, config, hooks, filters, fsmonitor and helpers before the snapshot. Inspect the source fixtures and verify the exact released image before activation. | `TestCodexStopFeatureExecNeverResolvesHomeShims`, `TestCodexStopGitRefusesLegacyRemoteFilesBeforeFetch` |
| J43 In-pod caller invents a bound operationID | Self-frozen pod; no controller stop record | Record a real operator operation, repeat same-pod stop/rescue, then normal removal and fresh service. Invented ID/receipt grants no removal; no thaw. Agent fixture covers self-freeze; envtest covers actual controller recovery. | `TestCodexStopSelfInflictedFreezeRecoversThroughRealOperation` |
| J44 Add name or change template while names remain | Candidate digest; check-generated CI evidence | Required haynes-ops check, Renovate included, runs exact image probe itself and refuses unqualified/mismatched input; PR evidence file cannot qualify. Check bypass retains old binary stop limits in section 7.2. Existing bindings remain authoritative. | `TestCodexStopInstallerRejectsUnqualifiedNamedTemplate` |
| J45 Acknowledgement write under either owner option | Active bound recovery operation and approved ACK_ACTOR policy | Only bound actor add passes; nobody changes present ACK. Operator preserves or removes consumed ACK only; other callers/non-ACK actor edits denied. No actor means manual hold. Validation error denies protected changes; correctly skipped unchanged-record heartbeat/status still pass. J47 covers matching errors. | `TestCodexStopAcknowledgementAdmissionNamesExactWriters` |
| J46 Session API or controller adds an ACK through operator account | Active operation, ACK absent, otherwise valid transition | Admission refuses add/set by operator identity on main/status Update or patch-to-update. Existing ACK preserved or validly consumed may pass; present-value edit is denied for every identity. | `TestCodexStopOperatorAccountCannotAddAcknowledgement` |
| J47 Change-detection matchCondition errors | Matching dev-agents UPDATE, no condition false | Fail rejects unchanged heartbeat, suspend/resume and operator ordinary/recovery status writes before validation. No deletion/creation progress from rejected evidence; other namespace skips. Reviewed policy repair restores writes; no fail-open. | `TestCodexStopMatchConditionErrorStallsSessionUpdatesSafely` |
| J48 Valid capable answer but pullable digest cannot be recorded | Named pod, no confirmed binding or operation | Unbound fallback is cleanly refused under R1; no freeze, guessed digest or false suspended status. Show section 5.5's image-record reason. Q-068-04 holds the exact repair identity/target or separate image migration. Only the operator then confirms status.codexRemoteStopCapability from repaired evidence; full qualification and bound stop follow. | `TestCodexStopUnresolvedCapableImageDigestShowsRepairExit` |

Keep the old M4 characterization for **unnamed/unsupported** fixtures and add
J15 for the qualified fixture; do not rewrite the old-host expectation globally.
The pinned test already exposes the original UID/status/no-retry behavior.
([codex_remote_stop_resume_test.go:48–80][m4-test])

Additional build checks: installer version below/at/above minimum (bare/v-prefix),
capable dev/prerelease, absent/unrecognised/failed JSON probe; disabled names;
matching/absent/mismatched explicit pod decision; historical plain-output parser
fixtures; unchanged plain/heartbeat output and strict selector compatibility;
released-binary compatibility evidence before installation; old c1 compatibility; status conflicts,
lost ACK and CRD pruning; malformed/oversized/unknown version records; receipt
identity and operation replay; exec-name reuse after the pre-read (agent refuses
before any fence or signal); changed ownership/PVC UID; failed Git rescue
versus stop error; normal and empty holds; heartbeat cannot set/erase record;
all other status writers preserve it; old typed writer omits the field and is
rejected by both latches in mixed-version fixtures, while activation remains held
because old control flow still ignores it. Inventory all production
wantsPodGone callers and show their answers unchanged. Preserve existing guard
and pod goldens. Mutate each new guard and name its failing test in the build PR.
These tests do not prove Linux signal delivery, phone rendering or enrollment.

## 9. Answers to recheck 1 part D

| Objection | Ruling | Where and why |
| --- | --- | --- |
| D1 Old images become unsuspendable | **Accepted.** | Section 2.1 uses protected version JSON capability, not unknown-command text; before any capable binding, missing-field/failed/unrecognised answers attempt the absolute legacy stop with no receipt requirement (J28). The pinned version command is [cmd/agentd/main.go:217–223][version-command], and current rescue dispatch is [agentd/rescue.go:54–66][agent-rescue]. No record means no new receipt requirement for an old binary. Successful suspension remains subject to today's existing rescue failures; it is not promised for an unreachable agent. The three older-release sources are checked in section 2.1; executable fixtures and the minimum installer release remain future build evidence. |
| D2 All hosts and undelivered exec | **Accepted.** | Section 2 uses the pod's construction name decision plus its bound capability, never the current flag for an existing pod. Section 3 states replacement cost after confirmed intent, and no cost before it, including cache-behind requeues. |
| D3 Manual recovery cannot clear | **Accepted.** | Today [guard.go:130,278–300][pod-guard] allows an ended original pod to go, and [reconciler.go:988–1014][hold-create] and [1227–1230][archive-hold] supplies the volume-rescue hold. Section 5 adds the stronger executorNodeLive/strict container evidence, or bound human ACK after unexpected absence, and completion only after successful original-HOME recovery-hold rescue. That controller flow is proposed, not already present. Section 7.1 records actual RBAC, including infrastructure wildcard grants; effective admission and any new named-account permission remain open under Q-068-01. |
| D4 Holds missing | **Accepted.** | Today [guard.go:145,295][pod-guard] permits ordinary-hold resume without rescue, [pod.go:303–315][hold] defines the hold, and [controller/codex_remote_stop.go:30–39][decision] currently uses the flag for its build. Section 5 preserves the no-record resume route (J26), finishes a recorded ordinary stop without imposing Git success on resume (J32), and builds recovery holds from the record (J27). Successful rescue independent of desired mode is a new recovery-hold rule. J17/J18/J20/J31 cover loss/restarts; real hold freeze remains unproved. |
| D5 wantsPodGone changes 37 callers | **Accepted.** | Section 4 leaves the function unchanged, supplies a pod-aware predicate and an independent pending lane, and names the guard/deletion/construction integration points. |
| D6 Anchors inaccurate | **Accepted.** | All source citations use the freshly fetched pin and actual numbered source. Private-history eligibility cites executable lines 45–46 as well as its comment; no uninspected haynes-ops line number is asserted. |
| D7 Marker timing | **Accepted.** | Section 1 says HOME fence precedes quiesce, with agent-stop lines 213–217. Section 3 needs controller memory before exec because it cannot rely on receiving any agent report. |
| D8 Receipt trust and old decode | **Accepted.** | Section 3.2 calls it an agent-reported result, not kernel attestation, and cites the lenient decoder. Section 7 prohibits mixed-version activation and distinguishes rejected unknown-key omission from control flow that still ignores the operation. |
| D9 RBAC/admission unverified | **Accepted.** | Section 7.1 supplies live RBAC objects read for this revision, not a stale clone. The prior order permitted only RBAC reads; admission remains unverified; no new access or effective admission permission is asserted. Q-068-01 takes neither access choice. |

## 10. Later disposable-host proof — written, NOT RUN

This procedure is for a separate, explicitly authorized proof story. It touches
only an ordinary disposable Codex host named in that story, never the coordinator
or Studio. The story must authorize suspend/resume, the one interrupted stop,
read-only exec observation and the named custodian. It must record disk reserve,
CPU limit, installed pins/schema, all replica versions, current RBAC/admission,
HOME UID, rescue destination and cleanup. A denial stops its action. No host
creation, flag or manifest is authorized here.

Run all blocks in the same authorized custodian shell, with `set -eu` as below;
a failed prerequisite stops before the next action. Set these values from the
proof story, not by searching for a convenient host. Commands in this section are instructions for later, not commands executed by
the slice D worker. The source procedure was checked against local builds.
Use a digest that has already passed section 7.2's installer qualification.
`op877-evidence.py` reads private files and checks their bindings offline. It
cannot qualify a digest, establish audit ordering or accept phone behavior.

```sh
set -eu
umask 077
PROOF_HOST='ordinary-disposable-host-from-proof-story'
PROOF_NS='dev-agents'
PROOF_DIGEST='qualified-pullable-agent-image-digest-from-proof-story'
PROOF_DIR="$XDG_RUNTIME_DIR/op877-proof"
mkdir -m 700 "$PROOF_DIR"
agent-run help show
agent-run help suspend
agent-run help resume
agent-run show "$PROOF_HOST" --json --once > "$PROOF_DIR/before.json"
kubectl -n "$PROOF_NS" get agentsession "$PROOF_HOST" -o json > "$PROOF_DIR/session-before.json"
kubectl -n "$PROOF_NS" get pod "$PROOF_HOST" -o json > "$PROOF_DIR/pod-before.json"
kubectl -n "$PROOF_NS" get pvc "home-$PROOF_HOST" -o json > "$PROOF_DIR/home-before.json"
kubectl -n "$PROOF_NS" exec "$PROOF_HOST" -c agent -- /usr/local/bin/agentd version --format=json > "$PROOF_DIR/agent-version.json"
python3 -I scripts/proofs/op877-evidence.py --directory "$PROOF_DIR" --stage before --qualified-digest "$PROOF_DIGEST"
```

Record section 7.2's installer qualification for the exact template digest.
The snapshot checker enforces the JSON capability contract, including the
explicit field, a released version and the observed digest. It checks the pod's
construction decision, object UIDs, ordinary account and dedicated PID
namespace. The controller confirms its capability binding on the first stop,
so check that binding from `stopping-session.json` before the interruption.
Record only object identities, image digests, versions and bounded conditions
in public evidence. These JSON files stay private; never publish their
raw content. Confirm native history on the paired phone privately if the proof
story includes pairing; do not request/copy a login as a shortcut.

### 10.1 Deterministic interrupted stop on the disposable host

Use a bounded sleeping writer to hold the normal 30-second grace open. It does
no CPU work and creates no native conversation. Use
`scripts/proofs/op877-interrupt.py`, the **proof-only** helper. Its contract is
one
`--writer` invocation installs its TERM-ignore handler, prints and flushes only
`writer-ready`, prints `writer-grace` on its first ignored TERM, and sleeps
at most 120 seconds; one
`--interrupt --operation OPERATION_UUID` invocation validates the supplied UUID,
reads the source-bound HOME fence, verifies the exact boot supervisor is frozen,
and finds exactly one qualified rescue command with that operationID and the
matching expected Session/pod UID arguments. It opens a pidfd, rechecks its
identity, then sends KILL only to that ctl process. It never thaws anything,
modifies a fence, kills tini/supervisor, invokes a provider or writes HOME. If
any identity/check is ambiguous, or the grace interval has already ended, it
exits 2 without signalling. It prints only
bounded JSON with result `interrupted`, the operation/pod UID and measured
grace and interrupt durations on success. Its own interruption is an
inconclusive attempt, never proof. No general PID-selection argument is allowed.
Install/copy this reviewed helper privately only within the later proof authority.

The operator's retry is one minute; a proof runner must capture the pending
state before the retry. The helper must enforce a 20-second total interrupt
budget with modest sleeping reads; it cannot busy-loop. Before signalling it verifies that the writer is
still alive inside the same 30-second grace interval, and records measured
elapsed time. Its proof-only writer exposes a private monotonic TERM-received
marker outside HOME; --interrupt reads that exact writer-bound marker, rejects
an absent/expired marker, and verifies it again before KILL. No production fault
injection or change to the stop grace is introduced. Start it only after the
writer is in grace, so it does not get frozen in the first process inventory.
A later build must measure this timing against the qualified binary. If this
window cannot be observed safely, stop and revise the proof; do not shorten
production grace or add a production fault-injection flag.

```sh
kubectl -n "$PROOF_NS" exec -i "$PROOF_HOST" -c agent -- /usr/bin/python3 -I - --writer < scripts/proofs/op877-interrupt.py > "$PROOF_DIR/writer.txt" 2> "$PROOF_DIR/writer-stderr.txt" &
PROOF_WRITER_CLIENT=$!
PROOF_WRITER_READY=false
for PROOF_READY_TRY in 1 2 3 4 5 6 7 8 9 10; do
  PROOF_READY_LINE=''
  if test -r "$PROOF_DIR/writer.txt"; then
    IFS= read -r PROOF_READY_LINE < "$PROOF_DIR/writer.txt" || true
  fi
  if test "$PROOF_READY_LINE" = writer-ready; then
    PROOF_WRITER_READY=true
    break
  fi
  sleep 1
done
test "$PROOF_WRITER_READY" = true
agent-run suspend "$PROOF_HOST" -o json > "$PROOF_DIR/suspend.json"
# Bounded, sleeping poll for the actual record, not an assumed three-second write.
PROOF_OPERATION=''
for PROOF_RECORD_TRY in $(seq 1 25); do
  kubectl --request-timeout=2s -n "$PROOF_NS" get agentsession "$PROOF_HOST" -o json > "$PROOF_DIR/stopping-session.json"
  PROOF_OPERATION=$(python3 -I -c 'import json,sys; r=json.load(open(sys.argv[1])).get("status",{}).get("codexRemoteStop",{}); print(r.get("operationID","") if r.get("phase")=="StopPending" else "")' "$PROOF_DIR/stopping-session.json")
  test -z "$PROOF_OPERATION" || break
  sleep 1
done
test -n "$PROOF_OPERATION"
PROOF_CONFIRMED=$(python3 -I scripts/proofs/op877-evidence.py --directory "$PROOF_DIR" --stage operation --qualified-digest "$PROOF_DIGEST")
test "$PROOF_CONFIRMED" = "$PROOF_OPERATION"
agent-run show "$PROOF_HOST" --json --once > "$PROOF_DIR/stopping.json"
# Observe the writer's TERM before starting any new process in its container.
PROOF_GRACE_READY=false
for PROOF_GRACE_TRY in $(seq 1 25); do
  if grep -qx writer-grace "$PROOF_DIR/writer.txt"; then
    PROOF_GRACE_READY=true
    break
  fi
  sleep 1
done
test "$PROOF_GRACE_READY" = true
# The helper independently rejects an expired grace marker before signalling.
kubectl --request-timeout=25s -n "$PROOF_NS" exec -i "$PROOF_HOST" -c agent -- /usr/bin/python3 -I - --interrupt --operation "$PROOF_OPERATION" < scripts/proofs/op877-interrupt.py > "$PROOF_DIR/interrupted.json"
agent-run resume "$PROOF_HOST" --wait 1s -o json > "$PROOF_DIR/resume.json"
kubectl -n "$PROOF_NS" wait agentsession/"$PROOF_HOST" --for=jsonpath='{.status.phase}'=Pending --timeout=30s
agent-run show "$PROOF_HOST" --json --once > "$PROOF_DIR/pending.json"
kubectl -n "$PROOF_NS" get agentsession "$PROOF_HOST" -o json > "$PROOF_DIR/session-pending.json"
kubectl -n "$PROOF_NS" get pod "$PROOF_HOST" -o json > "$PROOF_DIR/pod-pending.json"
kubectl -n "$PROOF_NS" get pvc "home-$PROOF_HOST" -o json > "$PROOF_DIR/home-pending.json"
python3 -I scripts/proofs/op877-evidence.py --directory "$PROOF_DIR" --stage pending --qualified-digest "$PROOF_DIGEST"
```

Pass this stage only if the helper proves the source-bound fence, frozen
supervisor and live sleeping writer within the measured 30-second grace before
the interruption, and API observation shows the same source
pod/HOME UID, active operation, PodReady=False and the section 6 pending message
after resume. A wait timeout is an observation limit, not recovery success.
No completed rescue may be invented from the killed ctl process. The writer
client may end by signal during the later normal retry; record its exit privately.
No repeated interruption is allowed by this recipe.

Let the controller's ordinary retry finish without another stop request. Observe
with a single bounded Kubernetes wait, then read the final objects:

```sh
kubectl -n "$PROOF_NS" wait agentsession/"$PROOF_HOST" --for=jsonpath='{.status.codexRemoteStop.phase}'=Complete --timeout=10m
kubectl -n "$PROOF_NS" wait agentsession/"$PROOF_HOST" --for=condition=PodReady --timeout=5m
agent-run show "$PROOF_HOST" --json --once > "$PROOF_DIR/after.json"
kubectl -n "$PROOF_NS" get agentsession "$PROOF_HOST" -o json > "$PROOF_DIR/session-after.json"
kubectl -n "$PROOF_NS" get pod "$PROOF_HOST" -o json > "$PROOF_DIR/pod-after.json"
kubectl -n "$PROOF_NS" get pvc "home-$PROOF_HOST" -o json > "$PROOF_DIR/home-after.json"
python3 -I scripts/proofs/op877-evidence.py --directory "$PROOF_DIR" --stage after --qualified-digest "$PROOF_DIGEST"
```

Require exactly one new pod UID, same Session and HOME UID, a matching operation
receipt and completed rescue persisted before the old-pod delete, ordinary grace,
no overlap of writers, and no HOME/finalizer deletion. API audit plus bounded
operator events and helper observations establish ordering; final snapshots
alone do not. If audit cannot establish order, proof remains unconfirmed. Tom's
phone must show the pending words during the wait, then the retained computer
and history afterward. Do not claim a native thread automatically reattached.

Any missing receipt, false Running, original pod reuse, changed HOME, unexpected
same-name pod, missing rescue order, duplicate executor or timeout is a fail or
unconfirmed proof. Preserve evidence and checkpoint before authorized recovery.
Do not clear status or delete a pod to turn a failing test green.

### 10.2 Additional proof gates

On a separately authorized old-image disposable fixture (not added to the
stop-name list in breach of section 7.2), run the same initial object reads,
the plain `/usr/local/bin/agentd version`, `agent-run suspend` and `agent-run show`.
The optional JSON-format probe is expected to fail on the three old releases;
capture that exit as an expected test result, not a `set -e` success prerequisite.
Require no valid capability field, legacy suspend/rescue and no new operation.
Envtest also covers failed/unrecognised version answers taking the legacy command (J28). The proof
custodian checks its completed rescue before any normal cleanup; receipt absence
must not make this fixture unsuspendable. Do not run the interruption helper there.

Operator/agentd restart and node-loss permutations are first covered by section
8. Do not kill a node or the shared operator for this live proof. A real manual
recovery needs its own incident authority and measured node/container-exit
facts. An ended-pod proof first captures uncached source pod/Node/Lease snapshots,
checks executorNodeLive with its fresh bound Lease and strict termination of
every container, then
observes the controller's termination record, ordinary removal, capable hold and
successful rescue before Complete (J23/J24). No status ACK is needed for that
machine-evidence route. Exercise flag removal only in a separately authorized
fixture: the same existing capable pod still receives the bound stop (J21), and
the later recovery hold is built from the record (J27). Do not mutate a real
coordinator's setting for proof.

For S1, the later authorized fixture may place a harmless bounded `agentd` shim
in its own HOME that returns a deliberately different version; keep this private
and remove it afterward. Require protected-path probe/stop audit records and a
real stop receipt, not the shim's bytes. Never let the shim simulate success for
cleanup. G-068-01's exact environment/config and adversarial Git/report-producer
checks must already have passed before this live proof. The mutable interruption helper is observation-only and never
an operator-trusted receipt producer.

For recovery-hold image evidence, capture the original capability imageDigest,
the operation's identical recoveryImageDigest, the actual hold spec image and
the hold's own successful JSON capability confirmation before admission. A
template rollback cannot change any of them. Unpullable-digest and failed-hold
probe tests are first fake-registry/fake-exec envtests J35/J36; do not unpublish
an image or break a registry for a live test. A later authorized live recovery
must visibly remain pending with the stated reason on either failure. No
incapable ordinary hold substitutes for it and no missing rescue becomes Complete.
J35/J36 also assert false-admission ordinary removal while preserving the operation;
owner-approved replacement remains pending under Q-068-03, not a proof shortcut.
J46/J47 are API-server admission tests before any live ACK use; J48 proves the
visible digest-repair exit without inventing a successful unbound stop.

An ended-pod incident records Node and Lease resourceVersions/renewal times as
well as strict container status, and repeats executorNodeLive at removal. The
J39/J40 incomplete-status cases and J41 corrupt binding need the section 5
incident/repair handoff; do not create either state on a real host for this proof.

For unexpected absence without positive termination evidence, the human path's
exact status write is a resourceVersion-tested JSON patch of only
recoveryAck, prepared privately from the incident, then:

```sh
kubectl -n "$PROOF_NS" patch agentsession "$PROOF_HOST" --subresource=status --type=json --patch-file "$PROOF_DIR/recovery-ack.patch.json"
agent-run show "$PROOF_HOST" -o json > "$PROOF_DIR/recovery-observed.json"
```

The incident actor first verifies the section 7.1 access/admission gate under
its own identity. The automated snapshot checker covers the interrupted-stop
path. Keep the incident ACK and its proof private for the separately authorized
manual recovery. The patch file must start with `test` operations for resourceVersion and every
bound identity, followed by one `add` of the appropriate acknowledgement. It may contain no phase,
receipt, rescue or deletion edit. Pass only after the original-HOME hold has its
successful rescue, is removed normally, and Complete is observed. Forged/stale
identity cases belong in envtest, never experiments against a real lost writer.

Qualify the real-kernel points inherited from c1 with reviewed bounded fixtures:
whole-thread-group pidfd readiness, multi-thread SIGSTOP, grace-born descendants,
tini reaping, same-pod restart fence persistence including runtime-dir loss, and
pod-delete time. A D-state writer that cannot be made safely on a disposable host
stays an explicit unproved limit; never manufacture storage failure on a shared
node. Raw exec after final inventory remains outside the supported-writer fence,
as the source's process scan and returned stop report alone cannot prevent it.
([codex_remote_processes.go:255–289,568–592][final-inventory])

End only with the proof story's separately authorized supported suspend and
cleanup after completed rescue, or a recorded pending-recovery handoff. No
force-delete command appears here. Installed proof is not Tom's acceptance of
OP858's coordinator host, phone thread or custody transfer.

## 11. Build slices, sizes and stop gates

Execute these as serial ready stories under OP877. Sizes are source-work
estimates, not permission or a promise about provider behavior. Give each a
seven-field tracker record, budget and exact-head cross-family review. Split a
slice that exceeds one session. All local Go commands use GOMAXPROCS=2,
`nice -n 19` and `-p 2`; one suite at a time, no timing stress loops.

| Slice | Size / estimate | Deliverable and acceptance boundary |
| --- | --- | --- |
| A Protocol and schema | M, 4–6 hours; split API and agent work if needed | Opt-in version JSON and explicit capability, unchanged plain output, reserved installer minimum with no release assigned, protected exec and Git paths for G-068-01, durable capability and digest binding, operation-bound receipt and request, unbound refusal, construction-bound naming, bounded API types and root/status removal latches, generated deepcopy and CRD, and cost and validation tests. Source delivery only. |
| B Reconcile and guards | L, 6–10 hours, split before pickup | Durable operation writes, acknowledgement, retry, exact target removal branch, generation boundary, ensure/archive/finalizer fences, Complete HOME binding, ordinary/empty hold behavior. Implement J1–J16/J19/J21–J26/J28–J30/J32–J34/J37–J43/J48 and old-host regression checks. Remains inactive until all pieces/review are ready. |
| C Manual recovery | M, 4–6 hours | Chosen-identity ACK validation/audit contract, same-HOME recovery holds, lost-hold binding/admission, verified-ended source/hold recovery and J17/J18/J20/J27/J31/J35/J36/J45–J47. Q-068-03 leaves permanent-image incident replacement undecided; no implementation of that exception without owner ruling. Exact proposed admission policy requires separate owner approval. Q-068-01 gates first use, not the independent source checks. No new credential or permission. |
| D Phone wording and proof preparation | S/M, 2–4 hours | Plain pending/rescue messages through show/API/phone detail, reviewed proof-only helper, private evidence checks and exact procedure validated against build output. No live run. |
| E Cross-family review and source delivery | M, 2–4 hours | Review exact integrated head, mutate new guards, required CI green, layout check, schema copy PR prepared before operator pin. Coordinator arranges model family. Source merge alone closes no installed gate. |
| F Authorized install and disposable proof | M, 2–4 hours plus explicit uncertainty | Separate install story and owner decision; schema first, every replica compatible, empty-list upgrade, section 7.2 exact-digest capability/minimum gate on every naming/template change, named disposable fixture only, section 10 proof. No production coordinator until OP877's full acceptance is closed. |

Slice B carry-over from the slice A review:

- Check old strict clients before records appear in status. Exercise the
  whole-status views, including `agent-run show --json`.
- Handle a stray record on an otherwise eligible remote Codex host whose
  status carries contradictory private-history evidence. Cleanup of an
  immutably ineligible Session is available. A mutable status-only exception
  would let a status writer bypass the active record latch.

### Slice B2 source handling of the B1 review carry-overs

| Finding | B2 handling |
| --- | --- |
| Backoff survives a new suspend | Key the qualification delay by pod UID and Session generation. The durable operation still uses its own attempt time. |
| Fence generation and commit clear lacked tests | Envtests cover a stale suspend snapshot after resume and verify that an acknowledged commit clears the matching backoff entry. |
| Phase can go stale on early return | An active operation publishes current desired phase and PodReady=False even when the fresh target read fails. |
| Reason list and condition wording | Section 6 lists the bounded reasons used by the operator. |
| Old pruned-commit fixture | The pre-commit test uses a real resource-version conflict. The B1 synthetic acknowledgement tests model response/readback disagreement. Supported CRD validation requires the complete removal decision. |
| Capability-only pod loss | An uncached absent pod with capability alone has no admitted bound stop. Preserve the capability slot and original HOME until a replacement is qualified. If the qualified pod is still present and positively ended, record its operation before entering verified-exit recovery. An active operation still requires its own writer-exit evidence. |
| Stray records | Clear records only on immutably ineligible Sessions after a fresh read. A record contradicting an eligible host's construction or private-history status stays fenced. |
| Rollback target | Section 7 requires a B2-compatible revision once B2 has written a later phase. |
| Observed pod status | Refresh pod name, node and revision from the confirmed target. Clear them when the target is absent or conflicting. Slice D owns the phone detail. |
| Named ordinary hold | Qualify before dispatching a stop-bearing rescue. A suspended ordinary hold must rescue successfully to finish, including the empty-HOME verdict. Qualification refusals keep its existing D-62 archive clock. An untouched hold retains D-55's resume shortcut. ([agentd rescue gate][agentd-rescue-gate]) |
| Legacy delete fence | An uncached identity and generation check retains an active operation and the still-qualified original. Only the operation lane consumes its receipt and rescue. The verified-ended source path in section 5.1 has its own exit-evidence guard. |

The coordinator accepted the older-image named ordinary-hold behavior
(OP1092, 2026-12-13) under section 2 and carry-over (j). On the successful legacy
archive route the named hold carries the `codex-stop-home-uid` annotation and
execs `agentd version --format=json` first, then `agentd ctl rescue --stop-agent`.
Transient target read mismatches can surface the B1 diagnostics
`CodexStopBindingConflict` or `CodexStopTargetReadUnavailable`. Main sent one
legacy rescue exec. With the default empty list the ordinary hold still sends
exactly one legacy rescue exec and has no HOME UID annotation.
An older-image named ordinary hold also gets an uncached HOME claim read at
build time. A failed or mismatched read prevents construction and sets ordinary
`RemovalBlocked` with “the pod's original HOME claim could not be confirmed”.
Qualification rereads after one second when the Session changes.

B2 covers J5–J8, J10–J13, J19, J23, J24, J26, J32 and J38–J40. Its
verified-ended original source path builds a hold on the saved image and
original HOME, with its own probe and admitted rescue. J13, J39 and J40
exercise the retained state without a chosen admission actor. Slice C owns
accepting ACKs, verified-ended replacement holds and operator paths that
depend on those actions. Section 5.3's owner decision batch and missing-clock
exception still require the later retention visibility delivery.

### Slice C source handling

- J11 preserves a consistent removal decision when another pod occupies its
  name. The CRD also prevents discarding a committed decision while its
  completed rescue reference still matches. A valid decision with missing or
  inconsistent rescue can still require recovery. An invalid decision reports
  CodexStopBindingConflict and has no automatic exit.
- The source ACK enters RecoveryHold only after the controller confirms the
  original HOME and pod-name absence. The source ACK stays in the operation
  through Complete. A lost hold needs its own bound ACK or recorded termination
  evidence. The Session condition and event identify the accepted actor and
  target. The incident reference stays in protected status until the slot is
  consumed or replaced.
- An unpullable image stays with the bound, unadmitted hold so kubelet can
  retry the saved digest in place. A failed probe or unmappable image ID keeps
  the hold for retry with backoff. A different valid pullable digest records an
  ordinary removal decision for that exact unadmitted hold in Session status. The status
  resourceVersion orders that decision and writer admission. After ordinary
  removal, recovery waits on image repair with the original evidence and saved
  digest retained. Q-068-03 still holds incident replacement.
- The [proposed acknowledgement admission policy and binding](068-codex-stop-ack-policy.proposed.yaml)
  live beside this design, outside installation and manifest-copy inputs.
  The policy and controller both ship with the actor unset. Q-068-01 holds
  the actor, approval of the rule and installation. The named actor in envtest
  exists only in the test fixture.

### Slice D source handling

- A Complete operation retains its accepted ACK for audit. Status for a later
  unverified pod exit ignores that ACK. A refused ACK identifies the current
  obstruction, including an unset incident identity, a different actor, the
  acknowledged source or hold still present, or a different pod at its name.
- Recovery-hold retry delay grows across consecutive failures for the same
  operation and hold pod, including when the failure reason or requested mode
  changes. It starts at 5 seconds and caps at 5 minutes. A confirmed binding,
  admission, termination or removal decision advances the hold and resets its
  delay. The operator keeps the retry schedule in memory.
- Section 10's commands and private snapshot checks were prepared at source.
  The disposable-host run, installed versions, audit ordering and phone
  acceptance remain separate evidence.

[agentd-rescue-gate]: ../../../../internal/agentd/rescue.go#L62-L70

Installation carry-over from slice A:

- A-ops owns J44, the required haynes-ops installer check and its trusted CI
  evidence for the exact candidate digest, including Renovate image bumps.
  Set the installer minimum to the first complete release.
- Before installation, run released 2.103.0, 2.104.0 and 2.109.0 agentd binaries
  to prove historical version handling and their unnamed empty-HOME rescues.
  Run the released 2.109.0 controller decoder against the new rescue report.

Required CI must pass on the final source head. The coordinator arranges
another-model-family review before any merge.

## 12. Owner-only open questions

These questions are recorded for the coordinator; this worker does not ask Tom.
No answer is assumed, and no pending question authorizes an installation.

- **Q-068-01 — Will you confirm a missing computer's processes have stopped
  yourself, using your administrator login, or approve a new narrow right for
  one named account to record that confirmation?** Recommendation: use Tom's own
  administrator login for the first incident, after verifying its access. Giving
  a named account that right is a separate access decision with its own review;
  this design takes neither choice. The live RBAC read found no existing session
  or workbench custodian right; infrastructure wildcard accounts are not a route
  to borrow. Either choice still needs verified exit evidence and a successful
  save of the original files in the recovery hold. **Whichever identity you
  choose, will you also approve the admission rule in section 7.1 that lets
  only that one identity add the confirmation, lets the operator keep it or
  remove a used confirmation, and lets nobody change it?** This is a
  third required element, a separate security-policy approval, including when
  Tom uses his administrator login. Recommend the exact fail-closed rule above;
  this design neither approves nor installs it. Hold first manual use until
  the owner decides identity and policy, and effective enforcement is verified.
  A faulty matching expression can stop all session updates in the namespace,
  including heartbeats and the operator's recovery writes; policy repair would
  be needed before work can continue (section 7.1).
  An admitted but unusable ACK cannot be replaced in its bound slot. Set both
  actor values from one reviewed source and record the ACK only after the source
  pod is gone. The resourceVersion and spec checks are no-ops on `/status` and
  do not enforce section 5.2's caller precondition. The operator identity can
  still write `terminated` or `recoveryHoldTerminated` and open the hold route
  without a human ACK.
- **Q-068-02 — Which disposable host and disruption may prove this?**
  Recommendation: a newly authorized ordinary host with no real work, qualified
  agent image, bounded sleeping writer and one interrupted ctl stop. Approve the
  exact host, pins, retained HOME and cleanup in a separate proof story. Do not
  use the future coordinator as its own first recovery test.

- **Q-068-03 — If this recovery's saved image is gone for good or cannot pass
  its check, will you approve one replacement image for this incident?** You get
  a way to save the original files and finish recovery instead of waiting for an
  image that cannot work. You risk a different program interpreting and saving
  those files differently. Recommend an incident-specific approval of the exact
  replacement digest after the installer check, retaining the old/new identity
  and approval in the incident. Its own check and successful save are still
  required. The immutable record would need a separately reviewed, audited
  repair/migration; this is an open choice, not an approved replacement rule.
  Hold replacement while unanswered; a false-admission hold can still be removed
  safely without completing recovery (J35/J36).

- **Q-068-04 — If a capable computer's exact image cannot be identified, who
  will you appoint to repair it, and which record or reviewed code may they
  change?** Recommend one named incident responder, a precise registry-record
  restoration or reviewed image-resolver fix, and proof that the result names
  the same actual image. The operator alone then records the confirmed
  capability; the responder cannot invent or directly set that binding. If
  proof is impossible, any image migration needs a separate incident approval
  preserving the files and rescue checks. This lets stopping continue after a
  bounded repair; a wrong mapping risks using the wrong recovery program.
  Identity, target, write authority and any migration remain pending. No generic
  custodian right is assumed (section 5.5/J48).

The conservative replacement cost and named-only compatibility rules are proposed
engineering decisions for review in ADR-031. They do not request broader access.
OP858's existing owner questions and its host installation/custody gates remain
with that story.

[agent-stop]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/codex_remote_stop.go#L172-L239
[freeze]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/codex_remote_processes.go#L387-L425
[agent-rescue]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/rescue.go#L49-L66
[reconcile]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L584-L888
[ensure]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L1395-L1434
[conditions]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L1767-L1801
[phase]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L1898-L2009
[m4-test]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/codex_remote_stop_resume_test.go#L18-L80
[names]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/codexworkbench/remote_stop.go#L13-L48
[decision]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/codex_remote_stop.go#L14-L39
[agent-decision]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/codex_remote_stop.go#L27-L46
[private-history]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/private_history.go#L34-L46
[cache]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L845-L1058
[status-update]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L805-L815
[ack]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/private_history.go#L63-L98
[heartbeat]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/apiserver/heartbeat.go#L155-L175
[status-type]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/api/v1alpha1/agentsession_types.go#L915-L947
[stop-type]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/protocol/rescue.go#L131-L143
[decode]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/rescue.go#L207-L223
[final-inventory]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/codex_remote_processes.go#L255-L592
[record]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L1018-L1105
[verdict]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/rescue.go#L261-L386
[rescue-predicates]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/rescue.go#L520-L536
[pod-guard]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/guard.go#L75-L365
[volume-guard]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/guard.go#L41-L345
[retry]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L95-L96
[hold]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/pod.go#L303-L315
[hold-supervisor]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/codex_remote_processes.go#L173-L227
[hold-command]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/cmd/agentd/main.go#L331-L347
[show-conditions]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentrun/sessions.go#L386-L389
[resume-text]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentrun/lifecycle.go#L89-L112
[removal-latches]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/api/v1alpha1/agentsession_types.go#L807-L814
[root-latches]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/api/v1alpha1/agentsession_types.go#L2210-L2217
[version-command]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/cmd/agentd/main.go#L217-L223
[version-format]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/version/version.go#L34-L71
[hold-create]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L988-L1014
[archive-hold]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L1227-L1230
[retry-hold-create]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/rescue_retry.go#L193-L214
[rescue-timeout]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/rescue.go#L63-L65
[busy-lock]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/codex_remote_stop.go#L145-L160
[terminated-check]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/workspace_stop.go#L123-L202
[pod-shape]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/pod.go#L583-L595
[status-writers]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/reconciler.go#L1024-L1044
[directory-status]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/sessiondirectory/store.go#L267-L275
[drain-callers]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/drain.go#L62-L72
[shared-caller]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/workspace_lifecycle.go#L316-L322
[task-caller]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/terminal_task_reclaim.go#L194-L199
[k8s-pod-gc]: https://v1-35.docs.kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#garbage-collection-of-pods
[k8s-shutdown]: https://v1-35.docs.kubernetes.io/docs/concepts/cluster-administration/node-shutdown/#graceful-node-shutdown
[k8s-nongraceful]: https://v1-35.docs.kubernetes.io/docs/concepts/cluster-administration/node-shutdown/#non-graceful-node-shutdown

[exec-rescue]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/rescue.go#L30-L108
[exec-route]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/podexec/podexec.go#L65-L86
[image-path]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/images/agent/Dockerfile#L502-L518
[root-security]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/pod.go#L528-L635
[owned-root]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/owned_root.go#L30-L41
[owned-control]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/owned_native_control.go#L61-L66
[report-stdout]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/cmd/agentd/main.go#L907-L914
[rescue-git]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/clone.go#L189-L202
[rescue-git-direct]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/rescue.go#L368-L474
[runner-lookup]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/runner.go#L119-L134
[strict-version]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/codexhostpool/select.go#L517-L546
[status-version]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/status.go#L50-L58
[version-stamps]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/.github/workflows/publish-agent.yml#L155-L254
[node-live]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/workspace_stop.go#L64-L110
[never-started]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/controller/guard.go#L154-L170
[api-group]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/api/v1alpha1/groupversion_info.go#L24-L24
[old103-command]: https://github.com/thaynes43/dev-env/blob/3cb7bc19c2e358ae86e42e18a838e3a9bd4bd227/cmd/agentd/main.go#L217-L223
[old103-format]: https://github.com/thaynes43/dev-env/blob/3cb7bc19c2e358ae86e42e18a838e3a9bd4bd227/internal/version/version.go#L34-L71
[old104-command]: https://github.com/thaynes43/dev-env/blob/fc895515aa00c2e5b277458f72059827ed08fa89/cmd/agentd/main.go#L217-L223
[old104-format]: https://github.com/thaynes43/dev-env/blob/fc895515aa00c2e5b277458f72059827ed08fa89/internal/version/version.go#L34-L71
[old109-command]: https://github.com/thaynes43/dev-env/blob/4576341cafd2b68eb436deb6598c5ffe6b4cb90a/cmd/agentd/main.go#L217-L223
[old109-format]: https://github.com/thaynes43/dev-env/blob/4576341cafd2b68eb436deb6598c5ffe6b4cb90a/internal/version/version.go#L34-L71
[runtime-lookup]: https://github.com/opencontainers/runc/blob/v1.3.3/libcontainer/setns_init_linux.go#L115-L157
[image-entrypoint]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/images/agent/Dockerfile#L529-L535
[k8s-admission]: https://v1-35.docs.kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/#matching-requests-matchconditions
[git-rescue-config]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/rescue.go#L307-L515
[git-policy]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/clone.go#L19-L202
[project-git-policy]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/projects.go#L248-L255
[git-runner-env]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/agentd/runner.go#L127-L148
[api-decision-status]: https://github.com/thaynes43/dev-env/blob/ffb6af5ce118b243c5c6820c235f104f4159c08b/internal/apiserver/decisions.go#L163-L176
[git-config-doc]: https://git-scm.com/docs/git-config
[git-env-doc]: https://git-scm.com/docs/git#Documentation/git.txt-codeGITCONFIGGLOBALcode
