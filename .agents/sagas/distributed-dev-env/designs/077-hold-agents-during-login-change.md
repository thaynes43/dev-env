# DESIGN-077 | Hold agents between steps while the Claude login changes

**Status** Proposed, 2026-12-24. [OP1490](https://work.haynesnetwork.com/work_packages/1490), under OP1487. This is the separate design that part B of [DESIGN-069 section 5.5](069-shared-claude-token-invalidation.md) asks for. It authorizes no install.

## 1. Problem

The keeper refreshes the shared Claude login about every 5 h 20 m. The old login is
refused at once, and each pod has the new one 4 to 100 s later. Claude Code gives up
about 2 s after a refused login. A main turn stops, and native subagents end as failed.
DESIGN-069 part A wakes the main session afterwards. It does not bring a subagent back.

This design avoids the failure. Agents wait between two steps until the new login is in
the pod.

## 2. Decision

agentd gives the session's Claude one more hook at launch, in the same `--settings` file
as part A. The hook runs on `PostToolBatch`: after a batch of tool calls and before the
next request to the model, in the main session and in native subagents. While agentd has a
hold open, the hook waits. Otherwise it returns at once.

| Route | Evidence on Claude Code 2.1.354, loopback fixture | Decision |
| --- | --- | --- |
| Hold between steps | The provider refused the old login from the cut. Main turn and three background subagents, gaps of 15, 20 and 100 s: no request was refused, the first request after the gap used the new login, and each tool ran once. A failed tool call gave the same result. Without the hook the main turn and all three subagents failed | Chosen |
| Refuse connections in the gap, through a local relay | Turns finished through 140 s, one on its last try (PR 1359) | Kept in reserve. It puts a relay in the path of every request. It cannot see a new request inside an open TLS connection |
| Ask the kubelet to deliver sooner, with a pod annotation | Not tested | Not needed first. It shortens the gap and does not close it, and it needs a new keeper signal and a new writer in the operator |

It needs no keeper, operator, network, access or CRD change. The credentials file and its
delivery stay as they are.

## 3. When a hold opens and closes

- **The time comes from the login itself.** The keeper refreshes when one third of the
  login's life is left. agentd already parses the expiry. With a life of 8 h the refresh
  is due 2 h 40 m before the expiry. The four refreshes up to 19:53:04 on December 24
  were 5 h 20 m 3 to 4 s apart, and the login issued then expires at 03:53:04, 8 h later
  to the second.
- **The 8 h is checked, not trusted.** The projection carries no issue time. agentd opens
  a hold only if this generation's recorded credentials write came 0 to 5 minutes after
  the expiry minus 8 h. If not, the life is unknown and no hold opens.
- **Opens** 5 s before the due time. **Closes** when a newer generation's credentials
  write is recorded, or 180 s after the due time. The keeper looks every 30 s, and the
  longest delivery seen is 100 s.
- **Once for each generation.** A hold that reached its limit does not open again.
- **At the limit agents go on.** If the refresh did not happen, the old login still works
  and nothing was lost but time. If it happened and delivery is late, requests fail as
  they do today and part A wakes the session.

## 4. The hook

- agentd writes a small hold file with the launch, the generation and an absolute end
  time, and removes it to close. The hook command first tests for the file in the shell,
  so an ordinary step costs one short shell start.
- With a hold open, the hook looks at the file four times a second. It ends when the file
  is gone, the end time has passed or the launch differs. A dead agentd cannot hold an
  agent past the end time.
- **It always lets the agent go on.** Every error, unknown argument and unreadable file
  ends with exit code 0 and no output. Exit code 2 would stop the agent loop, so a test
  proves that no path returns it. The hook's `timeout` in the launch file is 240 s, above
  its own limit.
- It never reads the credentials file or a transcript, and prints nothing. The hook's
  `statusMessage` tells a person at the screen that the Claude login is changing.
- A user's own hooks still run. If hooks are disabled, there is no hold and agentd reports
  it once.

## 5. What it does not cover

- **Requests that do not follow a tool batch.** These are a prompt from the owner, a turn
  started by a background notice, a subagent's first request and a compaction. The build
  first tests `UserPromptSubmit` and `SubagentStart` holds in the fixture. Each is added
  only if it delays the request, keeps the owner's text and can be interrupted. The rest
  stay with part A.
- **A request in flight at the change.** One accepted before the refresh is expected to
  finish: a session on December 24 recorded an accepted answer 3 s after a refresh. This
  is an observation, not a guarantee.
- **An unplanned refresh**, such as a login ceremony or an early recovery. Part A covers
  the main session.
- **Sessions already running.** The hook is given at launch, so a session gets it when it
  is next resumed on an image that has it. Codex sessions are not affected.

The cost is a pause of up to about 3 minutes, 4 or 5 times a day, and only for an agent
that reaches a step boundary inside the hold. The usual pause is the pod's delivery time
plus up to 30 s.

## 6. Acceptance

| Stage | Evidence |
| --- | --- |
| Source, pinned CLI in the fixture | The cases of section 2 from the repository's harness, with a control that fails without the hook. A subagent started during a hold. Parallel tool calls. An interrupt during a hold. A user's own `PostToolBatch` hook. The result for `UserPromptSubmit` and `SubagentStart` |
| Source, Go tests with a fake clock | The due time and the 8 h check, a late write, a missed refresh, a late delivery, a second generation, a stale file, a wrong launch, a dead agentd, a restart during a hold, a clock step, unreadable state, no path to exit code 2, no hold for a task or for Codex |
| Installed | One disposable session with three small subagents crosses three natural refreshes with Remote Control registered. No refused request in the hold, the length of each hold, and no tool side effect twice. A measured shell cost for an ordinary step |

The metric is refused requests per refresh. The baseline is December 24, 19:53: 17 in one
session, 7 of them from subagents.

## 7. Order

1. Part A of DESIGN-069 (OP1494) lands first. Both use the same launch file.
2. This build, in one story of its own.
3. One image with both, tried on one disposable session. It needs Tom's approval, as does
   each wider step. No running session is restarted for it.

Rollback is the previous image. The hook is not saved in the session's settings, and a
leftover hold file has an end time.

## 8. Open points

- Remote Control and a real model are untested with a held step. The model never sees the
  hold, because the hook adds no text.
- The fixture's hold was a file that the test removed. The timing rule of section 3 has
  not run in a pod.
- If the keeper's rule or the provider's login life changes, the 8 h check fails and holds
  stop. agentd logs that once per generation, so it does not go unnoticed.
