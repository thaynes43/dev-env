# DESIGN-077 | Hold agents between steps while the Claude login changes

**Status** Proposed, 2026-12-24, approved for the source build by an independent review in its third round. [OP1490](https://work.haynesnetwork.com/work_packages/1490), under OP1487. This is the separate design that part B of [DESIGN-069 section 5.5](069-shared-claude-token-invalidation.md) asks for. It authorizes no install.

**Extended 2026-12-29** ([OP1583](https://work.haynesnetwork.com/work_packages/1583), under OP1487): the same hold also covers a new prompt and a new subagent. See section 9. It authorizes no install.

## 1. Problem

The keeper refreshes the shared Claude login about every 5 h 20 m. The provider then
refuses the old login, and each pod has had the new one 4 to 100 s later. Claude Code gives up
about 2 s after a refused login. A main turn stops, and native subagents end as failed.
DESIGN-069 part A wakes the main session afterwards. It does not bring a subagent back.

This design lets agents wait between two steps until the new login is in the pod. It
protects a request that follows a batch of tool calls, when the hold covers the change.
The time of the change is predicted, so a hold is best effort. Part A stays as the
backstop.

## 2. Decision

agentd gives the session's Claude one more hook at launch, in the same `--settings` file
as part A. The hook runs on `PostToolBatch`: after a batch of tool calls and before the
next request to the model, in the main session and in native subagents. While agentd has a
hold open, the hook waits. Otherwise it returns at once. Section 9 adds two more events.

| Route | Evidence on Claude Code 2.1.354, loopback fixture | Decision |
| --- | --- | --- |
| Hold between steps | The provider refused the old login from the cut. `PostToolBatch`, main turn and three background subagents, gaps of 15 and 100 s: no request was refused, the first request after the gap used the new login, and each tool ran once. A failed tool call gave the same result at 15 s. `PostToolUse` gave the same at 20 s, also for a foreground subagent, and at 100 s. Without the hook the main turn and all three subagents failed | Chosen |
| Refuse connections in the gap, through a local relay | Turns finished through 140 s, some on their last try (PR 1359). The relay closed open tunnels at the cut. After it the CLI sent the old login first, which that fixture still accepted | Kept in reserve. It puts a relay in the path of every request, and it must first be tested against a provider that refuses the old login |
| Ask the kubelet to deliver sooner, with a pod annotation | Not tested | Kept in reserve. It could help sessions already running and every kind of request. It shortens the gap and does not close it, and it needs a new keeper signal and a new writer in the operator |

It needs no keeper, operator, network, access or CRD change. The credentials file and its
delivery stay as they are.

## 3. When a hold opens and closes

- **The time is predicted from the login.** The keeper refreshes when one third of the
  login's life is left, at its next look, and it looks about every 30 s. agentd already
  parses the expiry. With a life of 8 h the refresh is due 2 h 40 m before the expiry. The
  four refreshes up to 19:53:04 on December 24 were 5 h 20 m 3 to 4 s apart, and the login
  issued then expires at 03:53:04, 8 h later to the second.
- **The 8 h is an assumption.** The projection carries no issue time, so agentd cannot
  prove it, and it does not try to. If the life is longer, the refresh comes earlier than
  predicted. Requests can then fail as they do today, and a hold that opens after the
  refresh covers only what is left of the gap. If the life is shorter, a hold opens too early and can be
  wasted. Either can recur with each login, also after a change of the keeper's rule. The
  next rules bound the cost. The log shows it.
- **Opens** 15 s before the due time. **Closes** when agentd has itself written a newer
  generation's credentials with success, or 180 s after the due time. The generation
  receipt comes before that write and the auth history can miss it, so neither closes a
  hold. The longest delivery seen is 100 s. agentd opens nothing when it starts after the
  window, or while it does not know which generation is in use. At its start it removes a
  leftover hold file, and that generation's claim stays used.
- **At most one hold for each generation, in the whole session.** agentd keeps the highest
  generation that has had its hold in a small file on the session's volume. It saves that
  claim durably before it opens the hold. A failed save means no hold. A crash after the
  save costs that generation its hold.
- **A lost claim never grants a hold.** A new session's first generation can be held,
  because agentd saves an empty claim file once, before it saves the session's first launch
  record (`launch.json`). That record is on the same volume, stays for the session's life
  and is what makes a later start a resume today. When it exists, a missing, malformed or
  unreadable claim file is a loss, also during the first launch. agentd replaces it with a
  claim on the generation now in use. That generation gets no hold and the next one does.
  The same rule covers a session first resumed on an image with this feature.
- **At the limit agents go on.** Often the refresh has not happened and the old login
  still works, but agentd cannot know that. If delivery is late, requests fail as they do
  today and part A wakes the main session. A keeper retry adds a minute, so a retry with
  a slow delivery can outlast the hold. The next login gets its hold as usual.

## 4. The hook

- **The end is elapsed time, not a wall clock.** agentd writes one hold file, in one
  atomic step, to the pod's runtime directory, which is memory and not the session's
  volume. It names the launch, the boot, the generation and an end on the kernel's
  since-boot clock. The end never changes. A step of the wall clock can open a hold at a
  wrong time, but it cannot make one longer.
- The hook command first tests for the file in the shell, so an ordinary step costs one
  short shell start.
- **One call waits for one hold.** The hook keeps the identity and the end of the first
  valid file it reads. It looks again four times a second and never sleeps past that end.
  It returns when the file is gone, malformed, unreadable or a different one, when the end
  has passed, when the launch or boot differs, or after 200 s of its own. So a dead agentd
  cannot hold an agent past the end, and a later hold cannot extend a wait.
- **It is built to let the agent go on.** The launch command ends with `exit 0` when the
  helper fails or crashes, as long as the shell itself survives. Exit code 2 would stop
  the agent loop. The command is separate from part A's, whose code 2 has a meaning. The
  `timeout` in the launch file is 240 s, above the hook's own limit. What the CLI does at
  that timeout, and at an owner's interrupt, is a gate in section 6.
- It never reads the credentials file or a transcript, and prints nothing. The hook's
  `statusMessage` tells a person at the screen that the Claude login is changing.
- A user's own hooks still run. If hooks are disabled, there is no hold and agentd reports
  it once.

## 5. What it does not cover

- **Some requests that do not follow a tool batch.** These are a compaction, a turn that a
  `Stop` or `SubagentStop` hook continues, a request that a user's own hook makes, and the
  built-in web-fetch subagent, which takes this event's hooks from managed settings only. A new prompt, a turn started by a
  background notice and a new subagent are covered from section 9 on.
- **A request in flight at the change.** One accepted before the refresh is expected to
  finish: a session on December 24 recorded an accepted answer 3 s after a refresh. This
  is an observation, not a guarantee.
- **An unplanned refresh**, such as a login ceremony or an early recovery. Part A covers
  the main session.
- **Sessions already running.** The hook is given at launch, so a session gets it when it
  is next resumed on an image that has it. Codex sessions are not affected.
- **Explicit Remote Control continuations of retained tasks.** The login hold follows
  the original session mode. A task keeps its no-hold behavior when the owner opens
  an explicit Remote Control continuation.

The cost is a pause of up to 3 minutes and 15 s for each login, and only for an agent that
reaches a step boundary inside the hold. At the cadence seen on December 24 that is 4 or 5
times a day. The usual pause is the pod's delivery time plus up to 45 s.

## 6. Acceptance

| Stage | Evidence |
| --- | --- |
| Source, pinned CLI in the fixture | The `PostToolBatch` cases of section 2 from the repository's harness, checked for each worker, with a control that fails without the hook. Parallel tool calls. A user's own `PostToolBatch` hook. A hook the CLI ends at its timeout and a hook that crashes: the tool result still reaches the model. An owner's interrupt during a hold: the turn stays cancelled, unsent text stays, and the tool has run once. A result, not a build, for `UserPromptSubmit` and `SubagentStart` |
| Source, Go tests with a fake clock | The due time; the first generation of a new session; a longer and a shorter login life; a refresh before, inside and after the window; a missed refresh; a keeper retry; a late delivery and then a normal hold for the next login; a failed credentials write, which must not close the hold; a wall clock step in both directions with agentd stopped; a new hold file between two looks of a waiting hook; a stale, malformed or foreign hold file; a claim that is missing or corrupt during the first launch, after a restart of agentd and on a resume in a new pod; a claim that cannot be saved; an unknown generation; a crash between the claim and the hold, and between the credentials write and the end of the hold; a resume in a new pod during a hold; no path from a failed helper to exit code 2; no hold for a task or for Codex |
| Installed | One disposable session with three small subagents crosses three natural refreshes with Remote Control registered. No refused request after a tool batch while the hold covers the change, the length of each hold, and no tool side effect twice. Other refused requests are counted apart. A measured shell cost for an ordinary step |

The measure is refused requests per refresh: before the hold, during it and after it, and
after a tool batch or not. A refusal before the hold can mean an early change, a late arm
or another cause, and it stays unknown unless the log settles it. A new login that arrives
in time does not show when the old one ended. agentd logs one
line for each generation: held and released, reached the limit, armed late, or no hold and
why. The baseline is December 24,
19:53: 17 in one session, 7 of them from subagents.

## 7. Order

1. Part A of DESIGN-069 (OP1494) lands first. Both use the same launch file.
2. This build, in one story of its own.
3. One image with both, tried on one disposable session. It needs Tom's approval, as does
   each wider step. No running session is restarted for it.

Rollback is the previous image, for launches from then on. The hook is not saved in the
session's settings, and a leftover hold file has an end.

## 8. Open points

- Remote Control and a real model are untested with a held step. The model never sees the
  hold, because the hook adds no text.
- The fixture's hold was a file that the test removed. The timing rule of section 3 has
  not run in a pod.
- The prediction has no proof. A due time published by the keeper would remove the guess.
  It is a keeper change and is not asked for here.

## 9. New prompts and new subagents (OP1583)

**Why.** On December 29 Tom's phone showed two pushes from the Claude app: "Claude can't
run right now / Open the chat to see why". The text is not in Claude Code 2.1.354 or in this
repository, so Anthropic's app or service writes it. The same day a test session on 2.119.1
got a prompt during a login change. Its hold was open from 17:14:04Z to 17:15:11Z, and the
prompt was refused at 17:14:21Z, because a new prompt did not look at the hold. The wake
finished the work afterwards. A wake comes after the refusal, so it cannot prevent a push.
That a refusal causes this push is likely and not proved: the screenshot has no times.

**Decision.** The launch file gives the same command to two more events. The rules of
sections 3 and 4 do not change, and one hold still serves the whole session.

| Event | What waits | Fixture result, Claude Code 2.1.354, old login refused for 15 s |
| --- | --- | --- |
| `UserPromptSubmit` | A prompt from the owner or another session, a scheduled prompt, and the report of a background subagent or background command | No refusal. The first request used the new login and had the exact prompt once. A second prompt sent during the hold also arrived once. Escape ended the wait and sent nothing. The text, typed at the terminal, went back to the input line |
| `SubagentStart` | A new subagent's first request. Claude Code documents that it also runs when a subagent is resumed, and for each message to an in-process teammate | No refusal for a background subagent. The parent's next request had none either, through the `PostToolBatch` hold |

Without the added events, the same prompt and the same subagent were refused.

- The default limit of `UserPromptSubmit` is 30 s. The command sets 240 s, like the others.
  At a limit Claude Code sends the prompt.
- **Cost.** A prompt sent inside the hold waits for the new login, at most 3 minutes and
  15 seconds. The terminal says why; what the phone shows then is not known. Outside a hold each prompt costs one short shell start.
- agentd types a message once and does not wait for an answer, so a held prompt is not sent
  again.
- **Genuine failures still show, one step later when the new login is the broken one.** The
  hold has an end, and the request then goes out and is refused. agentd takes a request's
  time from the entry before it in the transcript, and that entry is dated before the hold.
  So it blames the old login first, and the generation's one wake says that the login was
  renewed. The wake's own request is then refused and is recorded against the new login.
  No further wake follows for that generation. This comes from the code and two probes, not
  from a run with a broken new login. In the probes the prompt's entry had the time from
  before the hold, and the wake's notice was a `user` entry with its own time, which agentd
  reads. A request held after a tool batch has the same limit since
  2.119.1. No alert changes.
- **Escape can drop a held prompt that nobody typed at the terminal**, such as a scheduled
  prompt, a background report or, not tested, a prompt from the phone. Claude Code
  documents that only typed text goes back to the input line. Before this change such a
  prompt was refused, but it stayed in the transcript and the wake could continue it. A message that agentd pasted goes back to the input line,
  and a later message would then join it. Both need an interrupt during the hold.

**Not covered:** the cases of section 5, a session on an older image, and the first login
change after a resume onto an image with the hold. Not tested: a
foreground subagent, a subagent resumed by its ID (the documentation says the event runs
then too), an interrupt of a prompt not typed at the terminal, and a held prompt sent
through Remote Control.

**Trial, December 29.** A session on 2.119.1 got the two extra hooks through its own settings,
with the image's own hold. At the natural change of 22:34:20Z a message from another session
arrived at 22:34:21.7Z, waited 42 s for the new login and ran once. No request was refused.
At that change five other sessions had refused requests, and Tom's phone showed five pushes.
The push count is from Tom's screenshot of 22:35:22Z (OP1583, note 15568). It does not name the
sessions, so one push for each session is likely and not proved.

**Acceptance on an image:** one session gets a prompt through Remote Control just after a
natural login change. There is no refused request, the prompt runs once, and Tom's phone
shows no push for that session.
