# Claude login hold verification

Run these from the repository root. The harness uses Claude Code 2.1.354, a fenced
loopback provider, a scratch HOME and synthetic logins. The second and third
commands use a locally built agentd.

```sh
env -i PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/hold.py
env -i PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/hold_cases.py --agentd bin/agentd
env -i PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/hold_measure.py --agentd bin/agentd
```

## Tool batch gate

The provider rejects the old login as soon as the gap opens. The 15 s and 100 s
cases each pass for the main turn and for each of three background workers.
The provider sees zero refusals in these cases. Each tool runs once, and its
result arrives in that participant's first request on the new login.

The 15 s failed-tool cases give the same result. Without the hook, the main turn
gets two refusals. Each of the three background workers also gets two refusals.
Both control runs exit with an authentication error.

## CLI edge cases

| Case | Observed result |
| --- | --- |
| Parallel reads | Both reads reached their start hooks before they were released. Both results reached the provider on the new login after one batch hold. Each read ran once. |
| User hook | The user hook and the launch's hold both ran once. The tool result reached the provider after the hold. |
| CLI timeout | The fixture set the timeout to 2 s. The helper exited and the tool result reached the provider while the hold file was still present. |
| Helper crash status | The fixture returned status 2 from the helper. The shell returned 0 and the tool result reached the provider. |
| Owner interrupt | The turn stayed cancelled after release, the draft stayed in the composer and the tool ran once. No request continued the turn or sent the draft. Two requests with title prompts carried no tool state. The first received a 401 during the hold and the second succeeded on the new login. |

## New prompts and new subagents

`hold_entry.py` refuses the old login for 15 s from just before the request under test.
A guarded launch has the hold on all three events. A control has it on `PostToolBatch` only.

```sh
env -i PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/hold_entry.py --agentd bin/agentd
```

| Case | Observed result |
| --- | --- |
| New prompt | No refusal. The first request used the new login and carried the prompt once. |
| Two prompts in one hold | No refusal. Each prompt arrived once. |
| New background subagent | No refusal. The parent's next request had none either, through the `PostToolBatch` hold. |
| Escape during the hold | The wait ended before the release. No request was sent and the typed text went back to the input line. |
| Controls: prompt, subagent | Each got two refusals on the old login. |

Three single probes with the same offline provider, on December 29. They are not cases of
the script.

| Probe | Observed result |
| --- | --- |
| Prompt of 300 KB, with the exact command of the launch file, which does not read its input | It arrived whole, once, at once without a hold and at the end of a 12 s hold |
| Background command that ends while the session is idle | `UserPromptSubmit` ran for its notice. The log has no times, so the order against the request is not known |
| Transcript entry of a wake's notice | Type `user`, with its own time. This run used the script's own wake hook, not agentd |

## Measurements

With a 3 s fixture gap, `UserPromptSubmit` delayed the first request by 3.042 s.
`SubagentStart` delayed the subagent's first request by 3.032 s. Both requests
used the new login and carried the exact prompt. The launch settings use both
events since OP1583.

Fifty measurements per command included starting and reaping the shell. With no
hold file, the helper never starts. These timings came from the source fixture.

| Shell | Plain exit median / p95 | Absent-file test median / p95 |
| --- | --- | --- |
| `/bin/sh` | 1.207 / 1.708 ms | 1.222 / 1.448 ms |
| `/bin/bash` | 1.220 / 1.647 ms | 1.254 / 2.170 ms |

The installed check is the disposable Remote Control session described in
[DESIGN-077](../../designs/077-hold-agents-during-login-change.md#6-acceptance).
