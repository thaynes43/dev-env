# DESIGN-082 | Approve from the phone in one flow

**Status** 2026-12-29: Proposed. Slice 1 is being built. The decision page is a prototype. Everything in section 7 is held for Tom. [OP219](https://work.haynesnetwork.com/work_packages/219), with OP254 (Asks) and OP614 (update approvals). It builds on [DESIGN-034](034-agent-asks-and-approvals-board.md) and [ADR-021](../adrs/021-grants-through-the-asks-board.md) grant cards, and changes no authority by itself.

## 1. What Tom asked for

Tom, 2026-12-29, as Meatball recorded it on OP219 (15417 and 15428):

> "the dev env approval push doesn't work, the link doesn't open what I'd need to approve things"

> "It's more than fixing the links I need it to bring me to some user friendly app like we do with Claude code approval pushes directly from that app our website for dev-env is unfinished and terrible and I'm always stuck at the auth screen and then brought nowhere useful after. Ideally the push could be self contained with the approval so it's all one fluid flow"

The goal: a push arrives, one tap shows the one request, one clear action decides it, and the agent carries on. No login screen in between and no portal to navigate.

## 2. Why today's flow fails

| Step | Today | Evidence |
| --- | --- | --- |
| Tap away from home | Nothing opens. The portal host is on the home network only | Internal Traefik and DNS by design. No portal sign-in has started since 2026-11-25, though six pushes went out from Dec 23 to Dec 28 (portal database insert counter and external access log) |
| Sign in | Asked nearly every time | The portal session ends with the 5-minute access token. Authentik's session ends with the browser (`session_duration` and `remember_me_offset` are 0). A link opened inside another app uses that app's own cookies |
| Sign in, inside the ChatGPT app | Stalled nine times on 2026-11-25 | OP945. Cause never found |
| After sign-in | Before 2026-11-25, always the Sessions list | Fixed by OP945 (#1266), which returns to the Ask |
| Slow sign-in | A line of plain text and no way back | `login-ttl` is 1 minute. Slice 1 adds a way back |
| The page | One card inside a full portal, with its menus | `web/portal/asks.html` |

The phone itself gave no record, so the first row is a strong inference, not a trace.

## 3. What a phone allows

| Route | Decide on the notification itself? | Verdict |
| --- | --- | --- |
| Pushover | No. Its API documents a link and, for emergency messages, an acknowledgement. No approve or deny buttons are documented. An acknowledgement means "seen" and must never count as approval | Keep it to deliver the link |
| Home-screen web app with web push | No. iOS supports web push for web apps added to the Home Screen (16.4 and later), but Safari has no notification action buttons. A tap can open one exact page | **Recommended** |
| Native iPhone app | Yes. iOS lets an app's notification button require the phone to be unlocked | The only secure way to decide on the notification. Needs an Apple developer account, a push key, signing and upkeep. Later, if one tap plus Face ID is not enough |
| Home Assistant app | Yes, with buttons that can require unlock | Rejected, as in DESIGN-001 D-26: the tap returns as a Home Assistant event, and agents hold a tool that can fire events, so an agent could forge an approval |
| Claude app question | In the app, yes. It works away from home today | Good for a Claude session's own questions. The answer passes through the agent, so it is the agent's word, not proof of Tom (R-03, D-88). It does not serve Codex |
| GitHub app | In the app | Right for updates that are pull requests. Tom's GitHub approval is already the record (OP512). OP614 lists them. No change here |

Sources, read 2026-12-29: [Pushover API](https://pushover.net/api), [WebKit on web push](https://webkit.org/blog/13878/web-push-for-web-apps-on-ios-and-ipados/), [WebKit on declarative web push](https://webkit.org/blog/16535/meet-declarative-web-push/), [browser support data for notification actions](https://github.com/mdn/browser-compat-data/blob/main/api/Notification.json), [Home Assistant actionable notifications](https://companion.home-assistant.io/docs/notifications/actionable-notifications/), [Claude Code Remote Control](https://code.claude.com/docs/en/remote-control), [Apple on unlock-required notification actions](https://developer.apple.com/documentation/usernotifications/unnotificationactionoptions/authenticationrequired), [GitHub notifications](https://docs.github.com/en/subscriptions-and-notifications/get-started/configuring-notifications).

So a push that holds the whole approval needs a native app. The web app gets to: tap, read, Approve, Face ID.

## 4. The recommended experience

1. The push says an agent needs a decision. It carries no request details.
2. A tap opens one page for that one request, in the dev-env web app on the Home Screen.
3. The page shows, in this order: the request in one sentence; which agent asks and for which task; the exact target; what it allows and for how long; what happens on no; when the request expires.
4. **Approve** and **Deny** stay at the bottom of the screen, in reach of a thumb. Neither is preselected.
5. Face ID confirms an approval. Deny needs no Face ID.
6. A receipt says what was decided and when, and then whether the agent has picked it up. "Saved" and "the agent continued" are separate facts, and the second shows only when there is proof.
7. If more requests wait, the receipt offers the next one. Otherwise it says there is nothing else.

A request that is already answered, withdrawn, expired or changed shows that state and no buttons. An unknown request says so. Each of these has a way to the open requests.

## 5. Secure binding

These rules hold in every stage:

- The link holds only the random Ask ID. No token, code or decision. A GET never decides anything, so a preview or a prefetch cannot approve.
- The page's form carries a digest of exactly what was shown: Ask ID, question, scope, expiry, and for a grant its UID and scope. The server reads the request again and refuses the answer if the digest differs.
- The existing checks stay: the signed-in person's current group, exact origin, form token, one answer per request, and expiry checked at the moment of the answer.
- No agent, session or relay can answer. The record keeps the person's issuer and subject.
- An unclear result is shown as unclear, and only the identical answer can be sent again.

With Face ID (stage 3), the server makes a random challenge, keeps it with the Ask ID, the digest, the decision and the session, accepts it once and drops it after two minutes. The passkey must report that it verified the person. This makes a longer sign-in safe: a stolen session could read requests but not approve one.

## 6. Stages

| Stage | What Tom gets | Needs his OK |
| --- | --- | --- |
| 1. Honest link | The push says it opens on the home network. A failed sign-in leads back to the same request | No |
| 2. Decision page | The page in section 4 without Face ID, on the current host and sign-in. The push link opens it | No new authority or route. Normal review and release |
| 3. Fluid away from home | The page opens anywhere, with no login screen in normal use, and Face ID on Approve | Yes, section 7 A, B and C |
| 4. Own push | The web app on the Home Screen sends its own push. Pushover stays as the fallback until the phone test passes | Yes, section 7 D |
| 5. Native app | Approve on the notification | Yes. Only if stage 4 is not enough |

## 7. Held for Tom

Nothing here is started.

**A. How the phone reaches it away from home.** Recommended: a home VPN on the phone that turns itself on when he leaves home Wi-Fi. dev-env stays off the internet. Whether his phone or router has one set up is unknown. The other way is a public address that serves only the decision page behind Authentik. That needs no VPN, but puts an approval page on the internet: a new host, tunnel entry, route, sign-in callback and network policy.

**B. Staying signed in.** A sign-in flow for this one app that remembers the phone, for example for 30 days. Changing the shared Authentik flow instead would change every household app, so this does not do that. It should go live only together with C.

**C. Face ID on Approve.** A passkey for this app, registered once. It adds a check. It adds a stored public key and a one-time setup on the phone.

**D. The app's own push.** A new signing key for web push, kept by the keeper, and outbound access to Apple's push service.

## 8. Proof

Each stage records source, tested, installed and accepted separately.

- **Tests:** the right request after a cold sign-in and with a live session; answered, withdrawn, expired, unknown and changed requests; the wrong person; two answers at once; a repeated send; a lost response; a link preview. An approval never comes from any of these by accident.
- **Browser:** WebKit at iPhone size, against the real portal code with a stand-in sign-in. This is a test, not acceptance.
- **Installed:** the running image digest and a read of the live page.
- **Accepted:** Tom, on his iPhone, away from home, opens a real push and decides one harmless request, and the agent continues. No push is sent for this until he says he is ready.

The OP945 stall must be tried again on the real phone. Stage 4 avoids it only if the web app opens in its own window, which that test has to show.
