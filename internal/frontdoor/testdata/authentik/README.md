# Authentik sign-in proof

The Front door with Authentik 2026.8.5 job runs as part of CI on front-door and
proof changes. The server, worker, and PostgreSQL share an internal Docker
network. The runner reaches Authentik through a loopback TLS proxy. The real
front-door binary and the stub operator also listen on loopback. The client
captures the registered callback without visiting it. Every credential is
disposable. The job prints case names and outcomes and removes the stack.

The vendored blueprint comes from
`thaynes43/haynes-ops` branch `agent/op1582-duet-signin` at
`97a0a4787910472c44370df46d624ea5c8c0ab83`, PR #5690, path
`kubernetes/main/apps/network/authentik/app/blueprints/100-dev-env-duet-oidc.yaml`.
It differs only in the owner hash, which is zeros here in both places.
Its SHA-256 is `4253458397a8fab0d18bccb021b6d87e7a0bbc9083968eb962ad4e7a52e8295f`.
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

An administrator is refused as itself. It then impersonates the owner, and
Authentik reports the owner as the current user. The sign-in is still refused.

Authentik 2026.8.5 does not check the account when a sign-in code is redeemed.
The proof takes a code, disables the owner and redeems it. The tokens have no
resource audience, and the front door refuses both of them. If Authentik still
refreshes such a token, the result is refused in the same way.

Authentik logs a code or refresh token that it refuses. The stack logs at
debug level, as the real server does. Near the end the proof reads both logs.
It must find at least one spent credential, and no credential that was never
spent. The proof prints counts only.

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
