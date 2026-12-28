# Keeper-owned Codex authentication

**Status: deployed and in use; automatic refresh is unproven.** Sign-in works:
on 2026-12-28 Tom's sign-in published generation 9 and a new Codex task session
started and ran on it. All six automatic refreshes up to 2026-12-27 failed, and
their cause is unknown. A natural due refresh must succeed before automatic
renewal counts as accepted. This page does not record the two-host acceptance
below as passed.

This is the authentication path for the first
v2 owner test with two distinct Codex computer links and shared project files.
It preserves each host's private enrollment and makes the keeper the sole owner
of the rotating refresh token.

```mermaid
flowchart LR
    Owner[Tom signs in once] --> Helper[Bounded keeper login helper]
    Helper -->|fresh login through private staging| Keeper[Keeper adopts and refreshes]
    Keeper --> Private[(Private durable auth journal)]
    Keeper -->|access tokens and generation only| Live[(Access-only projection)]
    Live --> A[Host A private auth.json]
    Live --> B[Host B private auth.json]
    A --> LinkA[Codex computer link A]
    B --> LinkB[Codex computer link B]
```

## First sign-in

The initial test uses the pinned Codex 0.160.1 native device-login ceremony in a
bounded helper inside the keeper trust boundary. Each attempt has a fresh
private `CODEX_HOME`, a private writable temporary directory and a fifteen-minute
deadline. Startup has a separate sixty-second bound until the sign-in challenge
is presented; it does not extend the owner's fifteen-minute ceremony. The helper shares only a
dedicated temporary staging area with the keeper; it receives no CA, GitHub App
credential, remote-host enrollment or live auth home. It runs no agent or daemon.

Tom receives the sign-in link/code through an authenticated control response and
the native actionable question tool. Challenge and token material never enter
pod logs, Kubernetes events/status, public issues, git or a handoff. If device
login is unavailable, verify that failure before asking Tom for the required
account setting or supported alternate ceremony.

The first deployed attempt stopped before producing a challenge and adopted no
credential generation. A bounded unauthenticated connection check and the actual
Cilium DNS cache identified a search-suffixed answer that did not match the exact
`auth.openai.com` egress selector. The scoped deployment correction is keeper
`dnsConfig.options: [{name: ndots, value: "1"}]`, retaining the exact provider URL
and allowlist. It requires a reviewed rollout; no account-setting action follows
from this network failure. Neither coordinator hosts nor managed Codex sessions
are enabled by the keeper-only deployment.

On failure the helper returns fixed phase, failure, native-exit and cleanup
metadata. Raw native diagnostics remain filtered. It reaps the native leader
and requires observed absence of its exact process group before removing the
attempt's temporary files. Unconfirmed group termination preserves staging and
the reservation. An uncertain
cancellation acknowledgement leaves the durable reservation fenced until expiry;
local file cleanup alone does not prove the reservation was cleared.

The keeper accepts only the completed attempt bound to the current keeper and
attempt identity, validates it, persists it privately and removes staging. It
never imports v1's auth or copies a live remote host's refresh token. Fresh host
pairing is a later, separate action: each private enrollment gets its own
computer link. This initial CLI ceremony does not replace the recorded target
of authenticated console renewal.

Starting a replacement login pauses refresh while preserving the prior private
credential. Cancelling may restore a previously confirmed usable login through
a fenced, confirmed save; it cannot revive an ambiguous refresh. A different
account is refused before adoption for this first test.

The reservation lasts fifteen minutes and is busy for every leader while live.
After expiry, a fenced leader clears every expired reservation, including one
created before the first successful sign-in. It may restore a retained usable
credential only when the durable record explicitly permits it. A new login first
resolves an expired reservation. If a restore save is not acknowledged, halt the worker and
attempt a fenced `NeedsLogin` tombstone; never publish or resume from an
unconfirmed save. Storage failure can prevent that tombstone from persisting,
so the record remains a visible unresolved condition rather than proof that
token material was deleted.

## Rotation and delivery

The keeper privately stores one bounded versioned record in the named
`dev-env-keeper-codex-auth` Secret. It contains the login, ownership generation,
expiry, attempt identity and durable state. Only the keeper may read or patch
that named record; session/host pods receive no permission or mount for it.

Refresh sends the pinned login helper's native JSON OAuth grant to the default
provider endpoint. The keeper applies its own bounded deadline and requires an
HTTP 200 with a non-empty `access_token`; the pinned client decodes any 2xx, so
the two are not equal. The keeper ignores members it does not read,
as the pinned client does, with these limits: nesting deeper than 16 levels and
a duplicate member (even inside an ignored one) are still refused. Names must
match exactly: one that differs in case or by a Unicode fold is an ignored
member and can neither supply nor clear a token. `token_type`, `scope` and
`expires_in` supply nothing and may have any type. It keeps the stored ID
token when the reply has none (absent, null or empty), and the stored refresh
token when the reply has none or repeats the one sent. The client keeps the
stored value for absent and null only; the keeper is more lenient for an empty
string. A supplied ID token must still pass the claims and account checks. A
duplicate member, a trailing document, a wrong type or an oversize body is
refused. When the refresh token is kept and the new access expiry is not later
than the stored one, the keeper refuses the reply as `lifetime`, because it adds
no lifetime and would shrink the refresh lead each time. A newly issued refresh
token is exempt. Before dispatch,
persist a `RefreshIntent` and check uncached own-Lease identity with enough
remaining lifetime for the complete HTTP deadline, durable save and safety
margin. Cancel on leadership loss. There are no redirected requests or automatic
retries after possible dispatch. A successful response must preserve account
identity and supply valid replacement material; CAS-persist the replacement
before publishing access tokens. If publication fails, retry publication only.
An unchanged refresh token takes the same steps. After each accepted refresh the
keeper logs one INFO line, `Codex refresh accepted`, with an `allowances` field
that holds fixed words only: `none`, or a list of `unknown_field`,
`token_type_not_text`, `scope_not_text`, `kept_id_token` and
`kept_refresh_token`. `kept_refresh_token` does not say whether the token was
absent, null, empty or repeated. The line carries no value, length or unknown
name. It shows which allowances that one reply needed. `none` means the older
checks on the reply's members would have passed too; it does not explain an
earlier failure.

