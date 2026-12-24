# ADR-038 | Scope memory recovery to a provider's tool descendants

- **Status** Proposed.
- **Date** 2026-12-24.
- **Tracking** [OP1482](https://work.haynesnetwork.com/work_packages/1482).
- **Design** [DESIGN-076](../designs/076-session-memory-guard.md).

Use an opt-in, unprivileged agentd watcher to stop one growing descendant
of the session's live provider CLI before the kernel kills the container. It
reads the container's actual memory limit and working set and confirms the
target's anonymous resident memory. It acts on an exact process handle
with live ancestry to the pinned provider CLI. The main CLI, platform
login helper, tmux and agentd are outside the candidate set.

Start with the feature off. An enrolled tool can be interrupted during
memory pressure. Uncertain identity, stale readings and unsupported
runtime facilities cause the watcher to skip an intervention. The
existing kernel OOM policy still covers sudden bursts and pressure the
watcher cannot attribute to one eligible process. Tom decides whether to
turn on the default for new sessions after disposable proof and a 14-day
trial.

Start with local diagnostics. A follow-up story surfaces the last
intervention in the current boot through the existing heartbeat and
Session read path, with an aggregate metric. The local line and Session
status carry a bounded display name and memory size with a fixed outcome.
This record conveys no authority to change a session. Keep node policy
and generic launch limits outside the contract.
