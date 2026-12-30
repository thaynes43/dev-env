# ADR-039 | Claude Duet gets a second front door with OAuth, not a share of Meatball's

- **Status:** Accepted, 2026-12-30 (OP1582). Tom chose "Full match" with Meatball.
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
6. The operator holds the limits of DESIGN-081 section 6, the same as Meatball's and counted
   apart. The front door's own limits are fuses against a loop.
7. Coordinators this caller starts are ordinary sessions on Meatball's profile and models.

## Alternatives

- **An issuer inside the server, as cigar-journal has.** It gives native resource
  indicators, and adds a public token issuer and its database for one user. Rejected.
- **Dynamic registration.** Not needed for one known client. Rejected.
- **Anthropic's MCP tunnel.** Documented for Enterprise plans. Not available to this account
  as far as we know. Rejected.
- **Expose OpenProject's own MCP server.** It has the whole board API and no session tools.
  Rejected.
- **Fenced coordinators** that hold no login and cannot merge. Built and reviewed first (dev-env
  PR 1398), on the exclusions in the first request. Tom chose a full match instead, after he
  was told that these coordinators can merge code and change home systems, and that this
  front door is on the internet. Kept on its branch.
- **Let Duet use Meatball's door.** Breaks separate identity and audit. Rejected.

## Consequences

One more public host and one more pod to maintain. Rotating Authentik's signing key needs a
pull request, or Duet's calls stop. Whoever controls Tom's Claude account, or misleads Duet,
can start agents that change home systems, within two coordinators and their helpers.
