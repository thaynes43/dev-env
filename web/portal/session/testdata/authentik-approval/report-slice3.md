# OP219 slice 3

[Draft PR #1412](https://github.com/thaynes43/dev-env/pull/1412) is based on
dev-env main `a68d58c97253ff602834b1d549b0ac084d35a046`. The second run used
the harness at `86d2918af143bb27d4a41d79f2ad0190130df2f0`. It answered the
cross-client questions and timed out waiting for a specific logout landing URL.
[Second CI job](https://github.com/thaynes43/dev-env/actions/runs/52632796521/job/162875106784)

| Question | Answer | Evidence | Effect on DESIGN-082 |
| --- | --- | --- | --- |
| 1. Refresh after browser close, logout or admin deletion | Closing Chrome dropped its login from the new browser despite one remaining Authentik row. Admin deletion returned HTTP 204 and left zero Authentik rows. Refresh returned HTTP 200 after each. Logout evidence is pending. | Cases 1a and 1c | The server grant can outlive the browser login. |
| 2. Other app sign-in and the effect of refresh on sessions | Before deletion, `other` used SSO. After deletion, `other` asked for the default sign-in while the approval refresh still returned HTTP 200. Refresh left the live session identity and expiry intact and created zero authenticated rows after deletion. Neither refresh sent an Authentik session cookie. | Case 2 | A cookie-free refresh is independent of shared Authentik SSO. |
| 3. Rotation, fixed expiry and replay | With a one-second threshold, refresh normally omitted `refresh_token`. The original stayed usable and its expiry stayed at 30 days. Within the final second Authentik returned a new token with a later expiry. An untouched short-lived token got HTTP 400 `invalid_grant` after expiry. With threshold zero, Authentik returned a replacement and refused the old token with HTTP 400 `invalid_grant`. The replacement worked after the replay. | Cases 3a–3c | The threshold alone cannot enforce the hard 30-day limit from setup. An ordinary successful response may require retaining the original refresh token. |
| 4. Immediate group removal | The group disappeared from the next UserInfo call with the existing token and from the call with a newly refreshed token. Both returned HTTP 200 and `groups: []`. Refresh still returned HTTP 200. | Case 4 | Check live UserInfo membership before every protected operation. |
| 5. Revocation and already-issued access | For a valid refresh token and an unknown token, revocation returned HTTP 200, `Content-Type: application/json`, and the same literal body `{}`. The revoked refresh then got HTTP 400 `invalid_grant`. UserInfo still accepted both access tokens issued before revocation. | Case 5 | The revoke response acknowledges an idempotent request. The follow-up refresh establishes refusal. Each protected operation needs a usable refresh token for immediate phone removal to take effect. |
| 6. Account disable and re-enable | With the same pre-disable tokens, UserInfo returned HTTP 401 and refresh returned HTTP 400 `invalid_grant` during disable and after re-enable. | Case 6 | The tested UserInfo and refresh path cuts off access immediately and a re-enable requires a new grant. |
| 7. Cross-application client and token use | `other` credentials with the approval refresh gave HTTP 400 `invalid_grant`. Using the approval secret with the other client ID, or using approval credentials with an authorization code for `other`, gave HTTP 400 `invalid_client`. Each client's own control gave HTTP 200. | Case 7 | The two clients' credentials and grants are distinct at token exchange. |
| 8. Approval-only Authentik passkey fallback | Pending virtual-authenticator run. | Case 8 | Pending |

The upstream containers were disposable. The patched deployment, approval
app, iPhone, installed release and owner acceptance are outside this slice.
