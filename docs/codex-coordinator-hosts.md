# Two Codex computer links and session coordination

**Scope corrected 2026-10-10; runtime acceptance remains open.**
[ADR-003](../.agents/sagas/distributed-dev-env/adrs/003-session-coordination-private-repositories.md)
keeps distinct hosts, private enrollment and one refresh owner while removing
shared Git. Both links discover common rules, tasks and authorized prior context.
Native chats execute on their selected host; only explicit managed dispatch
creates another worker pod.

```mermaid
flowchart TB
    Tom["Tom selects a computer link"] --> A["Host A: private Codex state and local repos"]
    Tom --> B["Host B: private Codex state and local repos"]
    A --> API["Operator and coordination API"]
    B --> API
    API --> Context["Common rules, task claims, messages and permitted history"]
    API --> Worker["Managed Claude or Codex task: own local worktree"]
    Keeper["Keeper: sole refresh owner"] --> Auth["Access-only projection"]
    Auth --> A
    Auth --> B
    Auth --> Worker
```

## What the first test will establish

Two independent links, real credential adoption, loaded rules, fresh local task
starts, actual execution placement, peer discovery/message and a stopped-session
history read. A budget test is a finite explicit campaign; it does not turn all
unrelated future host conversations into one permanent task. Integrate task/thread
identities and owned stop before claiming complete campaign enforcement.

The last isolated native fixture failed and remains retained. No replacement or
fourth storage attempt is authorized by this scope document. Source tests do not
prove native startup, renewal, interrupted recovery or phone delivery. Publish
actual commands after the supported route passes.

## Room on an ordinary reusable host

[DESIGN-070](../.agents/sagas/distributed-dev-env/designs/070-codex-host-capacity.md)
and proposed ADR-032 add a bounded capacity route (source only; installation and
phone acceptance are separate). Reuse remains first. A fresh report from the
present pod marks a host `host_full` when its agent container has less than
1 GiB **or** less than 20% memory remaining. Agentd reads its own finite cgroup
v2 working set (`memory.current` minus `inactive_file` in `memory.stat`,
floored at zero) and limit, without exec, process inspection or native thread polling.
Missing, stale, unlimited or unmeasurable memory keeps the existing reuse rule.
It is an admission estimate: tools and phone turns can allocate after the sample.

If another suitable host has room, selection uses it. Otherwise it can answer
`create` with reason `host_full`. Default selection still produces `host_busy` for a launch lease;
it is not a count of live threads. An explicit fresh request skips reuse without
acquiring or clearing that existing host's lease. All hands-off, protected, reserved-name and
workbench-account exclusions remain. No host is stopped to make room.

For an older host that cannot report memory, Tom's account or an existing
trusted client may explicitly request a new ordinary host:

```sh
agent-run codex-host select --repo dev-env --profile dev --fresh-host --check
agent-run dev-env --agent codex --interactive --profile dev --size L --fresh-host
```

The first command only checks. The second creates only after the API rechecks
selection and bounds. `--fresh-host` requires the selection route to be enabled;
it refuses an old/disabled route. It is accepted only for a new Codex interactive
host, never for restore, local or task mode. **No v2 session pod, including a workbench
session, may request it.** Trusted-client callers retain their existing Codex
host creation authority; this class includes the v1 service account. It records `codex-host-create-reason=fresh_host` and
the authenticated requester as operator-owned session annotations. It neither
copies pairing nor changes the reusable host; pairing a new host remains the
owner's action.

Ordinary capacity is bounded to two retained hosts per resolved profile, including
suspended, failed, rescue-blocked, unresolved-account and pending hosts; only
reserved, workbench, hands-off and protected hosts stay outside the
pool. Archived records do not occupy a slot. The existing running fleet cap also
applies, and pending creates count before their first status update. Default
selection still allows one running host per profile; only full/fresh intent may
expand to the second. The API enforces these bounds even for direct create
clients. With selection off, direct ordinary create still has the fixed profile
and fleet bounds; fresh intent is refused.

