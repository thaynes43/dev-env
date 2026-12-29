# Approval sign-in proof

The **Approval sign-in with Authentik 2026.8.5** job runs on draft and ready PRs
that change this directory or the workflow. It starts upstream Authentik and
PostgreSQL on an internal Docker network. A loopback TLS proxy serves the
two callbacks and gives the runner's Chrome access to the Authentik UI. The
browser uses the real password, consent and logout screens. The server client
exchanges codes, uses refresh tokens and calls UserInfo without a cookie jar.

The fixture uses Authentik's default sign-in flow and browser-session duration
for both clients. It creates a restricted profile scope for `approval`, tests
a five-minute access token and a 30-day refresh token, and gives `other` no
offline scope. Case 3 uses separate 18-second grants to exercise the expiry
and rotation window. The Authentik release and PostgreSQL images are
digest-pinned. The runner supplies Chrome and the lockfile pins its driver.

The job outputs case names and observations. It keeps credentials, browser
state and HTTP or container logs out of the output and publishes no artifacts.
The script removes the containers, network, database volume and temporary
files on exit. An always-run step repeats cleanup if needed.

From this directory on a GitHub Linux runner, install the driver with
`npm ci --ignore-scripts --no-audit --no-fund` and run `bash run.sh`. The
runner provides Docker Compose, Chrome, Node, OpenSSL, and the job's run ID,
attempt number and temporary directory.

[The case report](report-slice3.md) records the CI evidence and its effect on
[DESIGN-082](../../../../../.agents/sagas/distributed-dev-env/designs/082-phone-approvals.md).
This test covers the upstream image. The deployed image is a patched build
of 2026.8.5. The proof does not exercise an iPhone or the approval app,
including its passkeys, phone records, cookies, or approval decisions.
