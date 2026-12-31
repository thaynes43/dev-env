# DESIGN-078 | Keep heavy build and test jobs inside the session's memory

**Status** 2026-12-28: stage 0 applies to new work orders, stages 1 and 2 are merged and proved, the runner (stages 3 and 4) is deferred and not built. See section 8. [OP1553](https://work.haynesnetwork.com/work_packages/1553), under OP1475. It adds to [DESIGN-076](076-session-memory-guard.md), whose guard is built and off.

## 1. What happened

On 2026-12-28 the task session `dev-env-1228-211116` (size S, 4 GiB) was killed for memory while it fixed PR 1375. All times are UTC.

| Time | Reading |
| --- | --- |
| 21:26:30 | Working set 1.67 GiB |
| 21:26:45 | 2.82 GiB |
| 21:27:00 | 3.58 GiB, the first sample above 85% |
| 21:27:15 | 3.98 GiB, 99.5% of the limit. It stays there |
| 21:27:15 to 21:30:10 | Resident memory is flat at 3.81 GiB and CPU use is about 0.09 cores. Disk reads rise to about 250 MiB/s |
| 21:28:13 | The warning `DevEnvSessionMemoryHigh` fires |
| 21:30:10 | A `git` process asks for memory and the kernel kills the whole container |

The kernel counted 3.90 GiB of anonymous memory and 6 MiB of file cache. With no cache left, every process kept reading its own program code back from disk. The session was stuck for three minutes before it died.

The kernel's process list lost its last lines, so the largest process is not named. The session had reported "the local lint" as running at 21:29:44, and `make lint` alone reaches the size seen (section 2). That makes it the likely cause, not a proven one.

The code was safe, because it had been pushed at about 21:29. HOME and the worktree survived, because the container restarted in the same pod. The running task did not survive: a headless task is never resumed.

## 2. What the evidence says

**One command needs more than the whole session has.** `make lint` of this repository, measured on 2026-12-28 at main 301e1104 in an 8 GiB session, alone, with two CPUs at low priority:

| Run | Peak of the job | Peak of the whole session | Time |
| --- | --- | --- | --- |
| No limit, all caches empty | 4.34 GiB | 5.14 GiB | 219 s |
| No limit, Go cache filled | 4.30 GiB | 5.12 GiB | 80 s |
| No limit, Go cache filled, again | 4.48 GiB | 5.35 GiB | 44 s |
| `GOMEMLIMIT=2GiB` | 2.02 GiB | 2.84 GiB | 69 s |
| `GOMEMLIMIT=2GiB`, again | 2.08 GiB | 2.93 GiB | 82 s |
| `GOMEMLIMIT=1500MiB` | 2.01 GiB | 2.88 GiB | 94 s |

The first number is the anonymous memory of all processes of the job, read once a second. The second is the working set of the container. All runs found the same thing: 0 issues. The linter is one Go process. `--concurrency 2` limits its CPU use and not its memory. Go's own limit, `GOMEMLIMIT`, makes it clean up earlier. It can cost some time: 69 and 82 seconds with it, 80 and 44 without. In the one run with 1500 MiB the peak was the same, so a lower limit saved nothing there. When nothing has changed since the last run, the linter answers from its cache in 2 seconds with 0.1 GiB. That is why the problem comes and goes.

**The tests are not the problem.** One full `make test` peaked at 1.35 GiB for all its processes together, envtest servers included, and 2.48 GiB for the whole session. It took 693 seconds. That run ended with exit code 2, because three tests in `internal/agentd` failed. The coordinator who measured puts this down to the measuring script, which did not clear up the finished processes it had adopted. The evidence is three short runs of only those tests, by the same coordinator: they failed again under that script, passed without it, and passed under a version whose only difference is the clearing up. The review did not repeat these runs. Section 3.2 uses that lesson.

By addition, not by measurement: the highest session peak of the linter plus the 1.35 GiB of the tests is about 6.7 GiB without the limit (5.35 + 1.35) and about 4.3 GiB with it (2.93 + 1.35). So they should not overlap at size S.

In the 14 days before, at least ten other dev-env sessions and one haynes-ops session peaked between 4.4 and 5.9 GiB. All of them had more than 4 GiB. No size S session could have held those peaks.

**The warning, as it was that day, could not have helped.**

1. It came 117 seconds before the kill. 60 of the seconds before it were spent on the rule's `for: 1m`. The rule already reads a 5 minute peak, so that wait mostly adds delay (section 3.6).
2. Nobody receives it. It pages nobody, by design. The automated responder reads Alertmanager, but acts on critical alerts only. Homepage counts it among all firing alerts.
3. The agent could not have acted. It was waiting for its own tool call, and a headless task cannot be interrupted by a message.

**A rescue at that moment is dangerous.** The rescue runs `git`, and a small `git` allocation is what set off this kill. Anything that saves work must run before the job, not during the squeeze.

So the decision has to be made inside the pod, within seconds, by something that is not the agent. It must also be small enough to be safe without asking anyone. The coordinator's part comes afterwards.

## 3. Proposal

Prevent it first. That is one line, and for this repository it is enough by the numbers above. The rest of this section designs the second line of defense, so that it is ready when a job appears that cannot be capped. The recommendation is not to build it yet (sections 5 and 8).

### 3.1 Give the linter a memory limit

`make lint` sets `GOMEMLIMIT=2GiB` for the linter only, through `LINT_GOMEMLIMIT` in the Makefile. CI runs the same target. In the measured session it kept the total at 2.9 GiB, which is 72% of a size S session.

It is a soft limit. As the code grows, the linter will need more than 2 GiB. It then slows down and passes the limit.

It is on main since 9b5d9b17. A branch older than that needs `GOMEMLIMIT=2GiB make lint`.

### 3.2 A runner that stops only its own job

Add `scripts/bounded-run` to this repository. `make lint`, `make test` and the other Go targets that load the whole module start their job through it. An agent can put it in front of a plain `go test` too. It needs no image, operator, fleet or permission change.

| Step | What it does |
| --- | --- |
| Before | Reads the pod's memory limit. With no finite limit, as in CI or on a Mac, it runs the job unchanged |
| Before | Takes a lock, so only one heavy job runs in a pod at a time. A second one is refused with a message |
| Before | Refuses the job if the free memory is below the job's measured need |
| Before | Writes the checkpoint record (3.3) |
| During | Reads the working set twice a second: two small files, no processes started |
| Stop | At 80% of the limit in two readings in a row: asks the job to end, and forces it after 3 seconds. At 90% in one reading: forces it at once |
| After | Exits with code 75 and one last line that says what happened and what to do next |

It stops its own descendants and nothing else. It never looks for processes by name. The envtest API servers and etcd run in process groups of their own, so stopping the job's group would leave them holding memory. The runner therefore marks itself as the parent that inherits orphans (`PR_SET_CHILD_SUBREAPER`) and stops what it inherits. A small trial of this on 2026-12-28 stopped a grandchild in its own process group and left an unrelated process alone.

It must also clear up each adopted process as soon as that process ends. Without that, three of this repository's own tests fail (section 2).

The agent sees an ordinary failed command. An estimate for this incident: memory passed 80%, 3.2 GiB, between the readings of 21:26:45 and 21:27:00, about three minutes before the kill. Whether the runner would have stopped the job in time, and the agent would have lived on, is for the trial to show (stage 4).

### 3.3 The checkpoint record

Before the job starts, the runner writes `~/work/<session>.heavy.json`: the job's label, start time, memory limit and use, branch, HEAD, whether HEAD is on the remote, and how many files have changes. After the job it adds the end time, the peak and the result.

It never commits, stashes or pushes. An automatic commit could publish a secret. It prints one line when there are unpushed commits, so that the agent can push first. It runs no `git` once the job has started.

### 3.4 Retry only where it can help, then ask

| Result | What the agent does |
| --- | --- |
| `go test` is stopped the first time | Runs it once more with `GO_PARALLELISM=1`. Fewer packages are then built and tested at the same time |
| The linter is stopped | Does not retry. `GO_PARALLELISM` limits only its CPU use, and a memory limit below 2 GiB saves nothing (section 2) |
| Any job is stopped with no retry left, or is refused at the start | Pushes its work, leaves that check to CI, and reports to its coordinator |

The report uses the routes that exist: `agent-run parent tell --kind blocker` when a session started it, and a tracker note when a person or Meatball did. The runner itself sends nothing.

### 3.5 What the coordinator decides

| The coordinator sees | Safe decision | Never |
| --- | --- | --- |
| A report that a job was stopped or refused | Accept CI for that check. Or let the task end, then start the follow-up at size M | Suspend or resize a running headless task: suspend ends it, and it does not resume |
| The warning, but no report | A job is running outside the runner. Look at the session and wait | Stop a process in someone else's session |
| A killed session | Check the pushed HEAD and the record, then start one new task from the pushed branch | Restart it blindly, or start a second worker on the same branch |
| A need for more than 8 GiB | Ask first. Place no 24 GiB session on talosw03 until its real memory is settled (OP1543) | Raise a size automatically |

### 3.6 Two small changes beside it

- **Start dev-env Go work at size M.** `--size M` exists today and is the default. The order for this kind of task should not ask for S.
- **Remove `for: 1m` from `DevEnvSessionMemoryHigh`.** In this incident the warning would have fired at about 21:27:13, a minute earlier. That is an estimate from the recorded alert. It stays a warning. It becomes a signal for the coordinator and not the thing that saves the session. Three cases then warn, for 30 minutes, that the wait kept silent, because the limit in use is reported for under a minute. Two are real peaks: one just before a pod ends, whose warning also shows after a resume, and one whose limit was missing and comes back for a moment. One is false: a jump in memory right after a raise in place, while the old limit is still reported.

## 4. What this does not cover

- Jobs started outside the runner, and other repositories. The dashboard session's kill on 2026-12-24 came from a browser test (OP1475 note 13740). `GOMEMLIMIT` does nothing for browsers or Node, so a runner would fit best there. That repository's owner would have to agree. Putting it in the image would be a fleet change with its own approval.
- A very fast runaway. At 4 GiB, growth above roughly 0.5 GiB/s can pass from 90% to the limit before the job is gone. That estimate needs a test. The guard of DESIGN-076 is meant for that case.
- **The guard might have missed this incident.** It needs one process to grow by at least 0.05 GiB/s at 4 GiB. Between 21:26:45 and 21:27:00 the whole pod grew by 0.051 GiB/s on average, and after 21:27:15 it did not grow at all. Its trial should include a job that fills the pod slowly and then stays there.

## 5. Options not chosen

| Option | Why not |
| --- | --- |
| The alert triggers an action through a webhook or the operator | A new automatic power over running sessions. It is also slower than the pod itself |
| agentd slows or stops jobs in every session | A fleet change. It would act on processes it did not start, which is what the held guard has to prove safe first |
| Pause the job (`SIGSTOP`) | A paused process keeps its memory |
| Resize or restart automatically | A restart ends a headless task. A bigger pod hides a job without a bound |
| Build the runner now | After stage 1, no measured job of this repository comes near the limit alone. It would be about 4 hours of work, and code that ends processes, for a case that is not there today |
| Let the kernel kill one process (`singleProcessOOMKill`) | A setting for the whole node, and the kernel may choose the agent. DESIGN-076 leaves it to Tom |

## 6. Tests

- Replay the readings of this incident, a fast runaway, and a job that stays just under the threshold, with fake memory files and a fake clock. No real memory pressure is needed.
- Start a child that starts a grandchild in its own process group. Stop the job. Both are gone, and a process that the runner did not start is still alive.
- With no finite limit, the job runs unchanged and its exit code passes through.
- Every test in this repository still passes when it runs under the runner.
- The lock, the refusal at the start, the record without any command line or output, and `git` never running after the start.
- One real run in a disposable size S session: `make lint` is stopped, and the agent, the pod and the restart count do not change. This needs its own approval.

## 7. Stages

| Stage | What | Approval |
| --- | --- | --- |
| 0 | Dev-env Go tasks start at size M | Meatball, as part of dispatch |
| 1 | `GOMEMLIMIT=2GiB` for the linter, in the Makefile | A small pull request here. The merge makes publish.yml build and sign new operator, portal, frontdoor and login helper images. Nothing installs them |
| 2 | Remove `for: 1m` from the warning, in haynes-ops | Its own approval, because it changes the live cluster |
| 3 | The runner, its tests and the `make` targets, in this repository | Not now. Review of this design, then a build story |
| 4 | The disposable size S proof of the runner | Its own approval |

Stage 1 is under an hour. Stage 3 is about 4 hours for one worker, size M. The runner ends processes, so a reviewer from another model family should check it. To undo any stage, revert its pull request.

## 8. Rulings

Meatball, 2026-12-28, OP1475 notes 14669 and 14685. The notes are the record.

| Stage | Ruling | Conditions |
| --- | --- | --- |
| 0 | Yes | Size M for dev-env Go tasks. Their orders ask for `GOMEMLIMIT=2GiB` and for lint and test one after the other. No running session is resized |
| 1 | Yes, the Makefile only (OP1555, PR 1377) | Green CI and an independent review on the exact head. publish.yml may build and sign its four service images. The signatures are checked afterwards, and the deployed pins stay as they are. No release and no rollout |
| 2 | Yes, as its own pull request (OP1556, haynes-ops PR 5574) | Threshold, severity, labels and no-page routing stay. Independent review and green CI on the exact head. The live state is compared before and after. Any new notification, security effect or downtime stops it |
| 3 and 4 | Deferred | The runner stays a design. This ruling does not approve building it later |

One measurement goes with stages 1 and 2: a real `make lint` with cold caches in one disposable size S session. The node's free memory is checked first, nothing runs beside it, and it stops early if memory comes near the warning threshold. The value of the warning's own expression is read during the run. No test fills memory, causes a kill or sends a page. Its result is kept apart from the replay of the incident in the rule tests.

**Result, 2026-12-28.** Stage 1 merged as dev-env 9b5d9b17 and stage 2 as haynes-ops b3e212e4. A disposable size S session then ran `make lint` once at 9b5d9b17, with cold caches and nothing beside it, from 23:40:50 to 23:48:07. It ended with exit code 0 and 0 issues. The linter peaked at 2.02 GiB and the whole session at 2.56 GiB, 64% of its limit, with no kill and no restart. Prometheus saw at most 62% in its 15 second readings, so the warning stayed silent. This shows that the linter fits. It does not show the warning firing: only the replay in the rule tests does that. File cache filled the limit 26 times during the run, and the kernel took it back each time.
