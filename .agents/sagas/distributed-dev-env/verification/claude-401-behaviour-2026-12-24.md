# Claude Code 2.1.354 file credentials and HTTP 401

OP1488 qualifies the file path for DESIGN-069 §5.2 and slice 4. OP1487
comment 13831 records a 4–100 s delivery gap after routine keeper refreshes.
[S-1](../backlog/00-spikes.md#s-1-claude-on-an-access-token-only-credential)
tested 2.1.292. This record uses the agent-image pin, 2.1.354, with the full model ID `claude-sonnet-5-6`.

## Reproduce

Run from the repository root on Linux x86-64 with Landlock ABI 4 or later,
seccomp notification support and Claude Code 2.1.354 on `PATH`.

```sh
nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/run.py
```

The standard run took 38 seconds for 31 cases. The all-reset case runs
separately because the default retry schedule takes about three minutes.

```sh
nice -n 19 python3 -B .agents/sagas/distributed-dev-env/verification/claude-401/run.py --long-reset
```

Each case uses its own loopback port and scratch home. The runner launches at
most two CLIs. Each inherits an empty environment with an explicit allowlist,
a dead proxy and a loopback base URL. The Linux fence supplies TCP sockets
bound to `lo` and permits connects only on the fixture port. The first check
proves the local route works and rejects other ports, interface changes, UDP,
and reconnectable Unix datagrams. The second check verifies the CLI version
and sees token A in the first successful Messages request. Its only source is
the scratch file. The session pod denied a prototype's process-memory read.
The final fence supplies sockets directly.

The provider streams scripted Messages replies and returns a synthetic
`authentication_error` with HTTP 401 after the cut. The replacement is an
access-only file written by atomic rename. The runner emits JSON lines with
monotonic times, token labels A and B, request counts and selected fixture
fields. It counts filesystem access events for the scratch credential between
requests. Concurrent events can coalesce. The provider shape follows the
[Claude API errors reference](https://platform.claude.com/docs/en/api/errors).

## Answers

| Question | Result and recorded evidence |
| --- | --- |
| 1. File-mode retries and recovery edge | Without a swap, the main, foreground and background tests each sent two A requests. The second came 0.590, 0.582 and 0.588 s after the first, respectively. In each isolated run an inotify access preceded the second request. The main test also saw a final file access after its last 401. A 0.201 s swap made the second request send B. A later swap could produce a third request on B after two A rejections. With the full model ID pinned, the main survived a gap of 1.710 s and the foreground subagent survived 1.775 s. The three main edge runs at 1.709 s produced two successes. The three subagent edge runs at 1.841 s failed. An earlier suite observed both survive 1.776 s. An exact maximum for every turn is **Unknown**. |
| 2. Settings | `CLAUDE_CODE_OAUTH_401_WAIT_MS=60000` still gave two A requests. The main exited at 1.913 s and the foreground subagent had already failed when the file changed at 2.300 s. The public `CLAUDE_CODE_MAX_RETRIES=0` setting kept two A requests but shortened the first interval to 0.260–0.278 s and the all-A run to 0.670 s. A swap at 0.401 s produced a third request and succeeded at 0.547 s. `CLAUDE_CODE_MAX_RETRIES=4` and `CLAUDE_CODE_RETRY_WATCHDOG=1` each gave two A requests and ended at 1.728 s and 1.795 s, respectively. The public watchdog covers capacity errors. No tested setting extended the 401 recovery window. |
| 3. Transport failure | The full TCP reset run sent 11 attempts, 10 retries, over 171.345 s and 178.724 s in two runs. In the swap case, resets at 0 and 0.620 s carried A. The file changed at 0.802 s. The request at 1.848 s carried B and succeeded directly. The unchanged-file reset retry had zero scratch-file access events. The B request had one. The follow-up in Question 10 measures TCP refusals. |
| 4. Parent result and ID | Foreground returned an Agent `tool_result` with `is_error: true` and string content. It carried the API termination message, fixture authentication detail and the ID that matched the sidechain filename. Background returned an asynchronous launch `tool_result` with an `agentId` in its content. The failure notification carried `task-id`, `tool-use-id`, `output-file`, `status` and `summary`. Its status was `failed`, the summary carried the fixture error, and `task-id` matched the sidechain ID. This agent had only produced tool calls before failure. |
| 5. Resume one and three | In the one-agent foreground and three-agent background runs, the replacement let the parent issue `SendMessage` to the IDs visible in its request context. Each request still had five wire messages. The resume marker arrived as a new text block in the existing user message that carried the Bash result. Each resumed request carried the original prompt, the previous Bash call, its result marker (`fixture:marker-one`, `fixture:marker-two` or `fixture:marker-three`) and the new resume marker. All four workers finished in their respective runs. The marker files showed one Bash execution each. |
| 6. Stop hooks | The 401 fired one subagent `StopFailure` per failed subagent with `error: authentication_failed` and the synthetic error in `last_assistant_message`. `SubagentStop` was observed after each successful resume. The concurrent failure case recorded three of each, in that order by phase. Field names are below. |
| 7. Sidechain files | The error assistant row had `isSidechain`, `isApiErrorMessage`, `apiErrorStatus`, `apiErrorType` and `error`. Resume appended a user row and a normal assistant row under the same ID. The original error row remained. The `.meta.json` key set was the same after failure and after completed resume in the observed runs. Fields are below. |
| 8. Parent also fails | With A still on disk, the background worker and then its parent each received two 401s. The parent emitted an error result and its own `StopFailure`. After the swap, the same CLI's next user turn included the earlier Agent result and failed notification with the matching ID. `SendMessage` resumed the worker and it finished on B. This establishes same-process next-turn recovery. Restart and Remote Control are **Unknown**. |

The public settings in row 2 are described in the
[Claude Code environment variables reference](https://code.claude.com/docs/en/env-vars).
`CLAUDE_CODE_OAUTH_401_WAIT_MS` is undocumented in that reference.

## Timing around the edge

Times are seconds from the first rejection. `A/401` and `B/200` are wire
observations. A scheduled swap after CLI exit was cancelled. Bisection
locates a band because retry timing varies.

| Target | Scheduled gap | Result | Subsequent requests |
| --- | ---: | --- | --- |
| Main | 0.200 | Survived | B/200 at 0.564 |
| Main | 1.250 | Survived | A/401 at 0.530, B/200 at 1.602 |
| Main | 1.512 | Survived | A/401 at 0.579, B/200 at 1.601 |
| Main | 1.643 | Survived | A/401 at 0.618, B/200 at 1.783 |
| Main | 1.775 | Failed | Final A/401 at 0.583 |
| Main | 1.709, three repeats | Survived two of three | Final A/401 at 0.528 in the failure. B/200 at 1.718 and 1.769 in the successes. |
| Foreground subagent | 0.200 | Survived | B/200 at 0.605 |
| Foreground subagent | 1.250 | Survived | A/401 at 0.588, B/200 at 1.637 |
| Foreground subagent | 1.775 | Survived | A/401 at 0.628, B/200 at 1.789 |
| Foreground subagent | 2.037, 1.906 | Failed | Final A/401 at 0.577, 0.547 |
| Foreground subagent | 1.841, three repeats | Failed all three | Final A/401 at 0.606, 0.516, 0.555 |

The 2.300 s bracket failed for both targets. The main survived a 1.776 s
swap in the earlier run and failed at the same measured gap in this run.

One all-reset run sent its requests at 0, 0.584, 1.597, 3.939, 8.426,
16.922, 36.530, 72.823, 105.631, 139.188 and 171.345 s. All 11 requests
carried A. No access events were observed between those requests. The CLI
exited with code 1 at 171.459 s.

## Hook and journal fields

- Subagent `StopFailure` had `agent_id`, `agent_type`, `context_window`,
  `cwd`, `effort`, `error`, `hook_event_name`, `last_assistant_message`,
  `model`, `prompt_id`, `session_id` and `transcript_path`. The main
  `StopFailure` had the same observed keys with `agent_id` and `agent_type`
  absent. The `transcript_path` field was present on both.
- Successful `SubagentStop` had `agent_id`, `agent_transcript_path`,
  `agent_type`, `background_tasks`, `context_window`, `cwd`, `effort`,
  `hook_event_name`, `last_assistant_message`, `model`, `permission_mode`,
  `prompt_id`, `session_crons`, `session_id`, `stop_hook_active` and
  `transcript_path`.
- The error row in `subagents/agent-<id>.jsonl` carried
  `isSidechain: true`, `isApiErrorMessage: true`, `apiErrorStatus: 401`,
  `apiErrorType: authentication_error`, `error: authentication_failed` and
  `failedResponseHadNoToolCall: true`. Other keys included `agentId`,
  `apiErrorParams`, `message`, `parentUuid`, `requestId`, `sessionId`,
  `timestamp`, `type` and `uuid`. After the send, new `user` and
  `assistant` rows included `agentId`, `isSidechain`, `message`,
  `parentUuid`, `timestamp`, `type` and `uuid`. The new assistant row
  had no API error fields. Each journal kept one original error row and one
  original Bash call.
- The `agent-<id>.meta.json` keys were `agentType`, `description`,
  `finished`, `isBuiltIn`, `model`, `modelNotNamed`, `pickedEffortModel`,
  `requestNonInteractive`, `requestShape`, `spawnDepth` and `toolUseId`.
  The background cases also had `launchedWithDefaults`. The fixture found
  no error fields there. The journal supplies the error and later activity.

The public documentation describes the
[hook contracts](https://code.claude.com/docs/en/hooks) and
[subagent failure and resumption](https://code.claude.com/docs/en/sub-agents).
The synthetic cases qualify the pinned headless CLI. Production delivery,
automatic redispatch after a keeper refresh and installed acceptance are
outside this evidence.


## Follow-up transport and interactive cases

The standard suite still runs questions 1–8. Run these commands one at a time.
Each command starts at most two CLIs.

```sh
dir=.agents/sagas/distributed-dev-env/verification/claude-401
nice -n 19 python3 -B "$dir/transport.py" --long
nice -n 19 python3 -B "$dir/interactive.py"
nice -n 19 python3 -B "$dir/transport.py" --long --fault proxy
```

The interactive cases require tmux. The CONNECT cases require OpenSSL.
Use `--gap`, `--target` and `--fault` for a single transport case. Use
`--event` and `--state` for a single interactive case. Add
`--captures <directory>` to save the two synthetic SessionStart dialog
captures.

The long tests let each target run a marker-writing Bash call before the
outage. The tool holds its result until the fault is active. This puts retries
after a completed side effect. The refusal case removes the listener from
the same fenced port and confirms `ECONNREFUSED` before releasing the tool.
The reset case accepts the request and resets the TCP connection. Both allow
the first Messages request after transport recovery to reveal which file
token the CLI sends. The provider accepts either synthetic token in this
experiment. The token file changes at the same time the transport returns.


### Question 10. TCP reset and refusal

Each entry gives the recovery attempt and the time in seconds since the
cut. The first attempt starts just after the Bash gate releases. For the
three background workers, times are in worker order (one, two, three).
The provider counted resets per worker. For refusals, the CLI debug
log counted failed attempts and the provider recorded the recovered
requests.

| Gap | Fault | Main | Foreground | Three background workers |
| ---: | --- | --- | --- | --- |
| 30 s | Reset | 7 at 36.399 | 7 at 34.183 | 7 at 33.788, 36.305, 36.120 |
| 30 s | Refused | 7 at 37.316 | 7 at 33.023 | 7 at 35.781, 35.098, 35.180 |
| 100 s | Reset | 9 at 110.601 | 9 at 106.322 | 9 at 104.732, 108.165, 104.447 |
| 100 s | Refused | 9 at 101.903 | 9 at 109.363 | 9 at 108.667, 105.665, 104.889 |
| 140 s | Reset | 10 at 149.875 | 10 at 143.336 | 10 at 151.449, 10 at 145.609, 11 at 176.055 |
| 140 s | Refused | 10 at 146.149 | 10 at 146.989 | 10 at 149.321, 141.629, 141.855 |

All 30 target turns finished in 18 cases. The parent received completed
notifications from every background worker. Each target's Bash call
wrote one marker. Each subagent had one initial successful request.
The first restored Messages request always carried token A after a
refusal and token B after a reset. The fixture returned zero HTTP 401s.
Recovery when the restored endpoint rejects A is **Unknown** in this
transport matrix. These timings are individual observations under the
default retry schedule.

### Question 9. Background hook wakes in the interactive CLI

The fixture runs each CLI in a private tmux server and uses the same
loopback fence. The cold TUI with a HOME-only state seed stopped at its
connectivity check. The fence rejected the connection with `EACCES`.
The fixture starts with onboarding state in `CLAUDE_CONFIG_DIR` and
trust for its scratch folder.

All 12 cases ran on 2.1.354. Each hook wrote distinct stdout and stderr
markers when it saw B. The idle cases started a turn without typing
after the hook exited 2. The Messages request carried token B and marked
the prompt as a system notification, with the summary `Stop hook feedback`.
It carried stderr in the lines below.

| Hook and matcher | Idle wake after hook exit | Model-visible reminder |
| --- | ---: | --- |
| StopFailure, `authentication_failed` | 27 ms | `Stop hook blocking error from command "StopFailure:authentication_failed": fixture:rewake-from-stderr` |
| SessionStart, `startup` | 34 ms | `Stop hook blocking error from command "SessionStart:startup": fixture:rewake-from-stderr` |
| SubagentStart, `general-purpose` | 26 ms | `Stop hook blocking error from command "SubagentStart:general-purpose": fixture:rewake-from-stderr` |

Both dialogs stayed open after each hook exited 2. The fixture waited
at least two seconds and saw zero wake requests while either dialog was
open. After Escape dismissed the synthetic dialog, the same reminder
reached the provider within 71–84 ms in every case. The permission
command wrote zero markers. The 2-second hook timeout terminated each
waiting process after 1.947–1.965 s. Installing B after the timeout
produced zero wake requests.

The public hook reference says StopFailure ignores hook output and exit
code except for terminal sequences. On 2.1.354, the `asyncRewake` command
on this event woke the idle CLI and delivered its stderr.
[StopFailure reference](https://code.claude.com/docs/en/hooks#stopfailure)

The [question](claude-401/captures/question-open.2.1.354.ansi) and
[permission](claude-401/captures/permission-open.2.1.354.ansi) panes are
120 by 40 ANSI captures for OP1489. Both use synthetic text.

### Question 11. Loopback HTTPS CONNECT relay

The relay uses `HTTPS_PROXY` and accepts one CONNECT authority for the
loopback TLS provider. The fixture uses an ephemeral self-signed
certificate and trusts it only in the scratch CLI environment. The fence
allows the relay port and rejects direct connections to the provider port.
The relay closes the open tunnels at the Bash gate and returns HTTP 503
to CONNECT attempts during the outage. The token file changes before the
relay accepts new tunnels. The Messages endpoint accepts both synthetic
token labels.

| Gap | Main | Foreground | Three background workers |
| ---: | --- | --- | --- |
| 30 s | 7 at 34.491 | 7 at 36.766 | 7 at 33.116, 34.969, 37.267 |
| 100 s | 9 at 104.795 | 9 at 100.429 | 9 at 109.931, 104.272, 114.365 |
| 140 s | 10 at 140.196 | 11 at 171.938 | 11 at 173.432, 10 at 144.486, 10 at 143.668 |

All 15 targets finished in nine cases. Each target's Bash call wrote
one marker. Each first restored Messages request carried A. The relay
closed 18 tunnels at the cuts and refused 126 CONNECT requests. The
140 s background case also had a parent retry sequence with a
ten-attempt limit. Its first restored request arrived at 140.267 s
on A. The workers used eleven-attempt sequences and each delivered
a completion notification.