An operator ConfigMap in the configured policy namespace counts reservations
across replicas. A pending or unconfirmed create counts toward both the profile
bound and the running fleet cap. An unconfirmed create has no expiry. When
reservations fill the fleet cap, counted creates and resumes are refused across
all profiles. A later admission reclaims an unconfirmed reservation
only after observing the exact created attempt. If no such object can be proved,
report that occupied slot for owner review. There is no reset based on age or
unproved absence; do not edit the reservation or retry by another route. Rescue
restore skips reuse selection but keeps the fixed profile and fleet bounds.
A missing, forbidden or malformed ledger refuses counted create/resume with
`capacity_ledger_unavailable`; reuse and report continue. This also blocks Codex
rescue restore. GitOps ships the ledger empty with no `pending` key and the
IfNotPresent/prune-disabled annotations so reconciliation cannot reset it.
Installation requires the GitOps CRD copy and `get`/`update` RBAC on that one name;
this source PR changes neither the deployment nor haynes-ops. Legacy show/list/fleet and select
responses gain no fields; new reason values use the existing `reason` key.

## Open, request and continue work

Open the project on host A or B. The project provides a repository map and rules;
its files are local. The coordinator first discovers existing task claims and
reads authorized context. It may request managed work with a fresh pinned source
and rule snapshot. The API is a lifecycle/coordination service, not a reasoning agent.

Selecting B does not transfer A’s conversation or active task ownership. Use
attributed messages to coordinate, and verify the previous executor stopped before
an explicit handoff. Restore committed/rescued Git work into B’s own worktree.
Reading A’s retained context must work without resuming A; exact native-thread
import is a separate capability. Archive must preserve history before home deletion.

The existing direct-child coordinator mutation policy below remains a restricted
source contract. Add authorized peer metadata/history reads separately; fleet
visibility must not silently confer fleet-wide session control. The initial task
launcher restrictions describe the managed pilot, not a requirement that all native
host implementation use a shared filesystem.

## Persistent host and login

The first test uses two separate GitOps StatefulSets, one replica each, on worker
nodes. `OnDelete` update strategy preserves active conversations when image or
config declarations change. Each host has a retained RWO home, a stable
StatefulSet-derived hostname, private `CODEX_HOME`, installation ID, SQLite state
and control socket. All containers and init containers have CPU and memory
requests and limits. Each host has its own repo cache and task worktrees, with
common rules and authorized context supplied through the platform.

The agent image pins the Codex 0.177.3 persistent daemon. Its
[audit](codex-177-upgrade-audit.md) records the refresh review, retained-host
replacement and offline test evidence. Before startup, preserve
its settings while setting `updater.autoUpdateEnabled=false`; verify CLI and
managed app-server versions before pairing. Display names derive from the stable
hostname. Pairing is a separate authenticated owner action for each host, with
challenge material kept out of logs/events/git. A replacement mounts that same
host's home; it never copies enrollment from its peer or v1.

Account login and computer pairing are separate:

```mermaid
flowchart LR
    L[Browser account login code] --> K[Keeper obtains Codex credentials]
    K --> R[Keeper ready]
    A[Host A computer pairing code] --> PA[PC or phone connects to host A]
    B[Host B computer pairing code] --> PB[PC or phone connects to host B]
```

The account login code belongs on the browser verification page. Each computer
pairing code belongs in the controlling client's remote-connections flow. A
successful keeper login does not create a computer link. The fresh keeper login
passed on 2026-10-09 America/New_York; v2 computer pairing remains pending.

The keeper supplies access-only authentication. The intended contract is to
follow new generations without restarting a busy daemon. Pinned native Codex
can cache authentication; writing a new projection alone does not prove live
adoption or immediate revocation. Actual generation adoption remains an
acceptance gate, and an invented reload RPC cannot satisfy it. Missing or expired
access blocks admission where the supervisor can verify it and reports renewal.
First sign-in, immediate one-shot refresh and
two-host propagation follow the
[keeper authentication contract](keeper-codex-auth.md). Native shutdown is a host
operation, not proof that a managed task writer stopped.

Before a planned replacement, inspect the host's actual active turns and wait
for its coordinator conversations to become idle. Do not infer idle from a
process being quiet or a remote link being disconnected. Automatic busy-host
drain and native tool forwarding are not part of this first route.

### Startup that needs review

