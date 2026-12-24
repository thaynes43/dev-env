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

Ship an opt-in Linux watcher in agentd. Give it read-only cgroup and process
inputs and authority to signal one process under an explicitly enrolled tool
launch. Start with ordinary per-session pods and a local browser or build
invoked through a shell tool. Codex native threads on shared hosts and tools
running in another container or pod are outside this ownership boundary.

| Option | Decision and reason |
| --- | --- |
| Watcher | Use one per enrolled session. It reacts to actual resident pressure in the container and can spare the agent even when the agent made the last allocation. |
| Child cgroups | Drop this option. The [session pod builder](../../../../internal/controller/pod.go) runs UID 1000 with runtime-default seccomp, a read-only root, all capabilities dropped and no escalation. It provides neither a writable cgroup mount nor a delegated subtree. The runtime normally mounts cgroups read-only. Creating a child and moving tasks require mount and delegation rights the template does not supply. The container's populated cgroup would also need restructuring to distribute the memory controller to child cgroups. These are source and runtime contract conclusions. Verify the actual mount and read access in the later disposable proof. [containerd mount behavior](https://github.com/containerd/containerd/blob/v2.1.0/internal/cri/opts/spec_linux_opts.go) · [Linux cgroup delegation](https://docs.kernel.org/admin-guide/cgroup-v2.html#delegation) |
| Blanket launch limit | Decline. `RLIMIT_AS` counts virtual space and can reject `mmap` or automatic stack growth. Chromium's allocator, V8 in Node and the Go heap reserve address space ahead of use. `RLIMIT_DATA` limits the data segment and heap and also constrains some `mmap` calls on Linux. Both can make a healthy process fail allocation while the container has room, neither caps the sum of a browser tree, and inherited defaults would reach the provider or its normal tools. [Linux resource limits](https://man7.org/linux/man-pages/man2/getrlimit.2.html) · [Chromium PartitionAlloc](https://chromium.googlesource.com/chromium/src/+/refs/heads/main/base/allocator/partition_allocator/PartitionAlloc.md) · [V8 address reservation](https://v8.dev/blog/pointer-compression) · [Go heap reservations](https://go.dev/src/runtime/malloc.go) |
| Kubelet setting | Defer to Tom. Kubernetes 1.35 sets `memory.oom.group=1` for cgroup v2 containers by default. `singleProcessOOMKill: true` prevents the kubelet from setting it across the node. It would alter failure behavior for every household workload there and lets the kernel choose the victim, which can be the agent. [Kubernetes 1.35 kubelet configuration](https://v1-35.docs.kubernetes.io/docs/reference/config-api/kubelet-config.v1beta1/#kubelet-config-k8s-io-v1beta1-KubeletConfiguration) · [Kubernetes 1.35 source](https://github.com/kubernetes/kubernetes/blob/v1.35.0/pkg/kubelet/kuberuntime/kuberuntime_container_linux.go) |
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

Sample the container every 200 ms while a tool launch is enrolled. Above 60%
working set, read process measurements on the same tick. Below 60%, read
only the three cgroup files. Use one polling worker, bounded reads, no
shell commands, and no work backlog. Enumerate at most 256 process leaders
per tick. Per process, budget three small procfs reads for identity, memory
and membership. Read `smaps_rollup` only for the single finalist after the
cheap checks pass.

At 100 leaders this is at most 1,500 small process reads/s during pressure
sampling. At an assumed 10 microseconds of CPU per open/read/close and
parse, that is about 15 ms of CPU/s (15 millicores). At 256 it is about
38 millicores. These are estimates, with the finalist walk and other
overhead additional. The build must measure the bounded scanner with fixture
data for 128 and 256 leaders. Budget 25 and 50 millicores respectively
during pressure sampling, below 2 millicores for cgroup-only sampling, and
50 ms wall time at the 99th percentile for an actionable scan including the
final identity and PSS checks. Use single-digit MiB of extra resident
memory. A scan that overruns 50 ms makes no decision. The next tick never
runs a second scan concurrently.

Allow 200 ms to notice threshold crossing, 50 ms to choose, 100 ms for
SIGTERM and a target of 150 ms for exit and reclaim after SIGKILL. This
totals 500 ms when a previous process sample is available. A jump from
below 60% may cost one extra tick to establish growth, for 700 ms. Both
budgets assume the watcher is scheduled on time and memory is released on
exit. A 0.82 GiB/s rise needs about 0.41 GiB of headroom in 500 ms, or
0.57 GiB in 700 ms.

| Live limit | Action threshold | Nominal headroom | Approximate growth that can use it before 500 ms / 700 ms |
| --- | --- | --- | --- |
| 4 GiB | 3.2 GiB working set | 0.8 GiB | 1.6 / 1.1 GiB/s |
| 8 GiB | 6.4 GiB working set | 1.6 GiB | 3.2 / 2.3 GiB/s |
| 24 GiB | 19.2 GiB working set | 4.8 GiB | 9.6 / 6.9 GiB/s |

Rates above those figures can exhaust the reserve before the watcher can
act. So can a single jump across the reserve, heavy CPU throttling,
unreclaimable pages, a stalled victim, or a tighter ancestor limit or node
OOM. The kernel can run out of reclaimable memory earlier than the
working-set estimate suggests. The incident's average is within the timing
budget on paper. The samples cannot establish that the tool would have
qualified in time.

## 3. Eligibility and process identity

Offer `agent-run memory-guard run -- <tool> ...` inside an enabled pod.
The wrapper registers its own short-lived launch over a private Unix socket
before starting the command and remains its parent. Bind the registration
to the kernel's peer pidfd and same-UID credentials, the current
boot and container cgroup, and a live ancestor matching the provider
launch receipt. A caller cannot register an arbitrary PID. The registration
expires when the wrapper exits or its connection closes. Put only the tool
and its helpers in the enrolled launch. Keep session authentication and
other control commands outside it.

Use `SO_PEERPIDFD` (Linux 6.5+) and `SO_PEERCRED` for the registration.
Set close-on-exec on socket and process descriptors. Cap enrollment at 16
wrappers and wait at most 50 ms for registration. On fallback, exec the
command directly. A registered wrapper owns its command's wait and keeps
its ordinary stdio, signal and exit behavior. Losing the watcher closes
the registration without signaling the command. The socket is local to
the container and mode 0600. Same-UID code already has same-UID signal
rights. [Unix peer identity](https://manpages.debian.org/unstable/manpages/unix.7.en.html#SO_PEERPIDFD)

The watcher only considers a process strictly below a live registered
wrapper. Agentd, tini, tmux, `run-agent`, the current provider CLI and its
platform login helper and login subtree never qualify. Their launch roles
are established at creation. The pane CLI is an ancestor. The
platform login branch and daemon and tmux helpers have no eligible
ancestor. Protect any future session-owned helper inside an enrolled
branch by launch identity before enabling that integration. Skip unknown
or reparented branches. A watcher that simply exempts a list of process
names cannot establish this boundary.

Track process leader PID and start ticks for growth across scans. Hold the
candidate's proc directory reference from the first sample to the second,
for candidates above half the size floor. Read measurements relative to it.
Open a pidfd for the finalist while that proc reference still resolves to
the same live process. Recheck the candidate's identity, UID, cgroup and
unbroken lineage to the enrolled wrapper and provider immediately before
each signal. Use the retained pidfd for all signals and exit polling. A
reused PID cannot retarget the old proc directory or pidfd. A rename cannot
change eligibility. Scope is the launch role, including a tool's own
`exec` within that role. Missing or inconsistent identity, protected
ancestry or unavailable pidfds cause a skip. Reuse the exact-process
pattern from [Codex remote stop](../../../../internal/agentd/codex_remote_processes.go)
without its full-tree stop. [Linux proc directory lifetime](https://docs.kernel.org/filesystems/proc.html) · [PID-fd signaling](https://man7.org/linux/man-pages/man2/pidfd_send_signal.2.html)

For a browser, the wrapper may cover the main process, renderers and
helpers. Select only one qualifying process leader. Do not add browser RSS
values together, since shared and inherited pages can be counted twice.
A browser may fail its current test or close tabs as a result. If its
memory is spread across small renderers, or the tool re-parents out of
the enrolled tree, skip it. The first build provides no automatic
coverage for arbitrary provider-spawned work. The browser test that the
incident describes would need to run through the wrapper to be eligible.

## 4. Thresholds and choice

Resolve agentd's own cgroup v2 directory using `/proc/self/cgroup` and
`/proc/self/mountinfo`, preserving the mount root and verifying membership.
Reuse the source pattern in [the test environment measurement](../../../../internal/testenv/measurement.go).
Read finite positive `memory.max`, `memory.current` and `memory.stat` every
tick from that exact cgroup. Skip if a tighter ancestor is visible or the
container scope cannot be established. Never substitute a preset, request
or pod annotation for the actual limit. A new limit resets the growth
history before the next decision.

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
build alone. A steady, large build can also coexist with a smaller process
that grows too fast to qualify. A legitimate single process that dominates
and keeps growing under pressure can meet these rules. The tool opt-in is
where its owner accepts that trade-off. [Linux process RSS](https://man7.org/linux/man-pages/man5/proc_pid_status.5.html) · [Proportional resident memory](https://docs.kernel.org/filesystems/proc.html)

## 5. Stop one process

Send SIGTERM to the exact pidfd. If it is still alive after 100 ms, check the
same boot, enable state, identity and lineage and a fresh working set at or
above 80% of the same limit. Send SIGKILL through the same pidfd only if all
checks still pass. Poll the pidfd for up to another 150 ms to confirm
exit before reporting a stop. Check pressure again during the next regular
tick. If the proof fails,
the target is stuck, or the pressure persists, record that outcome and
leave all other processes alone. A disappearing PID before a successful
signal is a skip. Never freeze a target, signal a group, or wait in the
daemon's heartbeat or launch path.

Allow one intervention per pressure episode. After sending a signal, rearm
only after five continuous seconds below 65% working set. A timeout,
failed reclaim, or an uninterruptible target cannot turn a single
intervention into a sequence of kills. The ordinary kernel OOM behavior
still applies.

## 6. Report the intervention

The registered shell-tool wrapper returns a bounded diagnostic on its
normal stderr path so the agent can see it with the tool result. Agentd
also emits one line through the pane or task diagnostic writer and log.
Do not type into the pane or insert anything into native provider stdout.
Do not wait for the tool or diagnostic writer from the signal path.
Use a fixed message such as `[agentd] Memory guard stopped node (1536 MiB anonymous resident)`.
Publish only a closed set of reviewed display names and the measured
size. Use `unknown` for other names. Linux process names are mutable
and can contain arbitrary text. Never copy raw names, IDs, command lines,
paths, environments or process output into the event.

Keep the latest bounded result in this boot's memory. Carry it on the
existing authenticated heartbeat as optional diagnostic data. Store the
fixed outcome and event time inside `status.agent`, bound to the
operator-observed pod UID and container start identity and the agentd
boot. Compare those identities and require a heartbeat at most three
intervals old before showing the event in text and JSON `agent-run show`.
This also hides old evidence across an in-place container restart. Old
agents and absent evidence omit the field. The operator exports one aggregate gauge,
`dev_env_memory_guard_sessions{outcome="stopped|unconfirmed"}`, with one
series per fixed outcome value and a count of fresh current sessions
whose last intervention had that outcome. No process, session or pod
labels. Repeated heartbeats cannot inflate the gauge. Display and
metrics are advisory and grant no lifecycle authority.

## 7. Fail open and switch off

Default off in the agent image. A later approved disposable launch
sets `DEV_ENV_MEMORY_GUARD=1` for that pod's daemon and enrolls a tool.
An in-session `agent-run memory-guard disable` cancels pending escalation
and prevents all further signals for that daemon boot. Serialize
disable with signal dispatch. A completed signal cannot be undone.
Remove the opt-in at the next normal replacement to keep it off. There
is no remote toggle or new permission.

Watcher failures leave the ordinary tool launch, wait, heartbeat and
kernel policy in place. Keep polling and best-effort reporting out of
the agent's control path. Recover a watcher panic at its worker boundary,
close its descriptors and stay off for the boot. Do not restart agentd
on watcher error. Unsupported procfs, seccomp, limits, stale scans,
scan caps, ambiguous identity and permission errors lead to no signal.
If canceling while a read is stuck, discard the returned result before
any further action. Registration timeouts still run the tool.
When enabled, an eligible tool can fail as a result of a completed
intervention. That is why enrollment is explicit and the default is off.

## 8. Test in isolation

- Use fake cgroup, process, clock and signal inputs. Replay incident-shaped
  growth and the 4, 8 and 24 GiB thresholds, limit changes, high file cache,
  steady builders, shared browser pages, several smaller processes, and a
  dominant anonymous allocator. Cover a burst too fast for polling and
  missed or stale scans. Check that absent or invalid input produces no signal.
- Exercise the exact identity path with a reused PID, exit during scan,
  reparenting, rename, tampered registration and a sibling login helper.
  Test SIGTERM success, time-bounded SIGKILL, reduced pressure, disable
  racing with escalation, denial, stuck exit and one intervention per
  episode. Assert that protected processes never receive signals.
- Run one isolated cgroup-v2 fixture in CI with
  `memory.max=256 MiB` and a one-CPU limit. Use a tiny test executable as
  provider stand-in. Enroll a child that touches a fixed number of pages in
  2 MiB batches 200 ms apart, then waits. Cap the child at 128 MiB. Set
  fixed anonymous ballast after measuring the fixture's baseline so the
  pre-child working set is about 96 MiB. Abort if the baseline leaves
  insufficient room to keep the total below 240 MiB through the entire
  bounded ramp, including with the watcher disabled. Keep an independent
  sibling answering a ping. Prove that
  only the enrolled child exits, the provider and sibling still reply, the
  notice and metric appear, and `memory.events` records no OOM kill.
  A missing isolated cgroup fixture is missing evidence. Do not replace it
  with a run inside a real session.
- Exercise heartbeat validation, stale pod/boot status, old clients and
  old agents, duplicate heartbeats and allowlisted names. Use synthetic
  strings containing secrets as redaction fixtures. Use one capped suite
  at a time. Test subprocesses omit `KUBERNETES_*` and `KUBECONFIG` and
  socket fixtures use `internal/testsock`.

## 9. Rollout and handoff

The signed `ghcr.io/thaynes43/dev-env` agent image contains agentd and the
in-session CLI. The matching operator image serves the optional status and
metric. In a later approved rollout, apply the generated CRD copy first,
then the compatible operator and an agent image pin with the feature off.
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
Record the image digest, container memory limit, mount options, pidfd
and proc access, and baseline idle scan cost. Check the same agent
conversation continues and the pod UID, container start and restart count
are unchanged across the
stop, and the browser or build tool reports its failure. Check the local
line, fresh `show` and metric, then verify the disable command takes
effect. If testing a later normal suspend and resume of the disposable
session, verify the new pod, preserved HOME and conversation and actual
cgroup limit before repeating the proof. Record source, tested, installed
and accepted separately.

### Build estimate

| Work | Likely files and tests |
| --- | --- |
| Local path, 2–3 engineer days | `internal/agentd/daemon.go`, `runagent.go`, `settings.go`, new Linux watcher, process and registration files with fake-input, wrapper and pidfd tests. `cmd/agentd`, `internal/agentrun` for the local wrapper and disable commands. |
| Reporting, 1–2 engineer days | `internal/agentd/protocol/status.go`, `internal/apiserver/heartbeat.go`, `view.go`, `apiv1/types.go`, `internal/agentrun/sessions.go`, `api/v1alpha1/agentsession_types.go`, generated schema/deepcopy and existing operator metrics wiring. Add heartbeat, metric and CLI tests. Check the existing Codex stop policy's whole-agent-status comparison and cost with the bounded optional field. |
| Proof and docs, 1–2 engineer days | Bounded fixture and timing checks, `docs/v2-quickstart.md` and `docs/workflow-guide.md`. Later disposable acceptance and deployment tracking. |

Estimate 4–7 engineer days after design review. If exact peer/process
identity, latency or CPU budgets fail in the fixture, stop before arming
the feature and return the evidence to the coordinator. This PR delivers
the proposed source design. Build, tests of the feature, installation and
acceptance are later work.

### Open decisions

| Owner | Decision |
| --- | --- |
| Agents | Confirm that peer pidfds, cgroup reads and anonymous PSS are available under the shipped runtime profile. Measure the bounded scanner, exit latency and the proposed thresholds. Keep the feature off if the safety or timing proof fails. |
| Meatball | Choose the disposable workload and the first reviewed local browser or build entry point for enrollment. Compare the survival evidence with the story's acceptance. |
| Tom | Approve any install or expansion beyond the disposable cohort, including any default-on change. Keep `singleProcessOOMKill` at current policy unless Tom separately requests a node-wide proposal. |
