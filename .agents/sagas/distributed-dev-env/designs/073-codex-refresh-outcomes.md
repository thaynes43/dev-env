# DESIGN-073 · Codex keeper refresh outcomes

[OP1154](https://work.haynesnetwork.com/projects/haynes-engineering/work_packages/1154)
recorded five failed due refreshes when PR 1328 was written, and six by
2026-12-27. Each stopped the keeper about one day before
the access credential expired. The existing error gives the same sign-in
instruction for every failure. The installed keeper at `b113a50` and the source
base at `bc83f456` have identical Codex transport, worker and auth decoding code.

## Pinned client source

Both commits are from `openai/codex`. The login helper pins `rust-v0.160.1`
(`d27764b82f7118f674371e6d6e76271d9d606edb`). The agent image pins
`rust-v0.177.3` (`58a34cdec07973026e933ce8ee6d436df11d22b9`).

| Field or decision | 0.160.1 login helper | 0.177.3 agent CLI | Keeper Go refresh |
| --- | --- | --- | --- |
| Endpoint and client | Defaults to `https://auth.openai.com/oauth/token` and the same public OAuth client ID used by the keeper. Supports overrides. [Auth manager default](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L206-L216), [ID and overrides](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1716-L1729) | Same defaults. Stored OAuth provenance can supply issuer and client ID. [Auth manager default](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L248-L258), [endpoint selection](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1935-L1950), [client selection](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L3860-L3871) | Fixed default endpoint and client |
| Method, type and grant | POST with `application/json`. Body has `grant_type=refresh_token`, `client_id` and `refresh_token`. Omits `scope` and passes no `resource`. [Auth manager](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1626-L1647), [OAuth client](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/oauth/client.rs#L76-L115) | Same fields plus `refresh_reason` for caller-reported diagnostics. [Auth manager](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1847-L1870), [OAuth client reason](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/oauth/client.rs#L39-L62), [body and encoding](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/oauth/client.rs#L97-L139) | Same three fields as 0.160.1 |
| Timeout and success status | No refresh-specific timeout in this call. Decodes any 2xx. [Auth manager](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1630-L1640), [OAuth client](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/oauth/client.rs#L116-L125) | Sets 45 s and decodes any 2xx. [Auth manager](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1854-L1869), [OAuth client](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/oauth/client.rs#L140-L149) | 3 s and HTTP 200 only |
| Reply fields and rotation | `id_token`, `access_token` and `refresh_token` are optional strings. Serde ignores extra fields. Persistence preserves absent fields and assigns supplied fields without testing equality. [Response](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1709-L1714), [persistence](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1598-L1622) | Same shape and assignments. Persistence additionally compares the old stored material before writing. [Response](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1928-L1933), [persistence](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1799-L1842) | Until 2026-12-28: required all three fields and a different refresh token, and rejected any member beyond `token_type`, `scope` and `expires_in`. Since then: see "2026-12-28 change". |
| Failure | Treats HTTP 401, HTTP 400 with invalid_grant and known expired, reused or invalidated codes as permanent. Other rejections and invalid reply decoding are transient. Transport errors are handled separately. [Auth manager](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1649-L1706) | Same classifications. Its Auth Manager rejection diagnostics omit provider detail. [Auth manager](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1872-L1925) | Requires fresh sign-in after a refusal or ambiguous dispatch. No provider error details are logged. |

The clients accept replies that the keeper would reject. Their source establishes
what they accept, while the response or failure branch from any of the due
attempts remains unknown. The first change (PR 1328) shipped diagnostics only.
The 2026-12-28 change at the end of this document removes some of those refusals,
for an HTTP 200 reply only. It does not make the keeper equal to the clients: it
still refuses replies they accept, HTTP 201 among them. The production cause is
still unproven.

## Outcome reporting

Count one outcome in `dev_env_keeper_codex_refresh_outcomes_total{outcome}` for
each scheduled or explicit refresh that enters the journaled transaction.
`ok` means the replacement reached confirmed Ready. Access publication has its
own retry path. A failed attempt adds `reason` to the
`Codex authentication needs attention` error log. The worker reports a reason
from an explicit refresh or from a scheduled attempt that ends during shutdown.
Polls of an already halted worker and requests rejected before the transaction
are outside this counter.
An insufficient Lease budget before intent or a confirmed pre-POST rollback is
a deferral and does not count. A failed check that leaves the worker unable to
resume safely before the POST counts as `intent_fence`. Labels and the log
field come from a fixed set and counters for all labels start at zero.

`same_token` was removed on 2026-12-28 because it can no longer occur. A reply
that repeats the refresh token is accepted.

| Outcome | Meaning |
| --- | --- |
| `ok` | Replacement confirmed Ready |
| `request` | Request could not be constructed |
| `timeout`, `canceled`, `network` | Deadline or cancellation during transport or body read, cancellation of the worker context, or another send error |
| `http_400`, `http_401`, `http_403`, `http_429` | Exact response status |
| `http_1xx`, `http_2xx`, `http_3xx`, `http_4xx`, `http_5xx`, `http_other` | Other non-200 replies by status class |
| `body`, `decode` | Response body unreadable or over the cap, or rejected by the decoder (duplicate member, trailing document, wrong type, not JSON) |
| `missing_token`, `token_size` | The access token is absent or empty, or a supplied refresh token exceeds its size limit |
| `claims`, `account`, `lifetime`, `validation` | Invalid access or ID claims, account mismatch, expired or too-short access lifetime, or other invalid access metadata |
| `intent_fence`, `intent_save`, `intent_journal` | Before the POST, failed rollback fence, unconfirmed intent or rollback save, or unreadable or mismatched intent readback |
| `fence`, `save`, `journal` | After the POST, failed leadership check, unconfirmed replacement or Ready save, or unreadable or mismatched replacement readback |

Only the keeper can dispatch a refresh. It retains the durable intent, Lease
fences, one POST and NeedsLogin handling after possible dispatch. A new leader
cannot replay an unresolved intent. The reason adds no permission to retry,
resume or publish. Provider response text, headers, tokens, token lengths and
account IDs stay out of observability.

## 2026-12-28 change: allow omitted ID or refresh tokens, an unchanged refresh token and extra fields

Six of six automatic refreshes failed, the last on 2026-12-27. The live keeper
recorded no reason, and the production cause is still unproven. The change below
removes four refusals that the pinned client does not make: an unknown member, a
`token_type` or `scope` that is not text, a missing ID token, and a missing or
unchanged refresh token. A member written twice is still refused. The keeper stays stricter than the client elsewhere (see
"Left alone, on purpose" and the list after it). It is a fix for a known gap in
the table, not a finding of the cause.

What the keeper does now, for an HTTP 200 reply:

- It decodes with the tolerant decoder, as the Claude transport does. Unknown
  members are ignored. Duplicate members, trailing documents, wrong types and
  oversize bodies are still refused (`decode`, `body`). `token_type`, `scope`
  and `expires_in` supply nothing, so a value of any type is accepted.
- It reads members by exact name, as serde does in the client. A name that only
  resembles one, by case or by a Unicode fold (`REFRESH_TOKEN`, `refreſh_token`),
  is an unknown member: ignored and flagged. See "Exact member names" below.
- An absent, null or empty `id_token` keeps the stored ID token. A supplied one
  must still pass the claims and account checks.
- An absent, null, empty or repeated `refresh_token` keeps the stored refresh
  token. A supplied one must still fit `MaxTokenBytes`. The client keeps the
  stored value for absent and null only. For an empty string it aborts on an
  empty `id_token` and stores an empty `refresh_token`. The keeper is
  deliberately more lenient for the empty string.
- An absent or empty `access_token` is still `missing_token`. The access claims,
  same-account, validation and minimum-lifetime checks are unchanged.
- New lifetime rule. When the refresh token is kept (absent, null, empty or
  repeated) and the new access expiry is not later than the stored one, the
  keeper refuses the reply as `lifetime`. Such a reply adds no lifetime, yet it
  would be accepted, raise the generation and cut the refresh lead (a third of
  the remaining life) each time, so a lapse would give about 17 minutes of
  warning instead of about a day. The rule does not apply when the provider
  issued a new refresh token: refusing that would discard a new credential, and
  that case behaves as it did before this change.

Why the client source supports it: in both pinned versions the three tokens are
optional strings, serde ignores extra fields, and persistence keeps an absent
field and assigns a supplied one without comparing it to the old value. See the
"Reply fields and rotation" row. A repeated refresh token is therefore normal for
the client. If the provider sent such a reply, the old strict checks would have
erased a login the provider had just refreshed. That is a possible cause, not a
finding.

### Exact member names

The first version of this change decoded the reply into a Go struct. Go also
matches a struct field to a name that differs in case or by a Unicode fold, and
the last match wins, while the duplicate check compares exact names. An
independent review (OP1154 note 14533) showed the result with synthetic replies:

- A new `refresh_token` followed by an empty `REFRESH_TOKEN` read as "no refresh
  token". The keeper kept the old, possibly spent token, published Ready, logged
  no `unknown_field`, and sent the old token at the next due refresh.
- An `id_token` for another account followed by an empty `ID_TOKEN` passed the
  account check, because the stored ID token was used instead.

The keeper now decodes the reply into its members by exact name, after the same
bounded checks for size, nesting, duplicates and trailing documents. An alias in
any position, with any value, can neither supply, replace nor clear a token. An
escaped spelling of the exact name (`refre\u0073h_token`) is the exact name in
JSON, so it is read, and beside the plain spelling it is a duplicate. A reply
that has only an alias of `access_token` is `missing_token`; the keeper before
this change read it as the access token, and the client does not.

### Evidence

After a refresh is confirmed Ready, the keeper logs one INFO line,
`Codex refresh accepted`, with `allowances` set to `none` or a comma list from
this closed set:

| Word | The accepted reply |
| --- | --- |
| `unknown_field` | held a member other than the three tokens, `token_type`, `scope` and `expires_in`, aliases included |
| `token_type_not_text`, `scope_not_text` | held that member with a value that is neither a string nor null |
| `kept_id_token` | had no ID token, so the stored one stays |
| `kept_refresh_token` | had no refresh token or repeated the one sent, so the stored one stays |

The line never carries a field name, value, length, account or provider text.
`none` means the keeper's old checks on the reply's members would have passed
too. It is about that one reply. Neither `none` nor any word shows why an earlier
refresh failed. The next natural due refresh will show which allowance, if any,
that reply needed. If a refresh still fails, its `reason` names the branch.

Left alone, on purpose:

- The request (URL, body, headers), the 3 s request timeout, HTTP 200 only and
  the single POST with no retry. The client waits 45 s in 0.177.3, but
  `codexRequestBudget` (request, save and safety margin) must fit inside the
  Lease renew deadline, so the timeout cannot grow without a design of its own.
  A timeout is reported as `timeout` and not guessed at.
- The intent, replacement, readback and Ready saves, and their Lease fences. A
  kept refresh token passes through them unchanged, and an interrupted
  replacement is still an unresolved intent that needs a fresh login.
- Erasing the refresh token after a real failure, halting and paging.

Stricter than the client, and still ending in a new sign-in:

- A 2xx status other than 200, such as HTTP 201. The client decodes any 2xx.
- A kept refresh token without a later access expiry (the lifetime rule above).
- Nesting deeper than 16 levels anywhere in the body.
- A duplicate member, even inside a member the keeper ignores.
- A body over 64 KiB (`codexauth.MaxBytes`). The client sets no such cap.

Three limits. `kept_refresh_token` does not say whether the token was absent,
null, empty or repeated. The lifetime rule asks only for a later expiry, so it
does not promise a full day of warning: a kept token with one more second of
access passes. And exact names apply to the reply only. `codexauth.Claims`, which
reads the payload inside a provider-signed token, still uses Go's name matching,
as it did before this change; session pods and stored records use it too.

Still unknown: which reply or failure the production attempts saw, whether the
provider returns a shape beyond the five words in the table above, and whether
the stored ID token's age matters to any client. A timeout or a rejected refresh
token would not be fixed by this change.
