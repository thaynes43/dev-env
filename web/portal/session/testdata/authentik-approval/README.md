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
[DESIGN-082](../../../../../.agents/sagas/distributed-dev-env/designs/082-phone-approvals.md)

The deployed image is a patched build of 2026.8.5 and needs its own evidence.
iPhone behavior and the approval app's passkeys, phone records, cookies,
approvals and validation of JWTs are outside this proof.

## Approval app walk

The **Approval app walk with patched Authentik 2026.8.5** job uses the same
pinned Authentik fixture and default flows. It adds a separate TLS PostgreSQL
database for approval records and runs the built `dev-env-portal
approval-private` command twice. Loopback relays let the two processes use
the same browser origin and shared database while each process keeps its own
listener and removal worker. Each response identifies the copy that served
it to the test driver.

Chromium uses a 390 × 844 viewport. A fresh browser context receives only the
virtual credential for the cold open. The other-app check compares Authentik's
session rows and expiration times across approval opens. The stand-in operator
counts every answer attempt, including one it would reject itself. Two timed
cases wait for a challenge to go stale and for a removal retry to finish after
the Authentik server comes back. The 30-day case uses the runtime's encoder
to reseal a genuinely enrolled record with an older setup date and verifies
that its Authentik grant still refreshes.

The walk counts password submissions and checks that each setup starts one
authorization. It begins signed out, recovers the expired phone with an
Authentik session older than 120 seconds, delays a signed-out callback by
10 seconds, and repeats setup with that recent Authentik session.

The job records one observation per work-order step and uploads the made-up
request screenshots as `approval-app-walk-screenshots`. Its input secrets,
private fixture files and browser state are kept out of that artifact.
GitHub's job supplies the image, run identity and screenshot directory.

## Installed portal comparison

The **Installed portal on migration 001** job builds the base and draft portal
images and starts each default entrypoint on an isolated Docker network.
It checks readiness, a real login start that writes to PostgreSQL, matching
responses on portal and private-app paths, and a passing `db-check`. Only
migration 001 is loaded. The runner reports both image and binary sizes and
the added or removed image paths.
