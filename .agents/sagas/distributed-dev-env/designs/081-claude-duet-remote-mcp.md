# DESIGN-081 | Claude Duet's own connection to dev-env

- **Status:** Proposed, 2026-12-29. Source and private proof may proceed. Nothing here is
  installed, and nothing becomes reachable from the internet, before Tom approves the
  hostname, the tool list and the limits in section 9.
- **Tracking:** Story OP1582 under Epic OP516. Coordinator: session dev-env-1229-153913.
- **Decision record:** [ADR-039](../adrs/039-claude-duet-remote-mcp.md).
- **Origin:** Tom, 2026-12-29 10:36 ET, recorded on OP1582: "Please get claude-duet (my
  Claude Duet assistant) its own connection to Dev Env, so it can run the board and my
  agents without me tapping to approve each message." And: "Stop and ask me once before
  anything becomes reachable from the internet. Show me the hostname, the tool list and
  the limits."
- **Builds on:** [DESIGN-060](060-meatball-front-door.md) (front door, CallerPolicy),
  [DESIGN-062](062-reaching-a-parent.md) (parent notes). Meatball's front door (OP528)
  keeps its host, bearer, account, policy, tools and behaviour.

## 1. Outcome

Claude Duet, running in Anthropic's cloud, calls one HTTPS MCP server at home. It reads and
edits the board, starts and stops its own coordinators, and exchanges messages with them.
Only Tom's Authentik account can sign in. Every action is recorded as `claude-duet`.

```mermaid
flowchart LR
  C[Claude Duet, Anthropic cloud] -->|HTTPS /mcp, access token| T[Cloudflare tunnel, traefik-external]
  Tom[Tom's browser] -->|sign in once| A[Authentik]
  C -->|code, refresh| A
  T --> D[dev-env-duet pod]
  D -->|claude-duet token| O[OpenProject]
  D -->|dev-env-claude-duet account| P[operator API]
  P --> S[coordinators Duet started]
```

## 2. What the source says today

Read at dev-env d10baac9, haynes-ops 5116febe and Authentik 2026.8.5, the deployed version.

| Fact | Consequence |
| --- | --- |
| CallerPolicy admits one front-door account and the policy name `meatball` is a constant (`callerpolicy.go`) | A second caller needs an operator and CRD change |
| `session_stop` is a DELETE: a reap, then clean-up removes the session | Duet stops with suspend and never gets DELETE |
| `authorizeLifecycleMutation` returns no error for every caller that is not a coordinator host | Adding suspend to a policy caller's route list alone would let it suspend **any** session. The ownership check is part of the change |
| Parent notes store and validate only Meatball's account, in the CRD, the store, retention and the `agent-run` client | All four learn the second account |
| `opwork groom` and `order` have no ownership or hold guard | Duet could rewrite the scope under a running agent of another lane. The front door has to check first |
| The front door accepts one static bearer | Duet gets a separate OAuth mode. A process runs one mode, never both |
| Authentik 2026.8.5 ignores the `resource` parameter and sets `aud` to the client ID | The exact resource audience comes from a scope mapping (section 4) |
| Authentik accepts a sign-in with no PKCE challenge, and accepts `plain` | An authorize-time policy requires S256 (section 4) |
| Authentik does not re-run application policies on a refresh. Disabling an account deletes its refresh tokens, so its next refresh answers `invalid_grant` (measured in CI, PR 1386). Scope mappings run for every token it issues | A disabled account is refused by Authentik. The mapping also re-checks the account each time and withholds the audience, so the server refuses if that deletion ever does not happen (section 4) |
| Through the operator API, any ordinary session can message, suspend, reap or read any other session | A coordinator of Duet's would hold every power Duet lacks. Its sessions become a fenced class (section 6) |
| A session's GitHub token has `contents: write`, which is also the right to merge | Duet's sessions get a read-only token and publish through the operator (section 6) |

## 3. Connector requirements

