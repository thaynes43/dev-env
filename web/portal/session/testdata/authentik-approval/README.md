# Approval sign-in proof

The **Approval sign-in with Authentik 2026.8.5** job runs on draft and ready PRs
that change portal inputs. Each case asserts the recorded result from DESIGN-082
and the upstream and patched runs. Each job starts its own Authentik and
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

The job outputs case names and fails when a result differs. It keeps
credentials, browser state and HTTP or container logs out of the output
and publishes no artifacts.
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

The matrix runs the same assertions on the upstream and patched builds of
2026.8.5. The separate app walk below checks the approval app's passkeys,
phone records, cookies, approvals and JWT validation.

## Approval app walk

The **Approval app walk with patched Authentik 2026.8.5** runs the same
walk in separate private and public jobs. Both use the pinned Authentik
fixture, default flows, a TLS PostgreSQL database for approval records and
one writable allow directory. The private job runs two `approval-private`
processes with loopback relays. The public job runs two copies of the shipped
portal image with `approval-public` and a Kubernetes-style projection.
Docker aliases supply the public browser, Authentik, operator and PostgreSQL
names. Both jobs run the same Chromium build in a container on that internal
network. Before the walk, the driver checks container network membership and
proves that external DNS and TCP are unreachable. Each app response
identifies the selected replica to the driver.

Chromium uses a 390 × 844 viewport. A fresh browser context receives only the
virtual credential for the cold open. The other-app check compares Authentik's
session rows and expiration times across approval opens. The stand-in operator
counts every answer attempt and verifies one acknowledged notice per
enrollment. Two timed
cases wait for a challenge to go stale and for a removal retry to finish after
the Authentik server comes back. During the outage case the walk restores
the old active row, restarts both copies and verifies that neither copy
opens, reads or answers with the still-valid Authentik grant. It then restores
the pending tombstone and observes unattended revocation. The 30-day case uses the runtime's encoder
to reseal a genuinely enrolled record with an older setup date and verifies
that its Authentik grant still refreshes.

The walk counts password submissions and checks that each setup starts one
authorization. It begins signed out, recovers the expired phone with an
Authentik session older than 120 seconds, delays a signed-out callback by
10 seconds, and repeats setup with that recent Authentik session. It also
keeps a separate browser signed in for more than two minutes, signs in
fresh as the same user in a second browser, then requires the old browser
to enter its own password or be refused. The job prints the relevant
`auth_time` values without the ID token.

The job records one observation per work-order step and uploads the made-up
request screenshots as `approval-app-walk-private-screenshots` and
`approval-app-walk-public-screenshots`. Its input secrets,
private fixture files and browser state are kept out of that artifact.
GitHub's job supplies the image, run identity and screenshot directory.

## Phone browser proof

CI requires the Chromium passkey walk and the WebKit layout walk at a
390-pixel mobile width. Both run against the private runtime with loopback
identity and operator stand-ins and disposable TLS PostgreSQL. Chromium
registers a virtual passkey. WebKit checks the same layout with a fixture
session and a setup receipt. Both upload setup, setup finished, and the phone
list in light and dark as `phone-approval-390px-layouts`. A skipped
`TestPhoneBrowser` fails the job.

## Installed portal comparison

The **Installed portal on migration 001** job builds the base and draft portal
images and starts each default entrypoint on an isolated Docker network.
It checks readiness, a real login start that writes to PostgreSQL, matching
responses on portal and private-app paths, and a passing `db-check`. The
runner loads migration 001 from its main checkout for both images. It
reports both image and binary sizes and the added or removed image paths.
