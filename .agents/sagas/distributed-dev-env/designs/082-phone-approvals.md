# DESIGN-082 | Approve from the phone in one flow

**Status** 2026-12-30: Proposed. The decision page, the private build of 7B and 7C (section 9) and the operator account (section 10) are source, switched off. None of it is installed. Everything in section 7 stays held for Tom. [OP219](https://work.haynesnetwork.com/work_packages/219), with OP254 (Asks) and OP614 (update approvals). It builds on [DESIGN-034](034-agent-asks-and-approvals-board.md) and [ADR-021](../adrs/021-grants-through-the-asks-board.md) grant cards, and changes no authority by itself.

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
| Native iPhone app | Yes. iOS lets an app's notification button require the phone to be unlocked. Unlocking is not proof to the server, so the app must also sign the exact request | The only route here that can decide securely on the notification. Needs an Apple developer account, a push key, signing and upkeep. Later, if one tap plus Face ID is not enough |
| Home Assistant app | Yes, with buttons that can require unlock. Tom already has the app | Not for approving. See below |
| Claude app question | In the app, yes. It works away from home today | Good for a Claude session's own questions. The answer passes through the agent, so it is the agent's word, not proof of Tom (R-03, D-88). It does not serve Codex |
| GitHub app | In the app | Right for updates that are pull requests. Tom's GitHub approval is already the record (OP512). OP614 lists them. No change here |

Sources, read 2026-12-29: [Pushover API](https://pushover.net/api), [WebKit on web push](https://webkit.org/blog/13878/web-push-for-web-apps-on-ios-and-ipados/), [WebKit on declarative web push](https://webkit.org/blog/16535/meet-declarative-web-push/), [browser support data for notification actions](https://github.com/mdn/browser-compat-data/blob/main/api/Notification.json), [Home Assistant actionable notifications](https://companion.home-assistant.io/docs/notifications/actionable-notifications/), [Claude Code Remote Control](https://code.claude.com/docs/en/remote-control), [Apple on unlock-required notification actions](https://developer.apple.com/documentation/usernotifications/unnotificationactionoptions/authenticationrequired), [GitHub notifications](https://docs.github.com/en/subscriptions-and-notifications/get-started/configuring-notifications).

**Home Assistant, looked at again on 2026-12-29.** Its event names the user (`context.user_id`), so a check could refuse an event fired by the agents' own account. That is not enough:

- Agents hold Home Assistant tools that fire events and change automations. Home Assistant itself would then decide what counts as Tom's approval, and agents can change Home Assistant.
- Nothing in the event is signed by the phone over the exact request, so the broker could not tell a real tap from a made-up one.
- Its web address is on the home network only, so whether a button works away from home is unverified.

It would become safe only if the phone signed the request itself, which its documentation does not offer. Which account the agents' tools use was not checked. It could carry the same link as Pushover, which gains nothing.

On an Apple Watch a double tap can run the first harmless button of a notification. If a native app is ever built, its first button must be Review, never Approve.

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

With Face ID (stage 3), the server makes a random challenge, keeps it with the Ask ID, the digest, the decision and the session, accepts it once and drops it after two minutes. The passkey must report that it verified the person. A stolen session cookie lasts minutes. In that time it could read requests and deny them, but not approve one. A false deny stops an agent and shows in the record, and the agent can ask again.

## 6. Stages

| Stage | What Tom gets | Needs his OK |
| --- | --- | --- |
| 1. Honest link | The push says it opens on the home network. A failed sign-in leads back to the same request | No |
| 2. Decision page | The page in section 4 without Face ID, on the current host and sign-in. The push link opens it | No new authority or route. Normal review and release |
| 3. Fluid away from home, without a VPN | The page opens anywhere, with Face ID instead of a login screen, and Face ID on Approve | Yes, section 7 A, B and C |
| 4. Own push | The web app on the Home Screen sends its own push. Pushover stays as the fallback until the phone test passes | Yes, section 7 D and section 12 |
| 5. Native app | Approve on the notification | Yes. Only if stage 4 is not enough |

## 7. Held for Tom

Nothing here is started.

**A. A narrow public address for the decision page.** Tom said on 2026-10-15, about work items, as Meatball recorded it on OP219 (15436):

> "Yes not for the public though just for users of my lab auth'd by Authentik. I want to be able to manage work items on the go without VPN like when I'm on my work network"

That was about OpenProject, which has had a public address behind Authentik since then. It is not consent for this one, but it rules out a home VPN as the lasting answer. The exact proposal:

| Part | Proposal |
| --- | --- |
| Host | One new name under `haynesnetwork.com`, for example `approve.haynesnetwork.com`. The portal stays on the home network |
| Served | One request page, its answer, the list of open requests, sign-in and callback, and the web app's own files. Every other path is refused by the server and again by the route |
| Not served | Sessions, conversations, usage, sending messages, launching, claims |
| Process | A separate deployment of the portal image that mounts only what these routes need. A fault in the portal's larger surface is then not on the internet |
| Sign-in | Its own Authentik application, for Tom only: his exact account, and the portal's group as well. Another person needs his explicit yes |
| Record | Each Authentik application has its own issuer, so an answer given here carries a different issuer from one given on the home-network portal. The server accepts exactly these two issuers, checks the person's group with the application that signed them in, and stores the issuer and subject it saw. The record shows which address was used. It does not merge the two into one identity. An unclear answer is retried only from the address that sent it |
| Limits | The existing limit on sign-in starts, plus a limit on answers |
| Network | The tunnel and the external Traefik reach only this service. It reaches only Authentik, its database and the operator |
| Source change | The portal fixes its host, origin, callback, Authentik issuer and client ID in code (`web/portal/session/production.go`). The new host and its own Authentik application each need a reviewed code change there |
| Undo | Remove the route. The home-network portal keeps working |

What it costs: anyone on the internet can reach the sign-in page of a service that approves access. Section 5 and C are what stand behind it.

**B. Opening with Face ID instead of a login screen.** Revised 2026-12-29: the first version kept Tom signed in to Authentik itself, which would also have kept other household apps open. This version touches only this app. Authentik's shared sign-in, its flows and its session length do not change.

- **Setup, once:** Tom signs in through Authentik as today, then adds a passkey for this app on the phone.
- **After that:** a link opens the page, the page asks for Face ID, and the exact request appears. No password, code or Authentik screen.
- **On the phone:** only the passkey, in the phone's keychain, and a session cookie that ends after ten minutes at most. A new cookie is given only after Face ID with that phone's own passkey, or after a full Authentik sign-in. The refresh token alone never creates or extends one, so a stolen cookie cannot be kept alive. Nothing long-lived sits in the browser, and nothing secret is in a link.
- **On the server:** this app's own Authentik application also grants `offline_access`, so the server holds one refresh token for each phone set up. The token never goes to the phone. The server uses it to get a new access token, then reads the person's groups from Authentik's UserInfo, as the portal does today, before every read and answer.
- **Kept safe from agents:** an agent's normal access can open a shell in the database pods, so the database counts as readable and writable by agents. Every phone record, with its passkey and its token, is sealed with a key that only this service holds, and bound to the person and the phone. A copied record is unreadable, and a changed or added one is refused. The key is in a Secret that only this deployment mounts, in a namespace of its own where agents can neither read Secrets nor open a shell. `dev-agents` is not such a place, because a workbench session can open a shell there (section 10). Cluster controllers that may read Secrets stay trusted, as they are for the portal's key today.
- **Limits:** 30 days from setup, then one normal sign-in. The app enforces this itself, from the setup time inside the sealed record, because Authentik can move the end later. At most three phones or computers.
- **Ending it:** Tom can remove a phone on the page. The server first revokes the phone's token at Authentik, then tries to use it, and shows the phone as removed only once Authentik refuses it. The answer to the revoke request alone proves nothing, because it is the same for an unknown token. Until then the page says the removal is not finished. This is also what refuses an old record put back in the database: its seal is valid, but its token no longer works, and without a working token there is no read and no answer. Removing the person from the group, or turning off the account, stops it at the next read.

What a throwaway Authentik 2026.8.5 showed on 2026-12-29 ([job](https://github.com/thaynes43/dev-env/actions/runs/52634864011/job/162882021273), dev-env #1412):

| Question | Answer | What the app must do |
| --- | --- | --- |
| Does the token work after the browser's Authentik session ends? | Yes, after closing the browser, after logout and after an administrator deletes the session | |
| Does another application still ask for its own sign-in? | Yes. Using the token neither creates nor extends an Authentik session | Use the token from the server only |
| Is the end fixed? | With `refresh_token_threshold` at one second the token stays the same and its end does not move, except that a use in the last second gives a new token with a later end | Enforce the 30 days itself, and never store a token from after the end. The one-second threshold is a requirement for this app's Authentik application |
| Does removing the group show at once? | Yes, in the next UserInfo, also with an old access token. Refresh itself keeps working | Read UserInfo before every read and answer |
| Does revoking stop access at once? | The refresh token, yes. Access tokens already given out still work, for at most five minutes | Refresh first, every time. Never rely on a stored access token |
| Does turning off the account stop it? | Yes, for both kinds of token, and turning it on again does not bring them back | |
| Can another application use the token? | No | |

The patched build we have installed gave the same answers in the same test ([job](https://github.com/thaynes43/dev-env/actions/runs/52638490675/job/162894075407)). Not covered: a real iPhone and the app itself.

If Authentik cannot be reached, or answers in a way the server does not expect, nothing is read and nothing is sent.

What it costs: a new long-lived secret on the server. This service is its only owner, and its two copies take a database lock before using it, so the rule of one owner for each refresh token holds. If the token is lost or refused, Tom signs in once more.

**Rejected: a passkey sign-in at Authentik itself, used only by this app.** It worked in the same test, with no password and no token on the server. But it starts an ordinary Authentik session, and the other application then opened in that browser without a sign-in. That is the side effect this version exists to avoid.

**C. Face ID on Approve.** Each approval needs a new signature from the same passkey. The signature covers a random challenge, and the server keeps which request that challenge belongs to, so it counts for that request only. What the screen shows depends on the page being delivered unchanged (section 11, who is trusted). Opening the page never counts as approving. Setup must follow a full sign-in, and it must notify Tom, because whoever adds a passkey can approve. Only three things in a phone's record may change, and each change seals it again: the removed mark, a new token if Authentik gives one, and the passkey's use counter and flags, which the phone reports with every signature. The passkey's key and the setup time never change. Replacing a passkey means removing the phone, with its token revoked as above, and setting it up again. So no old record keeps a working token. B and C go live together.

**D. The app's own push.** A new signing key for web push, kept by the keeper, and outbound access to Apple's push service. Section 12 has the exact proposal.

## 8. Proof

Each stage records source, tested, installed and accepted separately.

- **Tests:** the right request after a cold sign-in and with a live session; answered, withdrawn, expired, unknown and changed requests; the wrong person; two answers at once; a repeated send; a lost response; a link preview. An approval never comes from any of these by accident.
- **Browser:** WebKit at iPhone size, against the real portal code with a stand-in sign-in. This is a test, not acceptance.
- **Sign-in with a real Authentik:** a throwaway Authentik in CI: first setup, a later visit with only the passkey, the end of the 30 days, a removed phone, the old record of a removed phone or a replaced passkey put back in the database, a changed or added record, a removed group and an account turned off. The Authentik half of this is shown in 7B. The app's half needs the app. The Claude Duet work proves its sign-in this way (dev-env #1386), and this should reuse that method.
- **Installed:** the running image digest and a read of the live page.
- **Accepted:** Tom, on his iPhone, away from home, opens a real push and decides one harmless request, and the agent continues. No push is sent for this until he says he is ready.

The OP945 stall must be tried again on the real phone. Stage 4 avoids it only if the web app opens in its own window, which that test has to show.

## 9. Private build

Meatball asked on 2026-12-29 (OP219 notes 15609 and 15620) for the source and its tests now, with nothing live. This section is what gets built. It needs no address, no Authentik application, no real passkey and no change to the installed portal.

**Shape.** A separate mode of the portal program, off unless asked for, with its own list of allowed paths. It reuses the decision page and the answer path of stage 2. It refuses to start with settings for any other portal feature. The installed portal behaves as before.

**A phone record** holds the person's issuer and subject, the passkey's public key, the refresh token and the setup time. It is sealed as section 7B says, in its own table. Apart from unfinished removals, no copy is kept in memory between requests, so both copies of the server see a change at once.

**Before every read and every answer,** in this order. Any failure, timeout or unexpected reply stops it:

1. The session cookie is known and younger than ten minutes.
2. The phone record opens, belongs to this session, is not marked removed, and is less than 30 days old by the server's clock.
3. Under a database lock for that phone, the refresh token gives a new access token.
4. UserInfo with that token shows exactly Tom's account and the group.

**Setup** needs a full Authentik sign-in, then a passkey with the person verified. The app asks Authentik for a sign-in no older than two minutes, checks the signed time itself with five seconds of allowance, and ends setup five minutes after that sign-in. So Tom types his password once, or not at all if he has just signed in. This sign-in is an ordinary Authentik session: other household apps may open in that browser until it ends. Opening requests later never creates or extends one. **Opening** needs the passkey of a stored phone.

**Approve** needs a new passkey signature. The server makes a random challenge, bound to the request, its digest, the decision, the session and the phone. It works once, on either copy of the server, for two minutes. The server gives it to the phone sealed and stores only its use, so a stranger who asks for many creates no rows. The four checks run again after the signature and before the answer is sent.

**Removing a phone** deletes its file from the list of allowed phones first (section 11), then marks the record. Then the token is revoked and tried until Authentik refuses it. The wait between tries doubles, up to five minutes. Each try holds that phone's database lock, so two copies of the server never try the same phone at once. Until then the page says the removal is not finished, and that Tom can also end it in Authentik himself.

While Authentik is down, no phone gets in at all, because checks 3 and 4 fail. The unfinished removal is kept in the database and also in the memory of the server that took it. So deleting it from the database does not stop the retry.

An old record put back in the database, or a restart, does not bring a removed phone back, because its file is gone (section 11). If the token could not be revoked before its record was lost, it stays valid at Authentik until Tom ends it there, but this app no longer accepts the phone.

**Limits.** Only requests from a live phone session count against the limit on answers, for each session on its own. Strangers cannot use it up. An address on the internet still needs a limit for each visitor in front of it, because a stranger can make the server ask Authentik about a false sign-in code and look up a passkey in the database.

**Script.** A passkey needs a small script from the app itself. Without script, the request can be read in a live session and Deny works, but Approve cannot.

**Tests.** Every refusal above, on two copies of the server with one real PostgreSQL; a repeated, changed, late or borrowed signature; a phone removed between the page and the answer; Authentik down, slow and answering nonsense; a removal that starts while Authentik is down. The whole walk at phone width against the installed build of Authentik, with a virtual passkey in Chromium. WebKit has no virtual passkey in the test tool, so Face ID itself is shown only on the real iPhone.

**What the tests showed on 2026-12-30** (dev-env #1438, with the walk on our patched Authentik 2026.8.5, [job](https://github.com/thaynes43/dev-env/actions/runs/52695071712/job/163081013874)):

| Step | Result |
| --- | --- |
| Set up from the exact link | One password, one passkey, back to the same request |
| Open later, with and without a live session | The browser sent nothing to Authentik. Approve and Deny each wrote once |
| Used, changed, late or repeated answers, or another phone's signature | No second write |
| Group removed, or account turned off | The next read and answer were refused on both copies |
| Phone removed, also with Authentik down | Refused at once. The removal finished by itself after Authentik came back |
| Day 30 | Refused, although Authentik still accepted the token |
| An old sign-in in one browser and a new one in another | The old one had to give the password |

Not shown: a real iPhone, Face ID, a real push, and the notice Tom gets when a passkey is added. The operator and the keeper can send it (section 11, off by default), but the app does not call them yet.

## 10. The operator account the approval app uses

**Status** Proposed.

The approval app and its pods use `dev-env-approvals/dev-env-v2-approvals`. The operator reads the pod directly from the Kubernetes API. The token must name a live pod with the same UID and ServiceAccount. The operator refuses an unreadable pod or a pod being deleted.

The operator checks the account's route list before dispatch. The account can list open asks, read one ask by ID and post its answer. Section 11 adds the route to report a new phone. The section 12 home trial gives push signup to the home portal account. Giving this approval app its own signup route is later work. The broker refuses it as a grant delegate. This keeps the home portal's wider rights away from the approval app.

Each answer from the approval app must carry its configured HTTPS issuer, exactly as set. The home portal cannot send an answer with that issuer. These rules keep the two services from answering in each other's name.

The operator enables this account only with `--enable-portal-approvals` and `--portal-approvals-issuer` together. It also requires `--enable-asks` and `--session-namespace=dev-agents`. Asks and the home portal stay in `dev-agents`. The default leaves the approval account disabled.

With the pair set, the operator refuses to start if its own namespace, the session namespace or any other caller or delegate uses `dev-env-approvals`. At startup it checks CallerPolicies in `dev-env-system`. A CallerPolicy cannot grant access from `dev-env-approvals` while the pair is set. The approval account can never be a CallerPolicy caller.

Installation needs the `dev-env-approvals` namespace and permission for the operator to get pods there. The operator also needs to list CallerPolicies in `dev-env-system` for its startup check. Workbench stays a trusted admin session. The install needs a guard that denies every ServiceAccount in `dev-agents`, including workbench, all writes, exec, attach, port-forward and proxy in `dev-env-approvals`. The guard must also deny those accounts changes to the Flux objects that deploy the approval app. This PR supplies source and tests. The namespace, permissions, guard and Flux deployment are separate install work.

## 11. What a public address needs first

**Status** Proposed, 2026-12-30. The list of allowed phones and the operator and keeper halves of the notice are on main, off by default. The public mode is built, off by default (dev-env #1454). All of it is source and disposable tests, asked for in OP219 note 15895. No address, namespace, volume, account, secret, right or push exists, and none is made before Tom's yes.

**A list of allowed phones outside the database.** Built in the private mode (dev-env #1447). Two risks in the first private build had one cause: the only lasting record of a removal was in the database, and an agent can write there. So each phone also gets one small file, named with a keyed hash, on a volume that only this app mounts, in the closed namespace of section 10.

- The hash covers the phone's random ID and the generation. The generation is a random value kept in the app's Secret and stored in every row. Changing it makes every stored phone, session and file invalid, so it also cuts off all phones. The server reads it at start, so this takes effect when both copies have restarted. The fastest full stop is taking the route away or turning the Authentik application off. The hash key comes from the app's sealing key, which is in the Secret and not in the database. Each setup makes a new ID with its own passkey, and no path replaces the passkey of an existing ID. So an older record of the same ID holds the same passkey, and a removed or replaced phone has no file.
- Setup writes the file before it stores the phone. A phone without its file is refused.
- Removing a phone deletes the file first. Both copies of the server share the volume, so both refuse from then on. A restored database row, a restart or an unreadable record does not bring the phone back.
- If the file cannot be deleted, the server still tries to mark the record, so the other copy refuses too, and it tries again until the file is gone. Until then the page says the removal is not finished.
- The file is checked wherever the removed mark is checked, last under the phone's row lock. If the volume is missing, empty, slow or broken, every phone is refused for that request, and works again when the volume does. A check has a short time limit.
- Files hold nothing secret, and go away after 31 days. The volume is not backed up, because an old copy would bring removed phones back. If it is lost, Tom sets his phones up again.
- The volume is CephFS, `ReadWriteMany`, storage class `ceph-filesystem`. CephFS takes back what other clients have cached before it finishes a delete, where NFS may keep showing a deleted file for a while. The server opens the file for each check and keeps no answer. Tests with one shared directory do not prove this across nodes. So before the page is public, two pods on two nodes must show it on this storage class: delete on one, refused on the other at the next check.

The first build had two database locks, and only one went. **The one that stays** is the lock for each phone around every use of its refresh token, so the token keeps one owner at a time. **The one that went** was a second lock that the server held open from the start of a removal until it is finished, only so that the other copy sees the removal when the database record is lost or put back. The file does that job, also after a restart. Revoking the token at Authentik stays as it is, and the page still says when that is not finished. Two cases remain. An answer already on its way when the removal starts still arrives. And if neither the file nor the record can be changed, and that server then restarts, the removal is forgotten. The page has then said that it was not finished, and how to end the phone in Authentik.

**A notice for every new phone.** The operator and keeper halves are built (dev-env #1446), off by default. The app does not hold the push keys. It tells the operator, with its own account and one more allowed route, that a phone was added. The message has an ID and a time, and no free text. The operator keeps it in one ConfigMap that GitOps ships, and the keeper sends a fixed text to Tom at once, at any hour, until the push service accepts it. Two programs write this one record: the operator adds notices, and the keeper marks them sent and removes sent ones after 40 days. Each write names the version it read, so neither can overwrite the other. A notice is marked only when the push service has accepted it. A restart in between can repeat a notice, never lose one. The operator stores at most five new notices in 24 hours, so at most five phones can be set up in that time. No agent account, workbench included, has a right to change ConfigMaps in `dev-env-system` today. The install adds an admission policy that lets only the operator and the keeper change it, as the session raise ledgers have, so that a later role cannot open it by accident. If the operator does not take the notice, the phone is not added.

**The public mode.** A third way to start the portal program, next to the installed and the private one. The host name, the Authentik application, the operator and the database are fixed in the code and cannot be set to anything else. It serves the same short list of paths as the private mode. It is tested under its real names on a closed test network that reaches nothing outside.

**A cookie the server made itself.** Strangers can send any cookie, and looking one up costs a database connection. So the session cookie and the setup cookie now have two parts: the random value, and a keyed tag over it (HMAC-SHA256). The tag's key comes from the sealing key and is different for each mode and each generation, and the tag names which of the two cookies it is. The server compares it in constant time before it asks the database, Authentik or the operator. A cookie without a right tag is refused there. The tag replaces no other check: the database still holds only a hash of the random value, and every read and answer still asks Authentik. Older cookies without a tag stop working, which costs one more sign-in or Face ID. Changing the generation ends all cookies once both copies have restarted.

**What Face ID proves.** The server asks for a verified person, and the phone decides how. That is Face ID, or the phone's passcode when Face ID fails or is off. The server cannot tell which. Apple also copies a passkey to the other devices on the same Apple account, and a passkey can be shared with other people or kept in another password manager. The server accepts any of these. So one entry in the list is one passkey, not one device: whoever can use it anywhere can approve, and removing the entry stops it everywhere. The pages must say so.

**Who is trusted.** An independent review of the public mode (2026-12-30) found no way for a stranger, or for another Authentik account, to reach a request. These still have to be trusted, and Tom's decision must name them:

- **The way the page travels:** Cloudflare, the tunnel and the external Traefik. Each could show one request and get another one signed. It could also take an open session, which can read, deny and remove that phone for ten minutes, or a setup session, which can add a passkey within five minutes. A new passkey always sends Tom a notice.
- **Whoever can change that way.** That is the cluster's administrators, and everyone who can merge to haynes-ops, which includes agents today. Tom can require his own approval on GitHub for those files. That is an option for him, not part of this design.
- **Sign-in links.** Someone else can start a sign-in and send Tom the link. If Tom signs in through it, the unused code stands in the address of the callback for up to a minute, and whoever can read that address in a log can set up a passkey. So no log may keep that address, and Tom starts a sign-in only from the page or from a real push.
- **Whoever can use his passkey,** as said above.

**Which requests it covers.** Approvals and access grants. A plain question from an agent is not shown on the phone page. Its push keeps today's link to the home portal, which opens only on the home network. The keeper sends the two kinds as separate pushes, approvals first, so that a question never stands in front of an approval (merged).

The home portal forwards a push link with `?ask=<id>` to the page for that request. If sign-in is needed, the person returns to that same request.

On 2026-12-30 Tom decided that Approve should save the home portal request or grant in one tap. The scope, duration and shell safety text appear on the same page as the button. The server still checks Origin, CSRF, the displayed request digest, the single-use request ID and current access before sending an answer to the operator. A finished page names the outcome first and shows the date and clock time. When it becomes visible again after more than five seconds, it opens the current list of open requests.

## 12. The home app's own push

**Status** Source and disposable tests for OP219 slice 9, 2026-12-30. Installation and iPhone acceptance are held.

Tom's third phone test saved the approval with one tap and kept him signed in.
The next push still brought Pushover to the front. The home portal will offer
a standalone Home Screen app that opens the exact request from its own push.

The app starts at `/portal/projects/dev-env/environments/internal/asks/open`,
a plain list of open requests. It uses the board's sign-in and live access
checks and reads only open requests. It distinguishes an empty list, an
incomplete read and an unavailable read. The full board is linked as
“All requests and history.” The public manifest and icons carry no request or
identity. The notification controls appear below the open list, in standalone
mode when the browser exposes `window.pushManager`. A tap requests permission.
The portal checks the exact Origin, session CSRF and current access twice, as
for an answer. The operator accepts only the bound home portal
ServiceAccount and the configured person's exact issuer and subject digest.

The three phone slots live in one precreated ConfigMap. A random ID saved in this
app installation identifies a slot through re-signup and removal. Each value
is sealed to the keeper with RFC 9180 HPKE, with the slot ID bound to the
envelope. A reader gets opaque slot IDs and ciphertext. Named ConfigMap
get/update and an admission rule avoid a new operator permission on Secrets.
The keeper verifies the person and the Apple address again when opening a record.

The existing Ask group reservation selects the push and preserves ordering and
rate limits. Each declarative notification uses fixed text and an HTTPS target
on the home origin. One request opens its detail page and a group opens the
list. A push can replace an open app page. An unsent note may be lost when the
notification opens a new request. The finished page still returns to the list.

The first enabled sender mode is `both`. In `own-first`, Pushover is skipped
only after a phone's push service returns HTTP 201 for the current group.
Approval and access request groups with a separate approval origin still
receive Pushover on that origin. The app uses
[WebKit's declarative Web Push API](https://webkit.org/blog/16535/) without a
service worker. A local WebKit browser can show the sign-in redirect to another
origin and the return to the request. Real iPhone acceptance must check Home
Screen installation, the OS permission prompt, Apple delivery, navigation when
the app is closed or already open, and Authentik cookie behavior after closing
and reopening the app. No sign-in lifetime changes are part of this slice.

### Delivery and stored state

The operator seals each slot with Go's `crypto/hpke` using X25519,
HKDF-SHA256 and AES-256-GCM. The ConfigMap contains up to three
`v1-<random-app-installation-id>` entries. The value is base64url HPKE output
with the subscription, issuer and subject inside. The opaque ID binds the
envelope to its slot. Sealing protects the contents and permits anyone with the
public key to create ciphertext. The named ConfigMap admission rule is what
prevents a forged entry from being written. Resource versions prevent lost
concurrent updates. Signing up again from the same app replaces its entry. On
load, an installation that previously enrolled with the current VAPID key
reposts its browser subscription in the same slot at most once an hour. The
app shows “on” only after a confirmed enrollment and reports an expired
subscription or a full store. Turning off on that phone removes the stored entry before unsubscribing in the browser. Clearing
the app's website data also clears its local ID. If that leaves an orphan
behind, Apple expiry clears it, or a later approved maintenance action can
clear the whole ConfigMap. The keeper's expiry removal compares the ciphertext
that led to the 404 or 410, so a concurrent replacement survives.

The keeper sends one encrypted RFC 8030 message per subscription in each
reserved Ask group. It uses RFC 8188 and 8291 for the encrypted body, and
the existing Go JOSE dependency for RFC 8292 ES256 signing. The HTTP push has
high urgency and a TTL of the longest time left among the grouped requests,
clamped to five minutes through 24 hours. An access request without a deadline
uses 24 hours. The VAPID JWT has a one-hour expiry for the Apple HTTPS origin.
The VAPID signing key and each message's ephemeral ECDH key are separate. It uses a direct HTTPS
client, with no proxy or redirects. Subscription data and notification contents
are excluded from logs. A 201 is acceptance by the push service. A 404 or 410
removes that entry. For a 429 or 5xx the keeper makes one further attempt
inside the same group reservation, after a one-second default delay or a
`Retry-After` of up to two seconds. A longer delay ends the attempt. Each HTTP
request has a two-second deadline. Other refusals log the status code only.
A request with no definitive response is ambiguous. It is not replayed.
A Pushover credential failure still takes the existing scheduled retry
within the existing ledger caps. That retry sends Pushover alone.

In `both`, and for groups routed to the separate approval origin, the keeper
attempts Pushover first and saves its outcome to the existing Pages ledger
before trying Apple. If the outcome save fails, the confirmed reservation
still covers both attempts. A lost outcome remains unknown in the ledger. In
other `own-first` groups, store and record read errors, identity mismatches,
missing phones, explicit refusals and transport failures all fall back to
Pushover unless at least one phone gets HTTP 201.
An ambiguous Apple response can produce a duplicate. If the keeper stops
during an `own-first` Apple attempt, the next keeper sends Pushover once, after
the normal five-minute spacing. A keeper restart uses the same group ledger and sealed slots. The reservation includes time for the
bounded Apple work and the record retains its existing schema and meaning.
A push that only
Apple accepted has the new source label `ask-web-push`. On that record `sent`
means that Apple returned HTTP 201, and the Pages view says so. In dual delivery
the Pages entry records Pushover and the keeper logs Apple by status code.

The finished page links to open requests. In a browser it keeps the existing
resume behavior. In the Home Screen app, returning to a finished page after
more than five seconds schedules a return to the list three seconds later.
Hiding or leaving the page during that time cancels the return. Browsers
with the Navigation API also cancel as soon as the next navigation starts,
while the new request is still loading. The open list uses the same rule to load
itself again, so a list kept in the phone's memory cannot hide a new request. Open forms, drafts and retry pages stay in place.

### Later installation, after approval

1. Configure a namespaced ESO [Password generator](https://external-secrets.io/latest/api/generator/password/)
   to produce a 64-character random value with repeats allowed. Reference it
   from an ExternalSecret with [`refreshPolicy: CreatedOnce`](https://external-secrets.io/latest/api/externalsecret/#createdonce),
   `target.creationPolicy: Orphan` and `target.immutable: true`. Map the
   generator's `password` output to `seed` in
   `dev-env-system/dev-env-approval-push-keys`. ESO generates it in-cluster
   and keeps the existing value across reconciliation and ExternalSecret
   recreation. No person or agent handles the seed. Deleting the Secret
   loses the seed and a newly created Secret will have different keys.
   Mount `seed` read-only in the keeper container only, at
   `/etc/dev-env-keeper/approval-push/seed`. The keeper accepts text of at
   least 43 characters without control characters.
   HKDF-SHA256 derives separate inputs for X25519 HPKE DeriveKeyPair and
   P-256 scalar rejection sampling, under fixed versioned labels.
   Under [ADR-029](../adrs/029-raise-keys-readers.md), every controller with
   Secret read access in `dev-env-system` can read this Secret. A leak
   permits false notifications under the app's name and reveals the phones'
   push addresses. Approval still requires the existing authenticated
   decision flow. The operator and portal receive only public configuration.
2. Have GitOps precreate `dev-env-system/dev-env-approval-push` with empty
   `data`. Use named `get` and `update` rights for the operator and keeper
   ServiceAccounts. Deny writes from other identities, including all session
   ServiceAccounts. The admission rule must cover the exact namespace and name,
   including on deletion. Allow only the GitOps controller to create or delete.
   Allow operator updates of the slot data with unchanged object metadata.
   Allow keeper updates to remove existing slots without changing the surviving
   entries. Limit the data to three `v1-` slot keys with canonical 16-byte
   base64url IDs, each sealed value at most 8192 characters, and empty
   `binaryData`. Use the Flux pattern of `dev-env-keeper-ask-notifications`
   (`ssa: IfNotPresent` and `prune: disabled`), which keeps runtime-owned `data`. Check that reconciliation, a conflicting writer and an
   unauthorized writer cannot change a registered slot.
3. Allow keeper egress to `web.push.apple.com:443` using Cilium `toFQDNs`
   with an exact `matchName`, as in the keeper's current rule, and the existing
   DNS path. The operator and portal need no new egress. Keep the portal on its
   existing home origin, and retain its existing sign-in application and
   lifetimes.
4. Ship the three images with the feature off. Start the keeper on its existing
   Ask notification settings with `--approval-push-mode=both`, the home portal's
   exact `--approval-push-issuer`, `--approval-push-subject-sha256`, and
   `--approval-push-seed-file=/etc/dev-env-keeper/approval-push/seed`.
   Its startup log gives the base64url X25519 sealing and P-256 VAPID public
   keys and one fingerprint in sealing/VAPID order. Install the sealing public
   key in the operator's GitOps-managed `sealing.pub` file with
   `--approval-push-sealing-key-file`. Use the same issuer and digest flags
   with the existing `--enable-portal-reader` and `--enable-asks` settings.
   Mount `config/approval-app.json` through GitOps in the home portal with
   `enabled: true`, the `vapidPublicKey` from the keeper, and the exact
   `issuer` and `subjectSha256`. The repository is public, so the configuration
   holds the SHA-256 of the owner's random Authentik user ID and never the ID.
   While only `{"enabled":true}` is mounted, the portal logs that digest for each
   person who opens the list. The owner opens it once, and the installer checks
   the time and the person with the owner before using the digest. Finish the
   setup promptly: the portal logs the digest on every open, with no time or
   rate limit, until `vapidPublicKey` is mounted. The operator and portal log the respective
   fingerprint segments. Compare both to the keeper's log before enrolling a
   phone. `{"enabled":true}` enables the list, manifest and icons without push
   enrollment. The config file's absence or `{"enabled":false}` disables the
   app routes and markup.
5. Test one harmless request on an actual iPhone, on the home network. Confirm
   the separate-origin Authentik flow, a tap while the app is closed and a tap
   while a finished receipt is open. Test a tap that needs the sign-in first
   and one that loads slowly: the request must stay in front of the list, since
   iOS may not announce a navigation that a notification starts. Test removal and later delivery. Record
   handset acceptance before asking Tom whether to switch from `both` to
   `own-first`.
6. Roll back by emptying the keeper mode first, which restores the original Ask
   handler's Pushover delivery. Remove or disable the portal config before
   removing the operator's three flags. Remove the egress rule and keeper seed
   mount. Keep or discard the seed and sealed subscriptions only by an explicit
   install ruling. If the seed is lost, the old slots cannot be opened. Clear
   them through approved maintenance, publish the new public keys and have
   each phone turn notifications on again.
