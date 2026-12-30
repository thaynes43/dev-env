# Authentik sign-in proof

The Front door with Authentik 2026.8.5 job runs as part of CI on front-door and
proof changes. The server, worker, and PostgreSQL share an internal Docker
network. The runner reaches Authentik through a loopback TLS proxy. The real
front-door binary and the stub operator also listen on loopback. The client
captures the registered callback without visiting it. Every credential is
disposable. The job prints case names and outcomes and removes the stack.

The vendored blueprint comes from
`thaynes43/haynes-ops` branch `agent/op1582-duet-signin` at
`8ae4cfb46979d92a6aedd8a507fb025c1ecf50d0`, PR #5690, path
`kubernetes/main/apps/network/authentik/app/blueprints/100-dev-env-duet-oidc.yaml`.
It differs only in the owner hash, which is zeros here in both places.
Its SHA-256 is `e992b02d286dd004b6f0a142e049ec7b88f675e547cd9a5f61ca705c3f1386d4`.
The job checks those bytes and substitutes the synthetic owner's hash in the
two marked places before applying the file with Authentik's importer. It
creates the named RSA key and two users in the disposable instance. The
mapping-error case injects a fault in the database after the policy and normal
mapping have been tested.

The OIDC document advertises the S256 method and code and refresh grants.
Authentik also advertises built-in methods and grants at discovery. The proof
checks the actual application policy and token endpoints for refusals.

Disabling the owner must make the token endpoint return HTTP 400
`invalid_grant` without any tokens. Re-enabling the owner must leave the old
refresh token refused. The front door still accepts the signed access token
issued before the disable. The proof checks that its signed lifetime is at
most five minutes and that the front door refuses it after expiry and the
configured 30 seconds of clock leeway.

The worker imports Duet's signing key from a mounted key pair, laid out as
Kubernetes mounts a Secret. The proof checks that the blueprint creates nothing
while there is only a key of the same name that Authentik did not import, and
that the app signs with the imported one. It also creates nothing beside an older
Duet provider, as a restored backup could bring back.

An administrator is refused as itself. It then impersonates the owner, and
Authentik reports the owner as the current user. The sign-in is still refused.

The proof also takes a sign-in code, disables the owner and redeems the code.
Authentik deletes the code with the owner's sessions, so it returns HTTP 400
`invalid_grant` and no token. The code stays refused after the owner is enabled
again.

Authentik checks its policy when a sign-in starts, not when it ends. The proof
makes the owner an administrator, starts a sign-in and impersonates another user
at the consent prompt. Authentik then issues tokens for that other user. They
have no resource audience, and the front door refuses them.

Near the end the proof reads the captured output of the server, the worker,
PostgreSQL and the front door. It looks for the exact values it knows: codes and
tokens it received, the PKCE verifier, the client secret and its Basic form, the
browser password and the administrator token. None may be in a line that was
written while it could still work. A code or refresh token counts as dead only
after Authentik's answer to its exchange, or once the disabled owner has no grant
left. Another user's grant stays live. Authentik logs a code or refresh token that
it refuses, so the proof must find dead ones. It prints counts, kinds and message
names, never a value. The stack logs at `info`, as haynes-ops does. At `debug`
this case fails: the flow executor logs the redirect with the fresh sign-in code.

The case does not cover session cookies, other encodings, or a token in an answer
that was lost. It also leaves out what OpenProject #1613 closes: a credential sent
to the wrong app that still works at its own, full request addresses, failed
database statements, and proxy outposts at `debug`.

At the end the proof applies `100-dev-env-duet-oidc-remove.yaml` twice, and
checks that no app, provider, scope, policy, consent, code or token is left.

The proof uses a fresh grant for each session action. It drives the browser
logout flow and separately calls the Authentik admin API to delete the
owner's new login session. It verifies that both browser sessions ended
and prints the OAuth refresh outcome for each action. In the disposable
Authentik 2026.8.5 run, refresh still rotated the token after each action.
The front door accepted both new access tokens.

The proof also starts a front door with a different owner hash after the
enabled owner signs in. A fresh access token from refresh keeps the full
audience and works with the original pin. The changed pin gives 401. The
mapping-error case separately confirms that a refreshed token without the
resource audience also gives 401.
