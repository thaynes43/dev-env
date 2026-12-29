# Approval sign-in proof

The **Approval sign-in with Authentik 2026.8.5** job runs on draft and ready PRs
that change this directory or the workflow. It starts upstream Authentik and
PostgreSQL on an internal Docker network. A loopback TLS proxy serves the
two callbacks and gives the runner's Chrome access to the Authentik UI. Chrome
uses the real password and consent screens, and the logout flow uses the same
browser cookie jar. The server client exchanges codes, uses refresh tokens and
calls UserInfo without a cookie jar.

The fixture uses Authentik's default sign-in flow and browser-session duration
for both clients. It creates a restricted profile scope for `approval`, tests
a five-minute access token and a 30-day refresh token, and gives `other` no
offline scope. Case 3 uses separate 18-second grants to exercise the expiry
and rotation window. Case 8 enrolls a test passkey in Chrome's virtual
authenticator, then switches `approval` to its own WebAuthn sign-in flow. The
Authentik release and PostgreSQL images are digest-pinned. The runner supplies
Chrome and the lockfile pins its driver.

The job outputs case names and observations. It keeps credentials, browser
state and HTTP or container logs out of the output and publishes no artifacts.
The script removes the containers, network, database volume and temporary
files on exit. An always-run step repeats cleanup if needed.

From this directory on a GitHub Linux runner, install the driver with
`npm ci --ignore-scripts --no-audit --no-fund` and run `bash run.sh`. The
runner provides Docker Compose, Chrome, Node, OpenSSL, and the job's run ID,
attempt number and temporary directory.

The upstream proof found that the one-second threshold keeps the original
expiry during ordinary refreshes and can move the expiry later in the final
second. Revocation returned the same HTTP 200 response for a valid token and
an unknown token. UserInfo still accepted the two access tokens issued before
revocation. The passkey-only Authentik flow signed in with user verification
and created a shared Authentik session that also opened `other`.
[Case report](report-slice3.md) · [DESIGN-082](../../../../../.agents/sagas/distributed-dev-env/designs/082-phone-approvals.md)

The deployed image is a patched build of 2026.8.5 and needs its own evidence.
iPhone behavior and the approval app's passkeys, phone records, cookies,
approvals and validation of JWTs are outside this proof.
