# DESIGN-073 · Codex keeper refresh outcomes

[OP1154](https://work.haynesnetwork.com/projects/haynes-engineering/work_packages/1154)
records five failed due refreshes. Each stopped the keeper about one day before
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
| Reply fields and rotation | `id_token`, `access_token` and `refresh_token` are optional strings. Serde ignores extra fields. Persistence preserves absent fields and assigns supplied fields without testing equality. [Response](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1709-L1714), [persistence](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1598-L1622) | Same shape and assignments. Persistence additionally compares the old stored material before writing. [Response](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1928-L1933), [persistence](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1799-L1842) | Requires all three fields and a different refresh token. Permits typed `token_type` and `scope`, plus raw JSON `expires_in`. Rejects any other member. |
| Failure | Treats HTTP 401, HTTP 400 with invalid_grant and known expired, reused or invalidated codes as permanent. Other rejections and invalid reply decoding are transient. Transport errors are handled separately. [Auth manager](https://github.com/openai/codex/blob/d27764b82f7118f674371e6d6e76271d9d606edb/codex-rs/login/src/auth/manager.rs#L1649-L1706) | Same classifications. Its Auth Manager rejection diagnostics omit provider detail. [Auth manager](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L1872-L1925) | Requires fresh sign-in after a refusal or ambiguous dispatch. No provider error details are logged. |

The clients accept replies that the keeper would reject. Their source establishes
what they accept, while the response or failure branch from any of the five due
attempts remains unknown. OP1154 ships diagnostics only. The first natural due
attempt after a separate install decision can identify the failing branch.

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

| Outcome | Meaning |
| --- | --- |
| `ok` | Replacement confirmed Ready |
| `request` | Request could not be constructed |
| `timeout`, `canceled`, `network` | Deadline or cancellation during transport or body read, cancellation of the worker context, or another send error |
| `http_400`, `http_401`, `http_403`, `http_429` | Exact response status |
| `http_1xx`, `http_2xx`, `http_3xx`, `http_4xx`, `http_5xx`, `http_other` | Other non-200 replies by status class |
| `body`, `decode` | Response body unreadable or over the cap, or rejected by the strict decoder |
| `missing_token`, `token_size`, `same_token` | A required field is empty, the refresh token exceeds its size limit, or it equals the previous one |
| `claims`, `account`, `lifetime`, `validation` | Invalid access or ID claims, account mismatch, expired or too-short access lifetime, or other invalid access metadata |
| `intent_fence`, `intent_save`, `intent_journal` | Before the POST, failed rollback fence, unconfirmed intent or rollback save, or unreadable or mismatched intent readback |
| `fence`, `save`, `journal` | After the POST, failed leadership check, unconfirmed replacement or Ready save, or unreadable or mismatched replacement readback |

Only the keeper can dispatch a refresh. It retains the durable intent, Lease
fences, one POST and NeedsLogin handling after possible dispatch. A new leader
cannot replay an unresolved intent. The reason adds no permission to retry,
resume or publish. Provider response text, headers, tokens, token lengths and
account IDs stay out of observability.
