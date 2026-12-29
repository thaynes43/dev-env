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
| Authentik does not re-run application policies on a refresh | Removing Tom's access in Authentik does not end a live refresh chain. The off switch is ours (section 7) |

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
| Scope `dev-env-duet` | its mapping returns `aud: [client ID, resource URL]` |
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

The item check and the write use one reading. The write carries that reading's
`lockVersion`, so a change in between is a conflict and nothing is written.

**Message and reply.** `parent_send` returns the note's name. A coordinator's answer names
it in `inReplyTo`, so a reply is matched by name and UID, never by order.

**Stop.** `session_stop` asks the operator to suspend: rescue first, then the pod goes, and
the volume stays. It returns `stopping` and does not claim success. `session_status` shows
`Suspended` and the rescue result. The front door then writes one comment on the session's
item. The platform's usual retention applies afterwards (ADR-020).

## 6. Identity and limits

| | Claude Duet | Meatball, unchanged |
| --- | --- | --- |
| ServiceAccount | `dev-env-system/dev-env-claude-duet`, no Kubernetes rights | `dev-env-meatball` |
| CallerPolicy | `claude-duet` | `meatball` |
| OpenProject | its own user `claude-duet` | the shared agent user |
| Session profile | `duet` (new) | `dev` |
| Way in | public HTTPS with OAuth | home network with a bearer |

The CRD pairs each policy name with its account and profile, so neither policy can admit the
other's account. Proposed values:

| Limit | Value | Enforced by |
| --- | --- | --- |
| Models | `claude-opus-5-5`, `gpt-6-astra`. No Fable: its quota is shared with Tom | operator |
| Coordinators at once | 2 | operator |
| Hours each | 3 | operator |
| Workers each | 2 | operator |
| Starts a day | 6, counted from session records over 24 hours. Duet has no route that removes a record. If Tom or a coordinator reaps one of its sessions early, that start is free again | operator |
| Board writes and messages | 60 an hour | front door, in memory |
| Calls at once | 4, 90 seconds each | front door |

**What a coordinator can do that Duet cannot.** A coordinator is an agent with a shell. Duet
picks its item, can edit that item and can message it. So power that Duet's own tools lack
could be reached through one. On profile `dev` that power is large: the GitHub token, the
household MCP tokens, and a Kubernetes account that can exec into ordinary pods and delete
pods. Profile `duet` removes what can be removed, and its workers inherit it:

| Power | On `duet` | Kind of limit |
| --- | --- | --- |
| `kubectl`, `flux`, exec, pod delete | the pod gets no Kubernetes API token (new profile field) | enforced |
| Household and in-cluster MCP servers (Home Assistant, UniFi, Grafana, Plex and others) | no tokens, and its network tier does not reach them | enforced |
| Access grants | no standing policy names the profile; any other grant needs Tom | enforced |
| Board | its own mounted copy of the shared agent token, which `dev` reads through exec | same as today |
| Push a branch, open a pull request | yes, it needs this to deliver | intended |
| **Merge a pull request** | the same GitHub token can do it | **instruction only** |

- The brief for Duet's coordinators says: leave pull requests open and ready for review; do
  not merge, deploy, request grants, read Secrets or delete data. A message from the parent
  steers work inside the item and never authorises those.
- **For merging, the brief is not a lock.** GitHub gives push and merge one permission. A lock
  needs a second GitHub App, plus a rule on each repository's `main` that this App may not
  update it. That is a separate access change. Section 9 tells Tom this in plain words.

## 7. Audit, redaction and the off switch

- **Audit.** One JSON line per request, refused ones included: time, caller `claude-duet`,
  hashed subject and token ID, tool, item or session, outcome, duration and Cloudflare ray.
  Never a token, an argument's text or a result. OpenProject shows the `claude-duet` user
  and the operator logs its account.
- **Redaction.** Everything returned passes one scrubber: OpenProject, GitHub, Anthropic and
  OpenAI token shapes, JWTs, PEM private keys and bearer headers. It is a net, not proof:
  board text is already meant to be free of secrets.
- **One off switch.** ConfigMap `dev-env-duet-switch`, key `enabled`. Read on every request.
  Anything but `true`, or no file, answers 503 before any token is looked at. A change in
  git takes effect within about two minutes of the reconcile. Coordinators already running
  continue; stop them by name. Disconnecting the connector in Claude also ends its use.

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
| Another person signs in | binding to Tom's user, and the pinned subject at the server |
| A token for another app is used here | exact audience, client and scope |
| Someone links their own Claude to this server | they lack the client secret; consent is explicit |
| Code interception | S256 required, one strict redirect, one-minute code |
| Stolen access token | 5-minute life; off switch |
| Board text or an agent's reply tries to steer Duet | the tool list and limits hold whatever Duet is told; its text is data to agents |
| Duet meddles with other lanes | own sessions only; ownership and hold checks on edits |
| Duet's caller reaches Meatball's sessions or notes | account and policy UID bound on every read |
| Runaway use | starts a day, hourly writes, four slots |

## 9. The one question for Tom

Asked once, after the private proof and the independent review pass, and before any
identity, login, route or network change is applied. It shows the hostname, the tool list of
section 5, the limits of section 6 and the coordinator residual in plain words.

After approval: provisioning by reviewed pull requests, then real denials from outside
(no token, wrong account), then Tom signs in, then one controlled run of read, comment,
start, message, reply and stop.

**Rollback.** Set the switch to off. Then remove the `duet` Kustomization from git, which
prunes the route, pod, policy and network rules, and remove the Authentik blueprint entries
with `state: absent`. The CRD change is additive and stays.

## 10. Delivery

| Step | Repository | Gate |
| --- | --- | --- |
| A. Operator and CRD: second caller, own-session suspend, starts a day, notes per account | dev-env | review, CI. Inert until a policy object exists |
| B. Front door: OAuth mode, Duet tool list, brief, audit, switch | dev-env | review, CI. Inert until deployed |
| C. Private proof through `/mcp` with a throwaway local issuer and an envtest operator | dev-env | exit codes on the tracker |
| D. Manifests: pod, policy, network, route, blueprint, profile | haynes-ops | held draft |
| E. Tom's approval | | section 9 |
| F. Install and live acceptance | haynes-ops | after E |

Between B and C sits one more source step, **B2**: the profile field that withholds the
Kubernetes token.

The new profile and the agent image that carries the new `agent-run` go in **one** templates
change. The template revision is a hash of the whole file, so any change to it marks running
sessions outdated and moves idle, unattached ones to a new pod on the same volume. One change
means one such move, and it is the same effect as an ordinary image pin.

A and B change shared code, so Meatball's behaviour is pinned by its existing tests, which
must pass unmodified.
