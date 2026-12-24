# ADR-038 | Scope memory recovery to an enrolled tool process

- **Status** Proposed.
- **Date** 2026-12-24.
- **Tracking** [OP1482](https://work.haynesnetwork.com/work_packages/1482).
- **Design** [DESIGN-076](../designs/076-session-memory-guard.md).

Use an opt-in, unprivileged agentd watcher to stop one growing process in
an enrolled tool launch before the kernel kills the container. The daemon
reads the container's actual memory limit and working set and confirms the
target's anonymous resident memory. It acts on an exact process handle
under the enrolled launch. The agent CLI, login helper, tmux and agentd
are outside that boundary.

Start with the feature off. An enrolled tool can be interrupted during
memory pressure. Uncertain identity, stale readings and unsupported
runtime facilities cause the watcher to skip an intervention. The
existing kernel OOM policy still covers sudden bursts and pressure the
watcher cannot attribute to one eligible process.

Keep the last intervention in the current boot's diagnostic status and
surface it through the existing heartbeat and Session read path. The
tool-facing diagnostic and Session status carry a bounded display name
and memory size, with a fixed outcome. This record conveys no authority
to change a session. Keep node policy and generic launch limits outside
the contract.