Replacement material is durably confirmed before a separate save makes it
`Ready`. An unfinished intent cannot dispatch again. Only the same attempt that
can prove it never dispatched may restore the known-unused token when its
pre-dispatch time budget expires. The public projection also uses a bounded
conditional write: an old publisher cannot replace a newer generation.

A transport, response or persistence ambiguity remains durable and requires a
fresh login. A new leader cannot replay a possibly consumed refresh token.
This worker does not use the generic retrying credential loop. Disabled mode
performs no login, journal read, refresh or publication.

For each journaled refresh, `dev_env_keeper_codex_refresh_outcomes_total`
counts one fixed `outcome`. The `ok` outcome means the replacement reached
confirmed Ready. For failures the keeper includes a `reason` field on the
`Codex authentication needs attention` error log, including explicit attempts
and scheduled attempts that fail during shutdown. Reasons `intent_fence`,
`intent_save`, and `intent_journal` identify terminal failures before the POST.
Reasons `fence`, `save`, and `journal` identify failures after it. HTTP 400,
401, 403, and 429 each have a fixed reason (`http_400`, `http_401`, `http_403`,
`http_429`). Other non-200 statuses report their class. A short Lease budget
before writing intent, or one that allows a confirmed pre-POST rollback, defers
refresh without incrementing the counter. See
[DESIGN-073](../.agents/sagas/distributed-dev-env/designs/073-codex-refresh-outcomes.md)
for the labels and the comparison with both pinned CLI versions. The production
cause of the earlier refresh failures is not proven.

The access-only `dev-env-codex-live` projection contains `id_token`,
`access_token`, `account_id`, `exp`, generation and refresh metadata. It contains
no refresh token. agentd validates one complete projection generation and
atomically writes a mode-0600 private `auth.json`, with ChatGPT auth mode and an
empty refresh token, before launch. It follows newer generations while the
daemon runs; token updates do not restart it or replace enrollment state.

Schedule refresh from the observed expiry with a conservative lead time beyond
projection/reload latency and the client's five-minute refresh window. The
ten-day lifetime observed in S-3 is evidence from that login, not a guaranteed
lifetime for future logins. Expired/stale/unavailable authentication blocks new
launches and is reported as a concrete renewal need.

For immediate acceptance, an authenticated `refresh-once` control action uses
the same serialized, fenced and durable refresh path, bypassing only its due-time
check. The caller supplies the observed positive generation. A changed generation,
live login reservation, unresolved intent or unavailable leadership budget
refuses the action. Repeating that generation cannot dispatch another refresh
after it advances. One action sends at most one POST; lost responses do not
authorize replay. This verifies propagation to running clients without changing
token expiry or waiting for the normal early-refresh schedule.

Inside the keeper's authenticated control boundary, run
`dev-env-keeper codex-auth-status`. Its fixed response reports `generation` when
the private credential is confirmed, with `Ready` after publication or
`PendingPublication` while delivery remains incomplete. Then run
`dev-env-keeper codex-auth-refresh-once --expected-generation=N` with that exact
positive generation. Check the resulting status; do not invent a new generation
or repeat the POST after an uncertain response. The admitted transaction follows
the keeper's leadership lifetime even if the caller disconnects, within a
30-second overall bound; leadership loss still cancels it. Tokens and account
identifiers never appear in these control responses.

Codex readiness is reported separately from the keeper's GitHub service health.
The first interactive login must not make the keeper's deployment wait forever
to become ready. Missing Codex auth still blocks new Codex launches.

## What must pass before Tom tests it

- Source tests cover bounded parsing/redaction, fresh attempt adoption, journal
  CAS, durable intent/recovery, Lease budget/loss, replacement-before-publication
  ordering and ambiguous-response refusal.
- Synthetic agentd tests prove access-only generation validation, atomic private
  replacement and update without touching provider state or restarting a daemon.
- Signed images and exact named-secret RBAC are deployed through reviewed GitOps;
  keeper helper mounts and CPU limits are verified at admission.
- Tom completes the fresh keeper-owned sign-in. Actual pinned Codex launches and
  two separately paired hosts work on access-only files. One refresh reaches both
  running hosts without another refresher or daemon restart.
- Host replacement preserves its own enrollment; the other host remains usable.
  Auth history, raw tokens and private account identifiers remain private.

The earlier S-3 unpaired app-server result supports this implementation, but does
not substitute for two paired-host, refresh and replacement acceptance. Shared
storage, project/rule loading, writer ownership and managed task resume remain
independent gates in [plan 11](../.agents/sagas/distributed-dev-env/backlog/11-project-workspaces.md).

The pinned implementation references are
[device login](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/device_code_auth.rs),
[OAuth transport](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/oauth/client.rs)
and [auth manager](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs).


The agent image pins [Codex 0.177.3](codex-177-upgrade-audit.md). The
audit records source, offline tests and the pending runtime gates. The login
helper keeps its separate 0.160.1 pin.