Checked 2026-12-29 against [Claude's connector authentication page](https://claude.com/docs/connectors/building/authentication),
the [MCP authorization specification 2025-11-25](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization)
and [Anthropic's IP page](https://platform.claude.com/docs/en/api/ip-addresses).

- Streamable HTTP over public HTTPS, port 443.
- No token gets `401` with `WWW-Authenticate: Bearer resource_metadata="…", scope="…"`.
- The metadata's `resource` equals the URL Tom types, path included. Claude uses only the
  first `authorization_servers` entry.
- Claude always sends S256. It requests the scopes in our challenge and adds
  `offline_access` when the issuer lists it. An expired refresh must answer `invalid_grant`.
- The redirect is exactly `https://claude.ai/api/mcp/auth_callback`.
- A person can enter their own client ID and secret. They cannot be edited later: changing
  them means removing and adding the connector again.
- Connector traffic comes from `160.79.104.0/21` **or** `153.61.216.0/21`. All Anthropic
  customers share these, so an address is never an identity.
- The issuer has to be reachable from the same ranges. Authentik already is, publicly.

## 4. Sign-in

Authentik issues the tokens. dev-env writes no token issuer and offers no dynamic
registration. One pre-registered confidential client exists for this server alone.

| Setting | Value |
| --- | --- |
| Client type, grants | confidential; `authorization_code` and `refresh_token` only |
| Redirect | the one URL above, strict match |
| Access and PKCE | one expression policy on the application, evaluated at every sign-in. It passes only for Tom's account, matched by the SHA-256 of its immutable ID, and only when a challenge is present with method `S256`. An error in it denies |
| Consent | explicit, so a silent redirect cannot approve anything |
| Subject | `user_uuid` |
| Scope `dev-env-duet` | its mapping returns `aud: [client ID, resource URL]`, and only while the account is active and is Tom's. Otherwise, or if it fails, the token has no resource audience and the server refuses it. It runs again on every refresh. A disabled account cannot refresh at all, and its last access token ends within 5 minutes |
| Lifetimes | code 1 minute, access token 5 minutes, refresh 30 days, rotated on every use |
| Signing | the existing RS256 key |

**The server checks every request, and any failure is the same 401.** RS256 only. A key
from a JWKS file mounted from git, so the pod makes no call to Authentik and cannot be
steered to another key. Exact issuer. `aud` contains the exact resource URL. `azp` is this
client. `scope` contains `dev-env-duet`. SHA-256 of `sub` equals the pinned value. `exp`,
`iat` and, when present, `nbf` hold within 30 seconds, and `exp - iat` is at most 10
minutes. A token with an `act` claim is refused, because it was issued to an actor. An ID
token fails because it has no `azp` or `scope`.

The pod never holds the client secret. Tom copies it from Authentik into Claude.

**Known limits of Authentik 2026.8.5.** A replayed refresh token is refused and logged, but
the newer token in that chain stays valid. A refresh thief also needs the client secret.
The disposable proof showed that both Authentik browser logout and administrator deletion
of the login session leave the refresh token usable. The rotated token's new access token
still works at the front door.

## 5. Tools

The Duet instance serves this list and nothing else. An unlisted name is `unknown tool`,
including names that exist for Meatball. It serves no MCP resources.

| Tool | Does | Bound |
| --- | --- | --- |
| `backlog_find`, `backlog_show` | search; read an item with its comments | the one project |
| `backlog_comment` (new) | add a comment | any item in the project |
| `backlog_create` | new story under an epic | search first |
| `backlog_groom`, `backlog_order` | edit scope, acceptance, constraints; priority | refused on a held item, or one another agent owns |
| `backlog_status` (new) | move an item between working statuses | never closes; never sets or clears a hold; same ownership rule |
| `coordinator_start` | start a coordinator on an item | section 6; refused on a held item or one another agent owns |
| `session_status`, `session_list` (new) | state and result | only sessions Duet started |
| `session_stop` | save the work and suspend | only sessions Duet started; keeps the volume |
| `parent_send` | send a message | only to a session Duet started |
| `parent_waiting`, `parent_read`, `parent_answer` | read and answer replies | only its own notes |
| `waiting_on_tom` | what needs Tom | read only |

Not present, on purpose: closing or deleting an item, reaping, resuming, logs, Secrets,
`kubectl` or a shell, grants, pull requests, any other caller's session, and
`standing_authority`.

The item check and a board write use one reading. The write carries that reading's
`lockVersion`, so a change in between is a conflict and nothing is written.

`coordinator_start` claims the item for `claude-duet` first, with that `lockVersion`, and
starts only when the claim succeeded. An item that is held, or that someone else took in
between, is a refusal and starts nothing. If the operator then refuses the start for certain,
the front door puts the item's owner and status back, with the lock from its own claim. If
the outcome is unknown, the item stays claimed and the answer says to look at
`session_list` first. A retry is a new start: once the operator has charged one, it counts,
even when it failed. Setting an item to `Ungroomed` with `backlog_status` also gives up
Duet's own claim, and is refused while one of its coordinators is live on that item.

**Comments.** `backlog_show` gives short excerpts with comment numbers. Pass
`comment` with the item ID to read one complete comment, up to 16 KiB. The front door
redacts the full text before making an excerpt.

**Message and reply.** `parent_send` returns the note's name. A coordinator's answer names
it in `inReplyTo`, so a reply is matched by name and UID, never by order.

**Stop.** `session_stop` asks the operator to suspend: rescue first, then the pod goes, and
the volume stays. It returns `stopping` after the operator confirms the request.
`session_status` shows `Suspended` and the rescue result. If the session's item number
is missing, the tool still requests suspension and reports that it skipped the comment.
The platform's usual retention applies afterwards (ADR-020).

## 6. Identity and limits

| | Claude Duet | Meatball, unchanged |
| --- | --- | --- |
| ServiceAccount | `dev-env-system/dev-env-claude-duet`, no Kubernetes rights | `dev-env-meatball` |
| CallerPolicy | `claude-duet` | `meatball` |
| OpenProject | its own user `claude-duet`, whose role has no transition that closes an item or sets or clears a hold | the shared agent user |
| Session profile | `duet` (new) | `dev` |
| Way in | public HTTPS with OAuth | home network with a bearer |

The CRD pairs each policy name with its account and profile, so neither policy can admit the
other's account. Proposed values:

| Limit | Value | Enforced by |
| --- | --- | --- |
| Models | `claude-opus-5-6`, and `claude-sonnet-5-6` for cheaper work. No Fable: its quota is shared with Tom. No Codex yet: see *Model login* | operator |
| Coordinator start hours | 07:00 to 23:00 Eastern. A coordinator already running finishes | operator |
| Spending | Daily and weekly budgets are running limits for all of Duet. The Console workspace’s monthly limit is the hard stop. A daily or weekly budget can be passed by at most what the open calls cost above their estimates, and then nothing more is admitted for that period | model gate and operator, with Anthropic enforcing the monthly limit |
| Weekly plan allowance | does not apply to Claude here, because the key is not on the plan. The 70 % cutoff stays in the policy for a later Codex | operator |
| Coordinators at once | 2 | operator |
| Hours each | 3. A worker ends no later than its coordinator's limit | operator |
| Workers each | 2 unfinished at once. A worker starts no session, so a coordinator's tree is never more than three | operator |
| Worker starts a day | 12 in any 24 hours, for all of Duet's coordinators together, from the same ledger and by the same rules | operator |
| Coordinator starts a day | 6 in any 24 hours, from a durable ledger. A start is charged before the session is created and is never given back: not by a suspend, a reap, clean-up or a failed create. A missing or unreadable ledger refuses every start | operator |
| Board writes and messages | 60 an hour after argument validation. A restart resets the limit | front door, in memory |
| Calls at once | 4, 90 seconds each | front door |

**A coordinator must not hold what Duet may not.** A coordinator is an agent with a shell.
Duet picks its item, can edit that item and can message it. So every power refused to Duet
is refused to its coordinators and to their workers by the platform, not by instructions
(Meatball, 2026-12-29, OP1582 #15263: Tom did not authorize an advisory ban on merging).

*The fence.* The operator marks a session `confined` when Duet, or a confined session,
creates it. The mark is set by the server, is never taken from a request, and cannot be
removed. It carries down to every worker. Suspending a coordinator suspends its workers too,
so stopping one leaves nothing running. The operator does not trust what a confined pod says
about itself. An executor pod holds its slot by owner UID until Kubernetes shows it gone
or stopped, even if the Session record is gone. Rescue-only hold pods use no executor slot.
The operator suspends a session that passes its hours, whatever its heartbeat reports.
Each operator replica allows a burst of four heartbeats per confined pod, with one
new heartbeat every ten seconds. Confined list reads share a burst of four per
pod and refill one every five seconds. A list request looks up each peer once.

| Power | A confined session | Enforced by |
| --- | --- | --- |
| Other sessions: message, read, log, suspend, resume, reap | only its own direct children; its parent only through parent notes; nobody else | operator, positive route list |
| Delete a session | refused, its own children included. It can suspend them | operator |
| Start sessions | a coordinator: on profile `duet` only, confined, inside its worker limit. A worker: refused | operator |
| Request or decide a grant, break glass, keeper login, schedules, session raise | refused | operator |
| `kubectl`, `flux`, exec, Secrets | The Kubernetes API refuses both executor tokens. The `dev-env-operator` token serves parent notes, workers and publishing. A separate `dev-env-model-gate` token serves model calls. Hold pods receive neither token | pod template |
| The shared volume: other sessions' logs, handoffs and rescues, and the memory files other agents load | not mounted at all. Confined rescues have their own claim, `dev-env-duet-rescue`, with a fixed size, and a pod sees only its own directory there. The operator never runs shelf work in a confined pod | pod template and operator |
| Model logins, the fleet's or Duet's own | none in the pod. Model calls go through the model gate. See *Model login* | operator, pod template and gate |
| The open web | not reachable. DNS and connections only to the operator, the model gate, GitHub and the Go module proxy, by name | network policy |
| Any other volume, mount or token | refused unless it is on the confined pod's positive list | operator |
| Household and in-cluster MCP servers | no tokens, and its network tier does not reach them | profile and network policy |
| Merge, push, change a workflow, enable auto-merge, comment as the bot | it has no GitHub token. It clones the public repository without one, and reads its own pull request through the operator | nothing to use |
| Deliver code | `agent-run publish`, below | operator |
| Board | no token and no network path. The front door puts the item's text in the brief, as data. The session reports to Duet in parent notes, and Duet writes to the board | nothing to use |

*Model login.* An agent with a shell can read any login in its pod, and could take it away and
use it outside every limit above. So a Duet session holds none. A small server, the **model
gate**, runs outside the session, in `dev-env-system`. The session sends its model calls there
with its pod token for the model gate audience. The operator uses that token only as the
subject of a gate check. The gate adds the real credential and forwards Messages and
token-count calls for allowed models. A call ends by the earlier of the session deadline
and 20 minutes. A stop cuts an open stream within 15 seconds. The gate retries a failed
operator check while the current lease holds. A terminating gate gives existing calls up
to three minutes to finish and can recheck or settle only its own open reservations.
Transient refusals to new calls are retryable. The ledger charges the day and week of
settlement. Input estimates reuse prior usage only for the same conversation in the same
session. This is the pattern in
[Anthropic's deployment guide](https://code.claude.com/docs/en/agent-sdk/secure-deployment).

The gate's credential is a Claude Console API key in a workspace of its own, never the fleet's
login. It is documented, can be withdrawn alone at any time, and the workspace has its own
monthly spend limit. It is **billed per token, on top of Tom's plan**; the monthly API credits
in a Max or Ultra plan do not cover Claude Code. The gate also keeps a daily and a weekly
budget in dollars. See the [model gate runbook](../../../../docs/duet-model-gate.md) for the deployment inputs and spend rules.
A `claude setup-token` was considered and dropped: Anthropic documents
neither this use nor how to withdraw one (Meatball, OP1582 #15529).

Codex has a single login, owned by the keeper, for all sessions. Codex models stay off for Duet
until it has a login of its own and a gate for it. That is a later story.

*Publishing.* `agent-run publish` sends the changed files to the operator. The operator holds
the only write token and has no code that merges. For the calling session it can do exactly
this: add a commit to branch `duet/<that session>`, and open or update that branch's pull
request. It never forces, deletes or touches another branch. It works only in the session's
own repository and only if that repository is on Duet's publish list. It uses GitHub's data
API, so it never runs git on what an agent sends. The worktree submits its complete change
against a base on the default branch that carries the current workflow tree. See the
[operator configuration and workflow audit](../../../../docs/session-publish.md).

The session's base commit must be the default branch's tip or an ancestor of it, with the
same `.github` tree as the tip, so an old workflow file cannot come back on a branch. Each
publish sends the whole change against that base, and the branch gets exactly the base plus
those files.

It refuses, at any depth and in any spelling a file system would fold to it: `.github/`,
`.claude/`, `.codex/`, `.agents/skills/`, `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md`,
`AGENTS.override.md`, `.mcp.json` and `.gitmodules`. Those files steer CI or another agent.
A path that reaches one of them through a symlink is refused too, and so is any path the check
cannot decide. It defuses `@` mentions, because a mention by the bot starts the Claude workflow.

*Publish list.* It starts with **dev-env only**. Opening a pull request runs that branch's
code in CI. In dev-env one of those jobs is not safe for this: the advisory Claude review
holds a login token, may write to pull requests and reads the branch. It has to skip
branches that start with `duet/`, before the route is switched on. The mention workflow
must also skip Duet pull requests before it loads the Claude login. Both guards belong on
the default branch before a repository joins the publish list. A confined session
cannot change that rule, because it cannot change a workflow. Step D checks every other job.
In haynes-ops several jobs hold the right to publish packages, so a pull request there would
be an indirect power. A repository joins the list after its workflows are checked.

A session can publish 12 times in a run, and all of Duet 6 times an hour, because the write
token shares its GitHub request limit with every other session's. The request and the
GitHub base tree must pass read-only checks before the publish takes a fence and spends
a charge. It checks the remaining charge budget before contacting GitHub. The ledger
allows 30 GitHub attempts per hour across Duet and 10 per session. On each operator
replica, a confined pod can make a burst of six publish requests and gets one additional
attempt every ten seconds.

No new GitHub App and no change to a `main` rule is needed. The write token is down-scoped from
the existing App. Creating it is an access change and waits for the gate.

**Fallback.** If any row above cannot be proven, Duet does not get coordinators that write
code. It may then start only read-only or design work until a reviewed alternative exists.

*Rescue.* A rescue runs Git on files a hostile agent wrote, so it takes no setting, hook or
filter from them. A hold pod has no model or GitHub login. Its outer deadline is 15 minutes.
The container's 150-second limit starts after image pull and volume attach.
The hold keeps its lock in its private runtime directory and runs no agent stop.
If the hold or its exec ends without a report, including after an operator restart,
the operator tries again in a fresh pod, for at most three attempts. Each attempt
has its own stamp. A blobless session clone can fetch missing objects from its trusted
origin into the private Git directory before bundling. A failed rescue keeps the volume.
A partial rescue publishes any safe bundles with an incomplete manifest that names
missing work. Four HOMEs still held after a failed rescue pause Duet starts.

**What remains.** A confined session can waste its
budget, write poor code or tell Duet untrue things. Code on a `duet/` branch is to be read, not
run, outside CI: another agent that ran it would run it with its own rights. The pull request says
so in its first line. It can also fill
`dev-env-duet-rescue`. Then rescues in Duet's own trees fail, with the usual critical alert,
and their volumes are kept; no other session's rescue is touched. The claim's size does not
limit the number of files. The shelf removes a confined session's whole directory once its
Session has been gone for the prune age, by a time the shelf recorded itself, whatever the
directory contains. It refreshes the live list before removing anything. Ordinary sessions
cannot start from a confined bundle. A person can verify and copy the bundle through the shelf
and fetch its refs into a private clone. See the [confined rescue runbook](../../../../docs/confined-rescue.md).
Merging
stays with someone else. A `duet/` branch gets no automatic Claude review, so whoever merges
it has to review it.

## 7. Audit, redaction and the off switch

- **Audit.** One JSON line per request, refused ones included: audit ID, time, caller `claude-duet`,
  hashed subject and token ID, tool, item or session, outcome, duration and Cloudflare ray.
  Never a token, an argument's text or a result. Server diagnostics use the same audit ID.
  OpenProject shows the `claude-duet` user
  and the operator logs its account.
- **Redaction.** Everything returned passes one scrubber: OpenProject, GitHub, Anthropic and
  OpenAI token shapes, JWTs, PEM private keys and bearer headers. It is a net, not proof:
  board text is already meant to be free of secrets.
- **One off switch.** ConfigMap `dev-env-duet-switch`, key `enabled`. Read on every request.
  Anything but `true`, or no file, answers 503 before any token is looked at. A change in
  git takes effect within about two minutes of the reconcile. The model gate uses the same
  switch and closes active streams when it reads the change. Coordinators remain present
  until they are suspended or reach their hours. Section 9 has the full stop.
  Disconnecting the connector in Claude also ends its use.
- **Logging out is not an off switch.** After Tom logs out of Authentik, or an administrator
  deletes that login session, Claude's connection keeps refreshing (measured in CI, PR 1386).
  What ends it: the switch, disconnecting in Claude, or disabling the account. Section 9 tells
  Tom this.

## 8. Network and pod

- Host `dev-env-duet.haynesnetwork.com`, by the cigar-journal path: Cloudflare tunnel, then
  traefik-external. Only `/mcp` and `/.well-known/oauth-protected-resource/mcp` are routed.
- The front door also checks `Cf-Connecting-Ip` against the two Anthropic ranges on `/mcp`
  only. That header can be forged from inside the home network, so it is an extra layer and
  never an identity. Tom's browser talks to Authentik, not to this host.
- Rate limit at the edge route, per client address.
- Ingress only from traefik-external. Egress only to DNS, the operator and OpenProject.
- Non-root, no privilege, all capabilities dropped, read-only root, no escalation,
  RuntimeDefault seccomp, no Kubernetes token except the operator-audience one, one replica,
  CPU and memory limits.
- No session can exec into this pod: the identity guard already refuses every session in
  `dev-env-system`, so the exec guard's list needs no new entry.

### Threats

| Threat | Answer |
| --- | --- |
| Someone finds the URL | 401 and public metadata only |
| Another person signs in | the expression policy on Tom's ID, the same check on every token, and the pinned subject at the server |
| A token for another app is used here | exact audience, client and scope |
| Someone links their own Claude to this server | they lack the client secret; consent is explicit |
| Code interception | S256 required, one strict redirect, one-minute code |
| Stolen access token | 5-minute life; off switch |
| Board text or an agent's reply tries to steer Duet | the tool list and limits hold whatever Duet is told; its text is data to agents |
| Duet meddles with other lanes | own sessions only; ownership and hold checks on edits |
| Duet's caller reaches Meatball's sessions or notes | account and policy UID bound on every read |
| Runaway use | starts a day, hourly writes, four slots, dollar budgets |

## 9. The one question for Tom

Asked once, after the private proof and the independent reviews passed, and before any
identity, login, route or network change is applied. This is the exact proposal.

| | Proposed |
| --- | --- |
| Address | `https://dev-env-duet.haynesnetwork.com/mcp`, reachable from the internet. Only Tom's account, signed in through Authentik, gets past the sign-in |
| Tools | the 16 in section 5 |
| Models | Opus 5.6 and Sonnet 5.6. No Codex, no Fable |
| Coordinators | 2 at once, 3 hours each, 6 starts in 24 hours, started between 07:00 and 23:00 Eastern |
| Helpers | 2 at once for each coordinator, 12 starts in 24 hours for all |
| Money | a Claude Console key of its own, billed on top of the plan: 40 dollars a day, 150 a week, and a hard limit of 400 a month at Anthropic |
| Board writes and messages | 60 an hour. Stopping a coordinator is never limited |
| Code | pull requests in dev-env only, on `duet/` branches, 6 an hour. It cannot merge |

*Where the money figures come from.* Measured on 2026-12-29 at list prices: a coordinating
Opus session used about 4.70 dollars an hour, and each of three long reviews 8 to 11 dollars.
So a coordinator costs roughly 15 dollars for its three hours alone, and 35 to 40 with two
helpers. A daily budget under 35 dollars could make parallel calls wait for each other.

*New identities and tokens.* Created only after approval:

1. An OpenProject user `claude-duet`, with a role that cannot close an item or touch a hold.
2. An Authentik application `dev-env-duet`, for Tom's account only.
3. The ServiceAccount and CallerPolicy of section 6, without Kubernetes rights.
4. One more down-scoped GitHub token from the existing App, held by the operator alone.
5. A Claude Console workspace with one API key and the monthly limit. Only the model gate
   holds the key. Tom creates these, because they are billed to him.

*What Tom is told beside the limits.*

- Logging out of Authentik does not disconnect Duet. The off switch, disconnecting it in
  Claude, or disabling the account does. A token issued before the account is disabled works
  for at most 5 minutes; the off switch also stops that one.
- A daily or weekly budget can be passed by what the open calls cost above their estimate.
  The monthly limit is Anthropic's. Its documentation does not say how calls already open at
  that limit are treated.
- Duet's coordinators read text that others wrote and can be misled by it. What they can do
  is limited by the platform and not by their instructions.

After approval: provisioning by reviewed pull requests, then real denials from outside
(no token, wrong account), then Tom signs in, then one controlled run of read, comment,
start, message, reply and stop. The controlled run also withdraws the API key once, deletes
the gate pod during an open call, checks the network tier from inside a session, and turns
the switch off while a token is still valid.

**Full stop and rollback**, in this order:

1. Set the switch to off. No call gets in.
2. Turn the publish route off. Nothing more reaches a `duet/` branch.
3. Suspend Duet's running coordinators, which suspends their workers. Their volumes stay.
4. Remove the `duet` Kustomization from git, which prunes the route, pod, policy and network
   rules. Without the policy the operator refuses every start and resume in Duet's tree.
5. Remove the operator's write token for `duet/` branches, and the Authentik blueprint
   entries with `state: absent`.

**Before an operator is rolled back** to a version without the fence, no confined Session may
exist and the `duet` profile must be out of the templates. That older operator ignores the
mark, so it would give a confined session ordinary rights, and it cannot read a template with
`kubernetesAccess`, which stops pod builds for every session. So: steps 1 to 4, rescue and
reap the confined sessions, remove the profile, then change the operator pin.

The CRD change is additive and stays. The start ledger stays, so a later return cannot begin
with a fresh count.

## 10. Delivery

| Step | Repository | Gate |
| --- | --- | --- |
| A. Operator and CRD: second caller, own-session suspend, limits, notes per account | dev-env | review, CI. Inert until a policy object exists |
| B. Front door: OAuth mode, Duet tool list, brief, audit, switch, and the private proof with a throwaway issuer | dev-env | review, CI. Inert until deployed |
| C. The fence: confined sessions, no Kubernetes token | dev-env | after A. Review, CI |
| C2. Worker totals, worker deadline, and suspend of the whole tree | dev-env | after C. Review, CI |
| C3. A separate, fixed-size claim for confined rescues, and removal of what a gone session left there | dev-env | after C. Review, CI |
| D. `agent-run publish`, and the change to `claude-code-review.yml` and `claude.yml` that skips `duet/` branches | dev-env | after C2. Review, CI. Off by default. Those workflow changes are on `main` before the route is switched on |
| G and H. Fixes from the second and third review, and a joint test of the real front door, operator and `opwork` | dev-env | after D. Review of the fixes, CI |
| J. The model gate, and confined pods without a model login | dev-env | after H. Review, CI. Inert until deployed |
| E. Private proof with a real, disposable Authentik 2026.8.5 in CI, using the real blueprint | dev-env | after B |
| F1. Copy of `config/crd/`, merged before the operator pin that needs it | haynes-ops | after A and C merge. Inert |
| F2. Manifests: pod, policy, start ledger, network, route, blueprint, rescue claim and its shelf mount, profile | haynes-ops | held draft. The profile change lands only after the operator that can read it runs |
| L, M and N. Fixes from the later reviews of the gate, the rescue and publishing | dev-env | after J. Review of the fixes, CI |
| I. Tom's approval | | section 9 |
| K. Install and live acceptance | haynes-ops | after I |

Step E has to show, against Authentik itself: no PKCE and `plain` refused, a wrong verifier
refused, the second account refused, exact `aud`, `iss` and `sub`, `state` returned
unchanged, a replayed refresh refused, a disabled account refused at its next refresh, and an
enabled account whose mapping withholds the audience refused by the server. The proof also
checks re-enable, the access token's signed lifetime, and the server's independent owner pin.
It records what browser logout and administrator session deletion do to refresh for section 9.
If one of these fails, the design changes. The requirement does not.

The new profile and the agent image that carries the new `agent-run` go in **one** templates
change. The template revision is a hash of the whole file, so any change to it marks running
sessions outdated and moves idle, unattached ones to a new pod on the same volume. One change
means one such move, and it is the same effect as an ordinary image pin.

A and B change shared code, so Meatball's behaviour is pinned by its existing tests, which
must pass unmodified.