The supervisor reports `NeedsReview` with the retained lifecycle phase when the
daemon is positively absent but its private receipt is `Attempting`, `Confirmed`
or `Stopping`. These phases mean an earlier start or stop lacks complete evidence.
A live daemon also reports `NeedsReview` unless its receipt is `Confirmed` for
the exact current Pod and process identity. A successful start command followed
by an incomplete readiness probe retains `Attempting`; later observation does
not invent the missing lifecycle proof. A malformed or unreadable receipt reports
`Unknown`. Neither state authorizes another native start, even after a pod
replacement. Positive absence with a missing receipt or verified `Stopped`
receipt is distinct from an interrupted operation.

Review the private `codex-host-start-intent.json` in agentd's state directory and
preserve its original bytes. Match the recorded Pod UID, process boot/start identity,
native version and host workspace to the intended host. Check the live pod and
daemon through the passive status path; a disconnected computer entry, missing PID
or unavailable pod is insufficient stop evidence. Keep its retained provider home
and conversation state intact.

The supported stop path requires the original confirmed daemon in its current
pod, observed idle turns, an explicitly declared shutdown, the matching native
`stopped` acknowledgment and fresh positive absence within the shutdown budget.
Only this path writes `Stopped` and permits a later cold start. Already-absent
history without that receipt has no implemented reset route. It remains stopped
for an explicit recovery design with independently verified fencing; do not delete
the receipt, invent `Stopped`, clear rendezvous files or automatically retry.
Unplanned-loss recovery remains an acceptance gate separate from a clean idle
host replacement.

### Retained client upgrade

<a id="single-predecessor-client-upgrade"></a>

The 0.177.3 agent image accepts receipts written by 0.160.1 and 0.169.1 with the same
phase/binding checks as current receipts. A Stopped receipt still permits start;
Preparing, Attempting, Confirming, Confirmed and Stopping retain their existing
review requirements. Other versions, malformed receipts and mismatched bindings
remain Unknown. A version change supplies no new stop evidence.

Native start preserves the existing managed package. Only after the existing
inspector proves every native host process absent, agentd may replace exactly
0.160.1 or 0.169.1 using the supported image CLI command
`app-server daemon update --from-cli --yes`. Native stages the complete local
package and changes its current selection, without touching sessions, login or
history. agentd rechecks absence and the exact selected version. Package work
preserves the old lifecycle receipt bytes; the usual start then writes its own
durable Attempting and, after readiness, Confirmed receipt. Failed replacement
never erases or invents lifecycle evidence. An interrupted start still needs review.
Remote-mode sessions use the same package path after their own absence check;
a live old daemon is never upgraded in place by this supervisor.

The image job tests both synthetic predecessor Stopped receipt and package
layouts with real 0.177.3 startup and local stop, with enrollment suppressed.
Live pairing and keeper-generation adoption remain runtime gates.
[Upgrade audit](codex-177-upgrade-audit.md)

#### Missing managed package selection after a launch

A partial restore can leave launch artifacts in `$CODEX_HOME/app-server-daemon/`
with neither package selection present. A persistent host reports
`retained Codex host state is unknown or incompatible`. A remote-mode supervisor
backs off with `the Codex daemon state is unknown or incompatible`. Agentd
refuses because native 0.177.3 can recreate the selection and start, and these
files mark the HOME as previously launched.

Before any manual cleanup, verify the rescue, stop the host and its supervisor,
and independently confirm that every native daemon and updater is absent.
Confirm that both `packages/app-server-daemon/current` and
`packages/standalone/current` are missing. A broken selection or unresolved stop
needs its own recovery. For a confirmed missing selection, move only the stale
`daemon.stderr.log`, `daemon-updater.stderr.log`, `app-server.stderr.log` and
`app-server-updater.stderr.log` files that exist into private recovery storage.
For persistent hosts, also move any of the four matching PID files
(`daemon.pid`, `daemon-updater.pid`, `app-server.pid` and `app-server-updater.pid`)
whose processes are verified absent. Preserve the lifecycle receipt, settings,
auth and history. Resume through the normal agentd start path.

## Management identity

Each host gets a dedicated ServiceAccount with `automountServiceAccountToken=false`,
no Kubernetes RoleBinding, a pod-bound short-lived `dev-env-operator` audience
projection and the operator's public CA. Do not add hosts to the current trusted
`Clients` allowlist: that class can manage other sessions and global inventory.

A separately configured, default-disabled coordinator class verifies the live
host Pod UID, ServiceAccount and declared host identity. Its creation policy
allows explicit declared projects/repositories, Claude or Codex task mode,
the reviewed `dev` executor profile and S/M sizes. Empty/full/ops profiles,
caller/name/lane overrides, remote/local modes and arbitrary template overlays
are refused. The API derives parent identity from the authenticated host.

