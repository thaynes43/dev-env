# ADR-039 | Claude Duet gets a second front door with OAuth, not a share of Meatball's

- **Status:** Proposed, 2026-12-29 (OP1582). Becomes Accepted with Tom's approval in
  DESIGN-081 section 9.
- **Design:** [DESIGN-081](../designs/081-claude-duet-remote-mcp.md)

## Context

Tom wants his Claude Duet assistant, which runs in Anthropic's cloud, to run the board and
its own agents directly. Meatball's front door is LAN-only, takes one static bearer and
admits one account. Tom ruled out a static bearer, an open endpoint and a shared identity.

## Decision

1. Run a second instance of the front-door image with its own ServiceAccount, CallerPolicy,
   OpenProject user and network policy. Meatball's instance does not change.
2. A process has exactly one authentication mode, bearer or OAuth. Starting with both, or
   with neither, is an error.
3. Authentik issues the tokens, for one pre-registered confidential client. dev-env builds
   no token issuer and offers no dynamic registration.
4. The server pins the signing keys, issuer, resource audience, client, scope and Tom's
   subject, and checks them on every request.
5. Stopping a session suspends it. This caller has no route that deletes.
6. The operator holds the limits in DESIGN-081 section 6 that it is named for, start hours
   and the weekly allowance included. The front door's own limits are additional.
7. Coordinators this caller starts, and their workers, are `confined`: a server-set mark that
   the operator enforces with a positive route list. They hold no Kubernetes API
   token, no GitHub token, no OpenProject token and none of the fleet's model logins. They
   have their own Claude token, and reach only named hosts.
8. A confined session delivers code only through the operator, which can add commits to that
   session's own branch and open its pull request, and has no code that merges.

## Alternatives

- **An issuer inside the server, as cigar-journal has.** It gives native resource
  indicators, and adds a public token issuer and its database for one user. Rejected.
- **Dynamic registration.** Not needed for one known client. Rejected.
- **Anthropic's MCP tunnel.** Documented for Enterprise plans. Not available to this account
  as far as we know. Rejected.
- **Expose OpenProject's own MCP server.** It has the whole board API and no session tools.
  Rejected.
- **A brief that forbids merging.** An instruction, not a lock. Rejected by Meatball's
  direction of 2026-12-29 (OP1582 #15263).
- **A second GitHub App plus an update rule on every `main`.** It works too, and needs a new
  identity and a rule with a bypass list for every bot that merges today. Rejected while the
  publish route does it without either.
- **Let Duet use Meatball's door.** Breaks separate identity and audit. Rejected.

- **Let Duet's sessions use the fleet's model logins.** A stolen login would escape every
  limit, and withdrawing it would stop every session. Rejected; Codex waits for its own login.
- **A proxy that holds the model login.** Stronger, because the pod would hold no login at
  all. It is a new service in the path of every model call. Not built now; it is the next step if
  one token cannot be withdrawn alone.

## Consequences

One more public host and one more pod to maintain. Rotating Authentik's signing key needs a
pull request, or Duet's calls stop. Duet's coordinators work only in repositories whose
pull-request workflows have been checked. The operator holds one more credential.
