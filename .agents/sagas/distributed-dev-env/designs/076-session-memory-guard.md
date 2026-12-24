# DESIGN-076 | Keep a session alive when a tool runs out of memory

**Status** Proposed, 2026-12-24. [OP1482](https://work.haynesnetwork.com/work_packages/1482) · [ADR-038](../adrs/038-session-memory-guard.md)

At 14:32:47Z on 2026-12-24, a 24 GiB session lost all 63 container processes,
including agentd, tmux, the agent CLI and its other workers. Two samples
showed 11.7 GiB at 14:32:30Z and 24.0 GiB at 14:32:45Z, an average rise of
about 0.82 GiB/s. They cannot show the fastest burst. The kernel reported
22,699,600 kB of anonymous memory in a process named `MainThread`. The
allocation that hit the limit came from the agent CLI. Recovery took about
six minutes. The process name alone cannot identify the tool. This design
uses the incident evidence supplied by the coordinator and an inspection of
source and public documentation. [OP1475 notes 13731 and 13735](https://work.haynesnetwork.com/work_packages/1475/activity#activity-13731)

## 1. Mechanism

Ship an opt-in Linux watcher in `agentd run-agent`. Give it read-only
cgroup and process inputs and authority to signal one descendant of the
current session's provider CLI. Start with ordinary per-session task and
TUI pods. Codex native threads on shared hosts and tools running in
another container or pod are outside this ownership boundary.

| Option | Decision and reason |
| --- | --- |
| Watcher | Use one per live provider invocation in an enabled session. It reacts to actual resident pressure in the container and can spare the agent even when the agent made the last allocation. |
| Child cgroups | Drop this option. The [session pod builder](../../../../internal/controller/pod.go) runs UID 1000 with runtime-default seccomp, a read-only root, all capabilities dropped and no escalation. It provides neither a writable cgroup mount nor a delegated subtree. The runtime normally mounts cgroups read-only. Creating a child and moving tasks require mount and delegation rights the template does not supply. The container's populated cgroup would also need restructuring to distribute the memory controller to child cgroups. These are source and runtime contract conclusions. Verify the actual mount and read access in the later disposable proof. [containerd mount behavior](https://github.com/containerd/containerd/blob/v2.1.0/internal/cri/opts/spec_linux_opts.go) · [Linux cgroup delegation](https://docs.kernel.org/admin-guide/cgroup-v2.html#delegation) |
| Blanket launch limit | Decline. `RLIMIT_AS` counts virtual space and can reject `mmap` or automatic stack growth. Chromium's allocator, V8 in Node and the Go heap reserve address space ahead of use. `RLIMIT_DATA` limits the data segment and heap and also constrains some `mmap` calls on Linux. Both can make a healthy process fail allocation while the container has room, neither caps the sum of a browser tree, and inherited defaults would reach the provider or its normal tools. [Linux resource limits](https://man7.org/linux/man-pages/man2/getrlimit.2.html) · [Chromium PartitionAlloc](https://chromium.googlesource.com/chromium/src/+/refs/heads/main/base/allocator/partition_allocator/PartitionAlloc.md) · [V8 address reservation](https://v8.dev/blog/pointer-compression) · [Go heap reservations](https://go.dev/src/runtime/malloc.go) |
| Kubelet setting | Defer to Tom. Kubernetes 1.35 sets `memory.oom.group=1` for cgroup v2 containers by default. `singleProcessOOMKill: true` prevents the kubelet from setting it across the node. It would alter failure behavior for every household workload there and lets the kernel choose the victim, which can be the agent. [Kubernetes 1.35 kubelet configuration](https://v1-35.docs.kubernetes.io/docs/reference/config-api/kubelet-config.v1beta1/#kubelet-config-k8s-io-v1beta1-KubeletConfiguration) · [Kubernetes 1.35 source](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/kubelet/kuberuntime/kuberuntime_container_linux.go) |
| Protect individual tasks from kernel OOM | Decline. The kernel exempts tasks with `oom_score_adj=-1000` from group OOM kills. Lowering the value below its privileged floor requires `CAP_SYS_RESOURCE`, which the session container drops. Setting the exemption would require a security change and would still let the kernel kill the other unprotected workers together. [Linux OOM group exemption](https://docs.kernel.org/admin-guide/cgroup-v2.html#memory-interface-files) · [Linux OOM adjustment permissions](https://docs.kernel.org/filesystems/proc.html#proc-pid-oom-score-adj-adjust-the-oom-killer-score) |
| Combination | Keep tool-specific heap limits available to tool owners as a first line of defense and use the watcher as the backstop. Node's `--max-old-space-size` covers V8 old space, and Go's `GOMEMLIMIT` is a soft limit for Go-managed memory. Native buffers and browser children still need container headroom. Apply those knobs only to a workload with a measured budget. [Node CLI flags](https://nodejs.org/docs/latest-v24.x/api/cli.html#--max-old-space-sizesize-in-mib) · [Go memory limit](https://go.dev/doc/gc-guide#Memory_limit) |

The [image entrypoint](../../../../images/agent/Dockerfile) runs agentd under
tini. [StartAgent](../../../../internal/agentd/launch.go) starts a detached tmux
session with `agentd run-agent` in the pane. The tmux server can outlive its
launch client and be reparented, so a walk down from the daemon's PID alone
misses tool processes. [run-agent](../../../../internal/agentd/runagent.go)
starts the TUI or task CLI in its own process group and records PID plus start
ticks. The [login helper](../../../../internal/agentd/remote.go) has a separate
tmux session. The task wrapper waits for the CLI and records the result.
TUI exit records the exit and removes the PID receipt. The
[daemon](../../../../internal/agentd/daemon.go) reports those file changes in
status and keeps supervising. A grandchild exit is handled by its own parent.
The existing task timeout and shutdown signals cover a launch process group.
There is no generic per-child memory limit or process-memory watcher on these
launch paths. A container restart still follows the existing boot and resume
behavior.

## 2. Timing and CPU

Sample the container every 200 ms while the provider CLI is live. At 60%
working set or higher, read process measurements on the same tick.
Below 60%, read only the three cgroup files. Use one polling worker, bounded reads, no
shell commands, and no work backlog. Enumerate at most 256 process leaders
per tick. Per process, budget three small procfs reads for identity, memory
and membership. Check the executable identity of processes that reach the
size floor. Read `smaps_rollup` only for the single finalist after the cheap
checks pass.

At 100 leaders this is at most 1,500 small process reads/s during pressure
sampling. At an assumed 10 microseconds of CPU per open/read/close and
parse, that is about 15 ms of CPU/s (15 millicores). At 256 it is about
38 millicores. These are estimates, with the finalist walk and other
overhead additional. The build must measure the bounded scanner with fixture
data for 128 and 256 leaders. Budget 25 and 50 millicores respectively
during pressure sampling, below 2 millicores for cgroup-only sampling, and
50 ms wall time at the 99th percentile for inventory, selection and the
initial live lineage check. Use single-digit MiB of extra resident memory.
Give the finalist a separate 100 ms for `smaps_rollup` and the final checks
before SIGTERM. The kernel walks mappings and resident pages for that read.
If either deadline expires or the read finishes after cancellation, discard
the result. A kernel read already in progress can finish after its deadline.
The next tick never runs a second scan concurrently. If the proportional
memory read overruns twice for the same PID and start-ticks pair in an
episode, log one fixed line and skip that process until the episode resets.
Another process can still qualify.

Allow 200 ms to notice threshold crossing, 50 ms to choose, 100 ms to confirm
the finalist, 100 ms to wait after SIGTERM, 50 ms to revalidate before
SIGKILL and a target of 150 ms for exit and reclaim. This totals 650 ms when
a previous process sample is available. A jump from below 60% or a newly
observed candidate may cost one extra tick to establish growth, for 850 ms.
Both budgets assume the watcher is scheduled on time and memory is released
on exit. A 0.82 GiB/s rise needs about 0.53 GiB of headroom in 650 ms, or
0.70 GiB in 850 ms. Keep the bounded small-process CI fixture's 500 ms
stop-and-reclaim ceiling from its qualifying sample.

| Live limit | Action threshold | Nominal headroom | Approximate growth that can use it before 650 ms / 850 ms |
| --- | --- | --- | --- |
| 4 GiB | 3.2 GiB working set | 0.8 GiB | 1.2 / 0.9 GiB/s |
| 8 GiB | 6.4 GiB working set | 1.6 GiB | 2.5 / 1.9 GiB/s |
| 24 GiB | 19.2 GiB working set | 4.8 GiB | 7.4 / 5.6 GiB/s |

Rates above those figures can exhaust the reserve before the watcher can
act. So can a single jump across the reserve, heavy CPU throttling,
unreclaimable pages, a stalled victim, or a tighter ancestor limit or node
OOM. The kernel can run out of reclaimable memory earlier than the
working-set estimate suggests.

For the incident's 24 GiB limit, the first eligible intervention would be
at or above 19.2 GiB working set. At that threshold the nominal reserve
would be 4.8 GiB, or about 5.9 seconds at the observed average rate.
The same live CLI descendant would have needed at least 9.6 GiB of both
anonymous RSS and proportional anonymous memory, along with the growth
checks below. At the observed average cgroup growth, the half-growth
rule would require about 0.082 GiB of anonymous RSS growth in 200 ms,
above the 0.060 GiB floor. The OOM record's roughly 21.65 GiB of anonymous
memory exceeds the size floor. The two aggregate usage samples and the
end-of-incident kernel reading give no working-set history, process PSS
or ancestry and no short-interval growth measurements. They cannot
show when all the gates aligned or how much actual headroom was left.

## 3. Eligibility and process identity

Start the watcher in the `agentd run-agent` process for a running task
or TUI after its CLI has started and its PID and start-ticks receipt
has been recorded. Pin that exact CLI from the child handle and receipt
before arming. Compare `exe` through the pinned proc directory with the
device and inode of the matching image binary at `/usr/local/bin/claude`
or `/usr/local/bin/codex`. Only Claude and Codex can arm the watcher. Stop
watching when the CLI exits or the launcher shuts
down. A missing or mismatched receipt leaves the watcher idle.
The watcher only considers strict descendants of that live CLI in the
same container and UID.

Agentd, tini, tmux, `run-agent` and that CLI are the root itself or
outside its descendant tree. The platform login helper and its children
start in a separate tmux session. They never qualify. Validate this
topology for each provider enabled in a rollout. A future platform
login helper below the CLI would need an explicit protected launch
identity before enabling the watcher for that provider.

Track process leader PID and start ticks for growth across scans. Hold the
candidate's proc directory reference from the first sample to the second,
for candidates above half the size floor. Read measurements relative to it.
Open a pidfd for the finalist while that proc reference still resolves to
the same live process. Recheck the candidate's identity, UID, cgroup and
unbroken lineage to the pinned provider CLI immediately before
each signal. Use the retained pidfd for all signals and exit polling. A
reused PID cannot retarget the old proc directory or pidfd. Eligibility
follows current descent below the pinned CLI. A rename or an `exec` by
the same descendant preserves that relationship. Missing or inconsistent
identity, protected ancestry or unavailable pidfds cause a skip. Reuse the exact-process
pattern from [Codex remote stop](../../../../internal/agentd/codex_remote_processes.go)
without its full-tree stop. [Linux proc directory lifetime](https://docs.kernel.org/filesystems/proc.html) · [PID-fd signaling](https://man7.org/linux/man-pages/man2/pidfd_send_signal.2.html)

Select only one qualifying process leader. A descendant running either
image CLI is protected even if it is the largest process. A finalist whose
executable base name is `claude`, `claude.exe`, `codex` or
`codex-exec-server` is also protected, regardless of directory. This
veto skips the tick without choosing another finalist. A renamed copy
of a CLI can qualify. Recheck the root and the finalist's executables
before either signal. A local MCP server, browser or build below a CLI
can be stopped if it is the dominant growing process.

The pinned Linux Codex package (0.177.3) ships `codex-exec-server` and
`codex-code-mode-host` beside `codex`. The built-in local executor runs
in-process. A configured stdio executor runs as a child, and its program
can be the standalone `codex-exec-server` or `codex exec-server`. When
Code Mode uses the host executable, Codex spawns it as a child to run the
tool's code. That host stays eligible. These are package and source
observations. The disposable proof checks the live topology.
[Package](https://github.com/openai/codex/tree/rust-v0.177.3/scripts/codex_package)
· [Local executor](https://github.com/openai/codex/blob/rust-v0.177.3/codex-rs/exec-server/src/environment.rs#L808)
· [Stdio executor](https://github.com/openai/codex/blob/rust-v0.177.3/codex-rs/exec-server/src/client_transport.rs#L999)
· [Code Mode host](https://github.com/openai/codex/blob/rust-v0.177.3/codex-rs/core/src/code_mode_host.rs#L330)

Choose a single browser process. Shared
and inherited pages can be counted twice if browser RSS is summed. If memory is spread
across small renderers, skip the tree. A detached browser or server
reparented to PID 1 is outside the boundary even if seen earlier. Skip it
because its current lineage no longer proves ownership.

## 4. Thresholds and choice

Resolve the `run-agent` process's own cgroup v2 directory using
`/proc/self/cgroup` and `/proc/self/mountinfo`, preserving the mount root
and verifying it is the session container's cgroup.
Reuse the source pattern in [the test environment measurement](../../../../internal/testenv/measurement.go).
Read `memory.max`, `memory.current` and `memory.stat` every tick from
that exact cgroup. Require a finite, positive `memory.max` and valid
usage and stat data. Skip if a tighter ancestor is visible or the
container scope cannot be established. Use the actual limit for every
decision. A new limit resets the growth history.

Use `max(0, memory.current - inactive_file)` as the working-set estimate.
This discounts cold file pages and can still include hot file pages and
kernel charges. It is an estimate of pressure, so use anonymous process
growth as a second gate. [Linux memory controller](https://docs.kernel.org/admin-guide/cgroup-v2.html#memory)

Begin an intervention only when all of these hold.

- The working set is at least 80% of the live limit and rising across two
  consecutive usable scans with the same limit.
- The same eligible process has `RssAnon` at least 40% of the limit. Its
  increase is at least 0.25% of the limit per 200 ms and accounts for at least
  half the working-set increase. Use actual elapsed time for the growth
  floor and discard a pair more than 250 ms apart. This deliberately misses
  steady usage and sustained growth below 0.05, 0.10 or 0.30 GiB/s at 4, 8 or
  24 GiB respectively.
- Confirm the largest such candidate by anonymous bytes. Its `Pss_Anon`
  is at least 40% of the limit and at least 80% of its sampled `RssAnon`.
  Break exact ties by greater growth, then skip a remaining tie. If the
  finalist cannot be confirmed, skip the tick.

Anonymous RSS is cheap and approximate. The final proportional check
discounts shared pages. Process totals still cannot prove how much charged
memory an exit will free. Below 80% the watcher leaves even a very large
build alone. When a smaller process drives the growth, a steady build
does not qualify. A legitimate single process that dominates and keeps
growing under pressure can meet these rules. The pod-level opt-in
accepts that trade-off. Tom's rollout decision governs any change to
the default. [Linux process RSS](https://man7.org/linux/man-pages/man5/proc_pid_status.5.html) · [Proportional resident memory](https://docs.kernel.org/filesystems/proc.html)

## 5. Stop one process

Send SIGTERM to the exact pidfd. If it is still alive after 100 ms, check the
same boot, enable state, identity and lineage and a fresh working set at or
above 80% of the same limit. Send SIGKILL through the same pidfd only if all
checks still pass. Poll the pidfd for up to another 150 ms to confirm
exit before reporting a stop. If exit is still unconfirmed, poll once more
without waiting before writing the notice. Check pressure again during the
next regular tick. If the proof fails,
the target is stuck, or the pressure persists, record that outcome and
leave all other processes alone. A disappearing PID before a successful
signal is a skip. Keep the watcher off `run-agent`'s CLI wait and I/O
paths. Never freeze a target or signal a group.

Allow one intervention per pressure episode. After sending a signal, rearm
only after five continuous seconds below 65% working set. The same quiet
window clears exclusions for slow confirmations even if no signal was
sent. Failed reclaim or an uninterruptible target cannot start another
intervention in the same episode. The ordinary kernel OOM behavior
still applies.

## 6. Report the intervention

The first build writes a fixed line such as
`[agentd] Memory guard stopped node (3480 MiB anonymous resident)`.
Report an unconfirmed stop with a distinct fixed verb. Publish the executable's
base name only if it is on the allowlist. Use `unknown` otherwise. Publish
the proportional anonymous size with it.
Keep raw process names, IDs, command lines, paths, environments and tool
output out of the event.

[run-agent](../../../../internal/agentd/runagent.go) already sends task
diagnostics to the pane and the session log. The provider's native stdout
feeds a separate event parser. Send the line through the task diagnostic
path with bounded, best-effort output. Skip a blocked pane and keep the
log attempt independent. The agent can read the line in its own log.
Printing in the pane does not deliver a provider message.

The TUI currently shares the provider's foreground terminal and
`runTUI` can print lifecycle notes to the pane and log. An asynchronous
line inside the running full-screen UI can interfere with its rendering.
Use the existing session log, which the agent can read from its tools.
There is no safe unsolicited, provider-independent TUI message path.
The CLI can also observe its tool's ordinary error or exit result.
Never send keystrokes or write into the live provider's stream.
Decouple notification writes from sampling, signaling and provider I/O
with a small, nonblocking handoff. When explicitly enabled, the session log
gets one arming outcome, including a fixed reason if arming fails. It also
records a later disarm when the live root check fails or the runtime check
disables the watcher. A second confirmation timeout for the same PID and
start time in one episode logs a fixed skip line. These status lines go
only to the session log and contain no process or error
details. With the feature off, the watcher writes nothing.

The second build passes the latest bounded result from `run-agent` to
agentd through a single boot-scoped local record and carries it on the
authenticated heartbeat. Store the fixed outcome, event time, allowlisted
display name and proportional anonymous bytes inside `status.agent`.
Validate the same closed name set as the local line and an integer size
from one byte to 1 TiB. Discard malformed evidence without rejecting the
rest of the heartbeat. Bind the report to the operator-observed pod UID,
container start identity and agentd boot. Show it in text and JSON
`agent-run show` only if the identities match and the heartbeat is at most
three intervals old.
Old agents, replacement starts and absent evidence omit the field.
Export one aggregate `dev_env_memory_guard_sessions` gauge with the two
fixed `outcome` values `stopped` and `unconfirmed`. Each series counts
fresh current sessions whose last intervention had that outcome.
Omit process and session labels. Repeated heartbeats cannot inflate the
gauge. The report grants no lifecycle authority.

## 7. Fail open and switch off

Default off in the agent image. A later approved disposable launch sets
`DEV_ENV_MEMORY_GUARD=1` before boot. Arm only with a real, mode-0700
`XDG_RUNTIME_DIR` owned by the session UID on writable, pod-private tmpfs.
An unset variable or failed directory check leaves the watcher off.
Ordinary session pods use `/dev/shm/run-1000`, prepared by
[renderRuntimeDir](../../../../internal/agentd/render.go). With pod IPC
and no mount override, containerd creates the sandbox's tmpfs and bind
mounts it at `/dev/shm` in the container. Require non-host IPC for the
rollout and confirm mount scope in the disposable proof. The local check
verifies tmpfs, ownership and mode. [containerd sandbox tmpfs](https://github.com/containerd/containerd/blob/v2.1.0/internal/cri/server/podsandbox/sandbox_run_linux.go#L266-L279) · [containerd container mount](https://github.com/containerd/containerd/blob/v2.1.0/internal/cri/server/container_create.go#L1057-L1082)

Stop interventions by creating
`$XDG_RUNTIME_DIR/dev-env-memory-guard.disabled`. Check the marker relative
to the verified directory at startup and immediately before each signal.
A present marker or untrustworthy read disables the watcher. Once
observed, latch off and cancel pending escalation for the invocation.
A signal already in progress can complete. On the pod sandbox's tmpfs,
the marker survives a container restart in the same sandbox. It is lost
when the sandbox is replaced, including on pod replacement. Set the
launch option off for future pods. There is no remote toggle or new permission.

Watcher failures leave the ordinary tool launch, wait, heartbeat and
kernel policy in place. Keep polling and best-effort reporting out of
the agent's control path. Recover a watcher panic at its worker boundary,
close its descriptors and stay off for the invocation. Do not restart agentd
on watcher error. Unsupported procfs, seccomp, limits, stale scans,
scan caps, ambiguous identity and permission errors lead to no signal.
If canceling while a read is stuck, discard the returned result before
any further action.
When enabled, an eligible tool can fail as a result of a completed
intervention. That is why the default is off until a reviewed rollout.

## 8. Test in isolation

- Use fake cgroup, process, clock and signal inputs. Replay incident-shaped
  growth and the 4, 8 and 24 GiB thresholds, limit changes, high file cache,
  steady builders, shared browser pages, several smaller processes, and a
  dominant anonymous allocator. Cover a burst too fast for polling and
  missed or stale scans. Check that absent or invalid input produces no signal.
- Exercise the exact identity path with a reused PID, exit during scan,
  reparenting, rename, a mismatched launch receipt and the separate login
  helper. Include local MCP and nested CLI descendants. Check that an
  unset, inaccessible or invalid runtime directory leaves the guard off.
  Test SIGTERM success, time-bounded SIGKILL, reduced pressure, disable
  racing with escalation, denial, stuck exit and one intervention per
  episode. Assert that protected processes never receive signals. Check
  the local notice routing and redaction with synthetic names.
- Run one isolated cgroup-v2 fixture in CI with
  `memory.max=256 MiB` and a one-CPU limit. Use a tiny test executable as
  provider stand-in. Run an allocator below an intermediate process so the
  guard walks more than one real procfs link. The allocator touches a fixed
  number of pages in 2 MiB batches 200 ms apart, then waits. Cap it at 128 MiB. Set
  fixed anonymous ballast after measuring the fixture's baseline so the
  pre-child working set is about 96 MiB. Abort if the baseline leaves
  insufficient room to keep the total below 240 MiB through the entire
  bounded ramp, including with the watcher disabled. Keep an independent
  sibling answering a ping. Those settings leave about nine growth
  steps after both the process and pressure gates qualify. Prove that
  only the allocating child exits, the provider and sibling still reply,
  the local notice appears, and `memory.events` records no OOM kill.
  A missing isolated cgroup fixture is missing evidence. Do not replace it
  with a run inside a real session.
- In the second build, exercise heartbeat validation, stale pod and boot
  status, old clients and agents, duplicate heartbeats and the metric.
  Test subprocesses omit `KUBERNETES_*` and `KUBECONFIG`. Use one capped
  suite at a time and `internal/testsock` for any socket fixture.

## 9. Rollout and handoff

The signed `ghcr.io/thaynes43/dev-env` agent image containing the first
build carries the watcher and local reporting. Its default is off.
The second build adds the heartbeat report to a later agent image and
serves status and metrics in a compatible operator image. During that
approved rollout, apply the generated CRD copy first, then the operator,
then the agent image pin.
Existing pods retain the binaries and setting they started with until their
own normal suspend and resume. Do not drain or restart them. The watcher
uses the replacement pod's actual cgroup limit, so the suspended resize
work in [PR 1344](https://github.com/thaynes43/dev-env/pull/1344) (DESIGN-074)
and bounded sizing in [PR 1342](https://github.com/thaynes43/dev-env/pull/1342)
(DESIGN-075) do not gate this design.

Enable only on a newly created disposable session for acceptance. Use a
separately approved one-off low-limit launch for the fixture. Set its
limit from the measured baseline of the real agent so the test can cross
80% with small allocations under its own cap. Keep the S/M/L presets
and runtime security settings. If there is no authorized low-limit
launch, leave installed acceptance pending and retain the CI fixture
result. Do not fill a standard session's memory with ballast.
Record the image digest, container memory limit, cgroup mount options,
the scope of the runtime directory mount, pidfd and proc access, and
baseline idle scan cost. Verify that the launched Claude and Codex processes
match their image executables and that the guard arms for each. Measure
`smaps_rollup` latency at representative
resident sizes, including the incident's roughly 18 GiB case, under the
reviewed disposable resource budget. Check how much of the 100 ms confirmation
budget remains for the final checks. Check the same agent
conversation continues and the pod UID, container start and restart count
are unchanged across the stop, and that the browser or build tool reports
its failure. Check the local line and the disable marker. Qualify fresh
`show` and the metric after the second build is installed on the disposable
session. If testing a later normal suspend and resume of the disposable
session, verify the new pod, preserved HOME and conversation and actual
cgroup limit before repeating the proof. Record source, tested, installed
and accepted separately.

After both builds pass disposable acceptance, run a 14-day, approved
opt-in trial on newly created disposable sessions covering task and TUI
launches, the providers proposed for enablement and the 4, 8 and 24 GiB
sizes. Use representative browser and build work during the trial and use
the separately bounded fixture for intentional memory pressure. For each
intervention, review whether the selected process was the growing child,
the provider and sibling survived, and the reported outcome matched the
logs. Require no protected-target attempts, unintended stops, unexplained
container restarts associated with the watcher or missed notices, and
measure CPU and latency against §2. Use the trial evidence to propose
enablement for all new sessions in the qualified scope. Tom makes that
decision. Keep the default off until then, and defer any provider or
launch mode with missing evidence.

### Build estimate

| Work | Likely files and tests |
| --- | --- |
| First story, 2–3 engineer days | `internal/agentd/runagent.go`, `internal/agentd/settings.go`, new Linux watcher and process files, local notices, fake-input and pidfd tests and the bounded fixture. Update `docs/v2-quickstart.md` and `docs/workflow-guide.md`. |
| Second story, 1–2 engineer days | `internal/agentd/daemon.go`, `internal/agentd/protocol/status.go`, `internal/apiserver/heartbeat.go`, `internal/apiserver/view.go`, `internal/apiserver/apiv1/types.go`, `internal/agentrun/sessions.go`, `api/v1alpha1/agentsession_types.go`, generated schema/deepcopy and existing operator metrics wiring. Add heartbeat, metric and CLI tests. Check the existing Codex stop policy's whole-agent-status comparison and cost with the bounded optional field. |

Estimate 3–5 engineer days after design review, plus the rollout and trial.
If exact process identity, latency or CPU budgets fail in the fixture, stop before arming
the feature and return the evidence to the coordinator. This PR delivers
the proposed source design. Build, tests of the feature, installation and
acceptance are later work.

### Open decisions

| Owner | Decision |
| --- | --- |
| Agents | Confirm pidfds, cgroup reads and anonymous PSS are available under the shipped runtime profile. Measure the bounded scanner, exit latency and the proposed thresholds. Keep the feature off if the safety or timing proof fails. |
| Meatball | Choose the disposable workload and trial cohort. Compare the survival evidence with the story's acceptance. |
| Tom | Approve installation and decide default enablement after the 14-day trial. Keep `singleProcessOOMKill` at current policy unless Tom separately requests a node-wide proposal. |
