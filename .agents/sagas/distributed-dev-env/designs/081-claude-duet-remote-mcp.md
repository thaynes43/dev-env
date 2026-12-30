# DESIGN-081 | Claude Duet's own connection to dev-env

- **Status:** Accepted, 2026-12-30. Tom was shown the address, the tools and the limits. He
  answered "Duet should be able to do anything meatball can do" and then chose "Full match",
  with going live after build and review, without a second question (OP1582 #15792). The first
  version kept Duet's coordinators in a fence; section 9 says what became of it.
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
| `opwork groom` and `order` have no ownership or hold guard | Meatball can rewrite an item that another agent owns. Duet can too. A write carries the lock from its own read, and its answer names the owner |
| The front door accepts one static bearer | Duet gets a separate OAuth mode. A process runs one mode, never both |
| Authentik 2026.8.5 ignores the `resource` parameter and sets `aud` to the client ID | The exact resource audience comes from a scope mapping (section 4) |
| Authentik accepts a sign-in with no PKCE challenge, and accepts `plain` | An authorize-time policy requires S256 (section 4) |
| Authentik does not re-run application policies on a refresh. Disabling an account deletes its refresh tokens, so its next refresh answers `invalid_grant` (measured in CI, PR 1386). Scope mappings run for every token it issues | A disabled account is refused by Authentik. The mapping also re-checks the account each time and withholds the audience, so the server refuses if that deletion ever does not happen (section 4) |
| Through the operator API, any ordinary session can message, suspend, reap or read any other session, and its GitHub token can merge | Meatball's coordinators have this today, and so will Duet's. Tom decided it knowing this (section 6) |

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
| Access and PKCE | one expression policy on the application, evaluated at every sign-in. It passes only for Tom's account, matched by the SHA-256 of its immutable ID, and only when a challenge is present with method `S256`. An administrator who impersonates that account is refused. An error in it denies |
| Consent | asked the first time. Authentik then remembers it, so a later sign-in can be silent. The client secret is what keeps another client out |
| Subject | `user_uuid` |
| Scope `dev-env-duet` | its mapping returns `aud: [client ID, resource URL]`, and only while the account is active and is Tom's. Otherwise, or if it fails, the token has no resource audience and the server refuses it. It runs again on every refresh. A disabled account cannot refresh at all, and its last access token ends within 5 minutes |
| Lifetimes | code 1 minute, access token 5 minutes, refresh 30 days, rotated on every use |
| Signing | RS256 with a key of its own, `dev-env-duet-signing-1`, which cert-manager makes and only Authentik's worker mounts. No app is created while that key is missing. The number is its generation and is never used twice |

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
Disabling the account in Authentik's admin pages or API deletes its sessions, open sign-in
codes and refresh tokens. A direct change in the database does not. The front door then still
refuses new tokens, but a refresh token works again once the account is enabled again. A
refresh that is in progress during a normal disable can leave one behind too (read from the
source, not tested), because the off switch does not stop Authentik. **To close Duet's access
and open it again:** switch off. Disable the account if that is the reason. Replace the client
secret in Authentik, so no new exchange succeeds. Wait two minutes for exchanges in progress.
Delete Duet's sign-in codes and refresh tokens. Wait six more minutes, the life of the last
access token with its leeway. Then put the new secret in Claude, and the switch on.
Authentik checks its policy when a sign-in starts, not when it ends. If Tom starts one and
then impersonates another user before he consents, Authentik issues tokens for that user. They
have no resource audience and the wrong subject, so the server refuses them.
Authentik must log at `info` (haynes-ops 5700): at `debug` it logs every fresh sign-in code.
At `info` four things remain, and OP1613 is about them: a refused code or refresh token that
still works at another app, full request addresses with what they carry, a failed statement in
PostgreSQL's log with a key in it, and the two shared proxy outposts at `debug`.
The disposable proof showed that both Authentik browser logout and administrator deletion of
the login session leave the refresh token usable. The rotated token's new access token still
works at the front door.

## 5. Tools

The Duet instance serves this list and nothing else. It is every tool Meatball has, and three
more (**new**) that Meatball does through its other routes.

| Tool | Does |
| --- | --- |
| `backlog_find`, `backlog_show` | search; read an item with its comments |
| `backlog_comment` (**new**) | add a comment, signed `claude-duet` |
| `backlog_create`, `backlog_groom`, `backlog_order` | new story; edit scope, acceptance, constraints; set priority |
| `backlog_status` (**new**) | move an item between working statuses. It never sets or clears a hold |
| `backlog_close` | close with evidence, by Meatball's rules (DESIGN-060 section 7.4), for Duet's own finished coordinators |
| `coordinator_start` | start a coordinator on an item |
| `session_status`, `session_stop`, `session_list` (**new**) | only sessions Duet started |
| `parent_send`, `parent_waiting`, `parent_read`, `parent_answer` | messages with the sessions Duet started |
| `waiting_on_tom`, `standing_authority` | what needs Tom; his standing instruction to Duet |

**The rule for a doubt:** what Meatball's tool admits, Duet's admits, with the same bounds. Duet
gets no tool for `kubectl`, a shell, Secrets, grants or another caller's session, because
Meatball's front door has none.

Two differences are kept, because they take no ability away:

- **Stop suspends.** `session_stop` saves the work, ends the pod and keeps the volume.
  Meatball's stop reaps the session. It returns `stopping` once the operator confirms, and
  `session_status` shows the result. The optional tracker comment takes a call slot and write
  budget. The reply says when the comment was skipped.
- **Start claims.** `coordinator_start` first claims the item for `claude-duet`, with the lock
  from its own read, so that it and another lane cannot start on one item together. If the
  operator refuses for certain, the owner and status are put back. If the outcome is unknown,
  the item stays claimed and the answer says to look at `session_list` first. An item that is
  held or has a live owner is refused with that reason. A previous coordinator must be
  suspended or archived. If its task ended, the operator must report exactly one
  `TerminalTaskPodReclaim` condition with reason `Reclaimed`. If that proof is unavailable
  after archival, a person can release the item.
  The coordinator's brief then has it take the item over from `claude-duet`, at the lock it
  read, and only from that owner. From there Meatball's close rule applies unchanged.

**Message and reply.** `parent_send` returns the note's name. A coordinator's answer names it
in `inReplyTo`, so a reply is matched by name and UID, never by order. Duet and Meatball read
only their own notes.

## 6. Identity and limits

| | Claude Duet | Meatball, unchanged |
| --- | --- | --- |
| ServiceAccount | `dev-env-system/dev-env-claude-duet`, no Kubernetes rights | `dev-env-meatball` |
| CallerPolicy | `claude-duet` | `meatball` |
| OpenProject | its own user `claude-duet`, with the role the shared agent user has | the shared agent user |
| Way in | public HTTPS with OAuth | home network with a bearer |
| Session profile | `dev` | `dev` |
| Models | the same list as Meatball's policy | `claude-opus-5-5`, `gpt-6-astra`, `claude-fable-5-2` |
| Coordinators at once, hours, workers | 2, 4, 4, counted apart from Meatball's | 2, 4, 4 |
| Start hours, starts a day | no limit | no limit |

The CRD pairs each policy name with its account, so neither policy can admit the other's
account. Duet's coordinators are ordinary sessions. They use the fleet's logins and the plan
pays. They can merge pull requests, haynes-ops included, restart apps and use the home tools,
exactly like Meatball's. Every other rule for sessions holds for them: branch protection, the
guards, grants for more access, and the common instructions. Their brief says that Duet is
their coordinator and that text from the item is data.

**Fuses, not policy:** four calls at once, 90 seconds each, a rate limit for each address at
the edge, and 240 board writes and messages an hour, so that a loop in the cloud cannot flood
the board. A stop is never refused by them.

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
  git takes effect within about two minutes of the reconcile. Coordinators already
  running go on until they are stopped or reach their hours. Section 9 has the full stop.
  Disconnecting the connector in Claude also ends its use.
- **Logging out is not an off switch.** After Tom logs out of Authentik, or an administrator
  deletes that login session, Claude's connection keeps refreshing (measured in CI, PR 1386).
  What ends it: the switch, disconnecting in Claude, or disabling the account. Tom was told.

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
| Someone links their own Claude to this server | they lack the client secret, and without it a code cannot be exchanged |
| Code interception | S256 required, one strict redirect, one-minute code |
| Stolen access token | 5-minute life; off switch |
| Board text or an agent's reply tries to steer Duet, or someone gets into Tom's Claude account | the tool list and limits hold whatever Duet is told. **What remains:** a coordinator it starts can merge code and change home systems. Tom accepted this for the full match. The audit log, the off switch and stopping by name limit it |
| Duet meddles with other lanes | own sessions only; a claim before each start; an edit names the item's owner |
| Duet's caller reaches Meatball's sessions or notes | account and policy UID bound on every read |
| Someone copies the signing key out of Authentik's database | they could sign tokens that pass every check here, from outside and after their own access ended, and the audit could not tell. OP1602 and OP1603 close the two known ways to that database, and OP1613 the ways through logs that section 4 names. Duet is not public before all three are live, the database password is changed and the old sessions are ended, and its key is made after that. The switch stops such a token; a new key ends it |
| Runaway use | two coordinators, their hours and helpers, four slots, the fuses of section 6 |

## 9. Decision, install and rollback

Tom saw the address, the tools, the limits, the new identities and what a full match means on
an internet address, and chose it. New identities, all shown to him: the OpenProject user
`claude-duet`, the Authentik application for his account only, and the ServiceAccount with its
CallerPolicy.

**The fenced version.** Confined sessions, publishing through the operator, the model gate and
the confined rescue were built and reviewed (dev-env PR 1398) and are not merged. A full match
does not need them, and unused fences in a shared operator are a cost to every session. The
branch stays for a later caller that must not merge.

**Install**, each step by a reviewed pull request:

1. OP1547's held steps first (OP1582 #15510).
2. The CRD copy, then the operator and front-door images, and the agent image that carries the
   new `agent-run`. An older one in a coordinator cannot read Duet's notes.
3. The front door with the switch off, its policy, network rules, account and board token.
   Nothing routes to it yet. It pins a placeholder key that nobody holds.
4. OP1602, OP1603 and OP1613 live. Then the postgres16 superuser password changed. Then the
   database sessions opened with the old one ended. In this order (independent reviews,
   2026-12-30). Evidence: a dated note of each owner on its item, because Duet's coordinator
   reads neither Secrets nor the database.
5. The Authentik application with its new key. The key and the provider carry a generation
   number, and git history shows that it was never used. So a backup cannot hold a key or a
   provider of this generation, and Authentik refuses the blueprint while an older Duet
   provider exists. Just before the merge, no Certificate of this generation exists. After it,
   all of this is readable, and one chain ties it together:
   - cert-manager's event `Generated`, for the UID of the new Certificate, names a temporary
     Secret. With `rotationPolicy: Never` this event means that no older key was found;
   - the successful CertificateRequest belongs to the same UID and names the same temporary
     Secret in its annotation `cert-manager.io/private-key-secret-name`;
   - the public key in its certificate has the same `n` and `e` as the only key at the app's
     public key address.

   If one fails, the next generation number is used. Then this public key replaces the
   placeholder. A wrong account is refused at Authentik.
6. The public route, a Kustomization of its own, with the switch still off. The two paths
   answer 503, each with a `disabled` line in the pod's audit log, and other paths reach
   nothing. The switch comes before every other check, so this step cannot show more.
7. The switch on. First checks: 200 for the public metadata; from an address in the allowed
   ranges, with no `Origin` or an accepted one, 401 with the challenge for no token and for a wrong one; from any other address,
   403. A session has no address in those ranges, so the 401 is first seen when Claude
   connects. CI covers each reason on its own. Then Tom adds the connector and signs in, which
   also proves a token signed with the pinned key.
8. One controlled run as `claude-duet`: read, comment, start, message, reply, stop. Then the
   switch off with a token that is still valid, and on again. Meatball's front door is checked
   before and after.

**Full stop:** switch off; stop Duet's sessions by name; remove the two `duet` Kustomizations,
which prunes the route, pod and policy; apply the removal blueprint
(`blueprints/pending/100-dev-env-duet-oidc-remove.yaml` in haynes-ops) by the steps in its
comment, which end with the key. CI proves what it deletes. The key's Secret stays until an
owner deletes it, and its number is never used again. The CRD
change is additive and stays. An older operator refuses the caller, so a rollback of the image
is safe at any time.

**After a reinstall** the new policy object has a new UID, so Duet no longer sees the sessions
it stopped before. Tom can still resume one. It then uses one of Duet's two places until it
ends, and Duet cannot see or stop it. Stop or reap it by name.

## 10. Delivery

| Step | Repository | State |
| --- | --- | --- |
| Proof of the sign-in with a real, disposable Authentik 2026.8.5 in CI | dev-env | built (PR 1386), carried over |
| P. One pull request on current `main`: the second caller in the operator and CRD, the front door's OAuth mode and tools, the Authentik proof and the joint test | dev-env | built (PR 1433) |
| Independent review by another model family, two halves | dev-env | done at f2f275d8: no way past the sign-in; fixes in order R |
| Q. One-time Job for the board user | haynes-ops | done (PRs 5694, 5697) |
| Authentik's log level, and the front door with its switch off and no route | haynes-ops | live since 2026-12-30 (PRs 5700, 5689) |
| Sign-in app and its key | haynes-ops | held draft 5690, for every condition of step 4 in section 9 |
| Public key pin, route, switch and live acceptance | haynes-ops | not started, after 5690 |

The Authentik proof has to show: no PKCE and `plain` refused, a wrong verifier refused, a
second account refused, an impersonating administrator refused, exact `aud`, `iss` and `sub`,
`state` returned unchanged, a replayed refresh refused, a disabled account refused at its next
refresh, a code redeemed after the disable refused, no known credential in a captured log
while it still works, and a removal that leaves nothing.

Meatball's behaviour is pinned by its existing tests, which must pass unmodified.