List/show/log/message/suspend/resume/reap are limited to direct child sessions
whose parent is that host's namespace/ServiceAccount identity. Mutations and exec
recheck the live child's UID. Because Kubernetes exec addresses a pod by name,
coordinator log/message calls also carry expected Pod and Session UIDs that
agentd checks inside the target before accessing private state. An older agentd
that cannot enforce this check refuses the call. Filtering with `mine=true` is
not authorization.
Global fleet/rescue/restore and grant creation/approval/release are unavailable
to this pilot host class. Existing human, trusted client and session policies
retain their current behavior.

Task pods use the existing accepted OPERATOR ServiceAccount and the explicit
`dev` profile; the profile limits credential mounts, not Kubernetes permissions.
This pilot does not claim that the executor has only Git access or silently
reduce v1 parity. Child sessions keep their existing self-service grant and
owner approval rules. The first acceptance launches at most two task fixtures;
this is a test bound, not a new global fleet cap.

## Launch an owner-interactive task

For a thread Tom drives on his phone, follow the
[owner-interactive Codex recipe](workflow-guide.md#start-an-owner-interactive-codex-task-on-a-paired-v2-host):

- Tom starts it from the phone, or an agent on the host uses the
  `codex --remote unix://…` TUI or `scripts/codex-clean-session.py`. From the v1
  pod or a workbench session, `agent-run thread start --agent codex --host <name>`
  does the same on a v2 host and reports when the thread has answered.
- `codex exec` and `codex queue` never give a phone-visible thread.
- Never pass `-s`, `-a`, `--approve-for-me` or `--full-auto`. Omit them, or pass
  `--dangerously-bypass-approvals-and-sandbox`. With the #487 requirements, a
  `workspace-write` or `read-only` request falls back to full access with approval
  `never`; before them it fell back to `read-only`, where every shell and MCP call
  fails.
- `agent-run rc fresh` needs v2.71 or later, `--enable-codex-rc-thread` and a
  qualified target. The flag was off live on 2026-11-09; enabling it is
  OpenProject #272 and needs Tom's approval.

## Provider and phone acceptance

On the operator-named workbench host, `agent-run thread start --coordinator`
requires a full model ID and explicit effort. Specify `medium` for
`gpt-6.1-sol`, or choose `low`, `medium`, `high`, `xhigh` or `max` for
`gpt-6.3-astra`. Follow the existing named host launch requirements in the
[launch profile guide](launch-profile-preflight.md).

Codex task launch needs native JSONL parsing and durable `thread.started` identity,
access-only admission, provider environment cleanup and native resume arguments.
Do not replay an unconfirmed first prompt to recover a missing ID. Preserve the
task's rule snapshot, worktree/index/Git operation and writer ownership on resume.
Claude retains its own native launcher and repository instruction discovery.

Persist coordinator instructions in its private config because detached daemon
startup does not forward arbitrary root `-c` overrides. Keep project trust and
repository fallbacks; compose supported task-rule injection once. Filesystem and
API guards remain effective even when an app thread supplies different instructions.

The pinned synchronous `request_user_input` route awaits an actual same-thread
answer. For Default mode, enable `features.default_mode_request_user_input=true`
only on these v2 test hosts. Ask one question at a time. An async `accepted`
receipt is emission, not proof of phone delivery. Acceptance needs an actionable
prompt visible on Tom's phone and the corresponding answer in the intended
thread on each independently paired host. Privileged approvals retain Q-16.

Test source freshness, both-provider rule identifiers, status, owner-safe resume,
two distinct computer links, access refresh, one-host replacement and the native
phone round trip before calling the workflow usable. Shared-Git issue #130 is superseded. Add peer metadata/context read scopes
separately from mutation rights; retain history independent of RWX. Actual
commands and link discovery will enter the quick start after these routes pass.

Pinned primary references:
[remote lifecycle](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/cli/src/remote_control_cmd.rs),
[native app threads](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/app-server/src/request_processors/thread_processor.rs),
[question handler](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/core/src/tools/handlers/request_user_input.rs)
and [question protocol tests](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/app-server/tests/suite/v2/request_user_input.rs).
