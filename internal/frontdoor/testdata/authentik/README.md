# Authentik sign-in proof

The Front door with Authentik 2026.8.5 job runs as part of CI on front-door and
proof changes. The server, worker, and PostgreSQL share an internal Docker
network. The runner reaches Authentik through a loopback TLS proxy. The real
front-door binary and the stub operator also listen on loopback. The client
captures the registered callback without visiting it. Every credential is
disposable. The job prints case names and outcomes and removes the stack.

The vendored blueprint comes from
`thaynes43/haynes-ops` branch `agent/op1582-claude-duet` at
`dc164676e874fee8f052ec62e59fd3b0bd6e5b5f`, draft PR #5630, path
`kubernetes/main/apps/network/authentik/app/blueprints/100-dev-env-duet-oidc.yaml`.
Its SHA-256 is `7a54d82e3222fe87e30d711d6d835e0d85f0cec29aedd03f1d8919762f8acfd7`.
The job checks those bytes and substitutes the synthetic owner's hash in the
two marked places before applying the file with Authentik's importer. It
creates the named RSA key and two users in the disposable instance. The
mapping-error case injects a fault in the database after the policy and normal
mapping have been tested.

The OIDC document advertises the S256 method and code and refresh grants.
Authentik also advertises built-in methods and grants at discovery. The proof
checks the actual application policy and token endpoints for refusals.

The disabled-account case requires a fresh JWT without the MCP audience, then
a 401 from the front door, as specified in DESIGN-081. Authentik 2026.8.5
deletes the account's refresh grants on ordinary user deactivation. Its
refusal at the token endpoint leaves this case red because the front door
never receives the expected JWT.
