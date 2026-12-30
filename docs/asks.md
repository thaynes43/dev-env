# Asks and approvals

Source only. Lane A stores and serves asks; lane B adds operator expiry and
keeper notifications for
[DESIGN-034](../.agents/sagas/distributed-dev-env/designs/034-agent-asks-and-approvals-board.md)
and
[ADR-010](../.agents/sagas/distributed-dev-env/adrs/010-agent-asks-and-approvals-board.md)
(OpenProject Epic #254). The operator serves asks only with `--enable-asks`
(default off), including its leader-only expiry sweeper. Nothing here is installed, and turning the flag on in a cluster
still needs the Ask CRD and RBAC in haynes-ops. An ask is not an approval until
an authorized portal caller answers it. An expired approval is not an approval.

A grant ask is a third kind ([ADR-021](../.agents/sagas/distributed-dev-env/adrs/021-grants-through-the-asks-board.md)).
It carries a typed grant scope (`uid`, `scopeDigest`, `type`, `target`, `ttl`,
and optional `detail`) and omits `expiresAt` and the approval scope. It does
not expire. An info or approval ask cannot carry a grant object, and a grant
ask cannot carry an approval scope or an expiry. Info and approval behaviour
is otherwise unchanged.

`POST /v1/asks` refuses `type=grant`, and refuses a `requestId` that starts
with `grant-`. That prefix is the broker's. The session route also drops any
labels on the body, including `coordination.dev-env.haynesops.com/ask-origin`,
so a session create does not store that label.

Rollout precondition: no grant Ask from an earlier build exists.
`--enable-grant-asks` has never been set in any cluster, so no flag-on grant
Ask is stored. A stored grant Ask whose scope text is not the text this build
renders is denied, and the request must be made again. The AccessGrant CRD
that stores `status.ask` and `status.askUnreadAt` is installed before the
flag is set. That CRD is not rolled back while a grant with a route exists:
a rollback drops the route, and the broker then creates no Ask.

The broker writes `status.ask` on the grant, the Ask's object name, before it
creates that Ask ([ADR-022](../.agents/sagas/distributed-dev-env/adrs/022-grant-ask-route.md)).
It sets the field once and does not clear it. A separate live read of a new
object must show the route before the Ask is created. If that read does not
show it, no Ask is created and the grant is denied in that reconcile, by the
broker. The message is that the CRD does not store the Ask route. A Warning
Event says the same. There is no wait. A storage failure on the Ask path is
an immediate deny: a wait is a state, and a state needs its own fence. From
a stored route on, that Ask is the only approval. If it is missing, not this
grant's, or unreadable for two minutes, the grant is denied. The two minutes
start at `status.askUnreadAt` and survive a restart. After that instant is
written, a separate live read of a new object must show it. If it does not,
the grant is denied at once, with its own message, that the CRD does not
store the Ask unread time. A create the apiserver refused before commit is
retried only until the grant's original 30-minute deadline. While that
pre-create is outstanding, the broker checks the deadline with a fresh clock
before it branches on the Ask read, and again at the create itself, including
the first attempt. The store checks that same deadline once more, immediately
before it sends the create, after its own count list. It never creates after
the deadline. The outstanding marker is cleared only after that timeout
denial is stored, or a fresh read shows the grant is no longer Pending. A
failed denial leaves the marker, so a later read error does not open a new
unread episode. A read error before the deadline does not open one either.
A create that may have committed is not retried, and a missing Ask denies
the grant. A grant with
no route is still denied at 30 minutes. A grant an attested policy could
match, from one live policy list in that reconcile, is not given a route or
an Ask.

When the broker denies a routed grant for a reason other than that Ask's own
answer, it withdraws its own open Ask after the deny is stored. An empty
stored route still withdraws: cleanup computes the Ask name the same way a
decision does, and the identity and UID checks run before any write. A failed
withdraw is retried later. The first wait is one second and each later
failure doubles it, up to five minutes. A read that fails and is not NotFound
keeps that backoff and leaves the Ask untouched on that pass. A Delete
that conflicts leaves that wait in place, so a repeated conflict does not
start again at one second. The wait is cleared when the Delete succeeds or
returns NotFound. Retention deletes the grant at its time even when the
card could not be read. Every attempt checks the expected Ask UID and the
full grant identity, including the label write after the withdrawal is
stored. That patch tests the Ask UID
and resourceVersion. An answered Ask stays answered. A foreign Ask is left
alone. The card for a session that has ended stays open for Dismiss, and an
Ask event does not enqueue it. A create or update of an Ask that matches a
terminal grant enqueues that grant for this cleanup. A failed lookup of the
owning grant is retried only when that scheduled retry is due. An unrelated
Ask event does not run it. One retry reads the grants once for every held
Ask. At most 32 are held, oldest first. A newer Ask is not added when the
set is full, and the next reconcile of its grant still finds it: that
reconcile loads the Ask from the grant and does not use the held set. The
grant is already terminal, so the enqueue cannot approve it. A pending grant
the requester releases is stored Released first. The Ask is then withdrawn
from that terminal path, with the same backoff as a deny. An answered Ask
on a Pending grant can wait up to the controller's error backoff when its
wake was dropped during an outage. A dropped wake for a terminal grant
waits for that grant's next reconcile.

The store accepts a grant ask and applies the caps below. It records the
requester, the open state and the ask type. It records `ask-origin=broker`
only when the broker caller sets that origin on the same create. A session
caller cannot set it. `POST /v1/asks/{id}/withdraw` refuses `type=grant`.
The broker withdraws a grant Ask when the session releases the grant.

The broker puts the complete access the digest covers into the Ask detail,
with explicit field names (`namespaces:[...]`, `allNamespaces:true`,
`reserved:true`, and the secret, storage, destination and port fields). A
namespace role includes every Secret name. Egress includes every destination
with its ports, protocols and label selectors. When that text does not fit the
detail bound, the broker opens no Ask. The grant keeps the 30-minute denial,
and a Warning Event says the request is too large to show and should be split.

A grant answer requires `approved` and a `username` matching
`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,62}$`. An info or approval answer omits
`username`. Session responses omit `username` along with issuer and subject.

Asks live in the `dev-agents` namespace as
`asks.coordination.dev-env.haynesops.com`. The spec is immutable. The status
answer is set once. v1 does not create an InboxMessage: `delivery` stays empty,
and the requester reads the answer from the ask (GET, list mine, and later the
MCP status tools).

## Routes

Session callers create, list their own, read their own and withdraw their own.
There is no session answer route. The home portal and the optional approval
app caller list, read and answer through the portal Ask routes.
A portal answer carries the actor principal in the body (issuer, subject, and
an optional display name), the same way the portal message route carries the
principal the portal authenticated.

| Method | Path | Caller | Success |
| --- | --- | --- | --- |
| POST | `/v1/asks` | session | 201 created, 200 identical `requestId` |
| GET | `/v1/asks?mine=true` | session | 200, newest first |
| GET | `/v1/asks/{id}` | owning session | 200 |
| POST | `/v1/asks/{id}/withdraw` | owning session, while open, not `type=grant` | 200 |
| GET | `/v1/portal/asks?state=open` or `all` | portal reader | 200 |
| GET | `/v1/portal/asks?state=open` | approval app | 200 |
| GET | `/v1/portal/asks/{id}` | portal reader or approval app, any state | 200 |
| POST | `/v1/portal/asks/{id}/answer` | portal reader or approval app, while open and unexpired | 200 |
| POST | `/v1/portal/approvals/phone-added` | approval app | 200 after durable storage or for a retained ID |

The approval app uses `dev-env-approvals/dev-env-v2-approvals`. The operator
reads the pod directly from the Kubernetes API and checks the token against its
UID and ServiceAccount. An unreadable pod or a pod being deleted is refused.
The account is reserved against other caller classes and grant delegation.
It gets 403 for every route or method outside its four
entries above, including listing asks with `state=all` or no state.

The account is off by default. To enable it, the operator requires
`--enable-portal-approvals`, `--portal-approvals-issuer`, `--enable-asks`
and `--session-namespace=dev-agents`. Asks and the home portal stay in
`dev-agents`. The issuer is an exact HTTPS URL with
no user information, query or fragment. The approval app can only answer
with that exact issuer. While it is configured, the home portal cannot
answer with it. Both checks run before the store.

`state=open` is the effective state: an open ask whose `expiresAt` (or, for an
approval, whose `scope.expiresAt`) has passed is not listed as open. A grant
ask has no `expiresAt` and stays open. Pages use
`limit` (default 20, maximum 100) and an opaque `cursor`. Order is `createdAt`
descending, then `id` descending.

Session responses include `answeredBy.displayName` only (empty becomes
`Portal user`). They omit issuer, subject and `username`. That includes
create, an identical create retry, list mine, get and withdraw. Portal
responses include issuer, subject and display name, and `username` when the
stored answer has one.
Whether an approval is still in force (`approved` and now before
`scope.expiresAt`) is computed by the client. It is not a stored field.

A missing `status.state` reads as open. A list that cannot read one record
skips that record, logs its id, and marks the page incomplete. It does not
fail the page. `Complete` is false when `NextCursor` leads to more, or when
the server skipped an unreadable record. An empty `NextCursor` ends the list.
`?mine=true` keeps a record only when `spec.context` names the
calling session; the requester label is not enough.

## Approval phone notices

The new-phone route is available with the existing operator approval flag pair.
It takes only a 64-character lowercase hex `id` and a UTC RFC 3339
`addedAt`. The time can be up to 10 minutes old or one minute ahead of the
operator's clock. For a valid retry, a retained ID returns 200 without an update.
The home portal and all other callers receive 403. Five new IDs can be stored
in a rolling 24 hours, measured by the operator's storage time. Further new
IDs receive 429 until a slot opens. A missing, malformed or unavailable
ledger returns 503. Agents can read the ledger. Generate each ID from 32
random bytes independent of the phone and reuse it when retrying that notice.

Set keeper `--enable-phone-notices` and
`--phone-notice-removal-url=https://...` to deliver notices. The keeper must
use leader election, the existing Pushover credential files and an HTTPS
Pushover endpoint. It uses `--notice-timezone` (default `America/New_York`)
for the timestamp in the fixed **New approval phone** message. The keeper polls
every five seconds and delivers at any hour with its own retry backoff.
The Ask notification window and budget do not apply. When Pushover confirms
acceptance, the keeper holds the receipt in memory until it can record it.
The keeper keeps delivering new notices during a ledger write outage and
records the pending receipts when updates succeed again. A restart between
acceptance and recording can repeat a push. The keeper retains unsent notices
indefinitely and removes sent entries 40 days after delivery. The ledger holds
up to 4,096 entries. If it fills, new IDs receive 503 and pending entries remain.

The keeper logs an error as soon as a ledger read or update fails, or when
a notice remains unsent five minutes after it was stored. Each error repeats
at most once every ten minutes while the problem persists. The keeper logs
one recovery message when each problem clears.

GitOps must precreate the mutable ConfigMap `dev-env-phone-notices` in the
operator pod's namespace (`dev-env-system` by default) with the single data
key `notices.json` initialized to `{}`. Put the annotation
`kustomize.toolkit.fluxcd.io/ssa: IfNotPresent` on the manifest so Flux creates
the ledger once. A normal Flux apply would reset the runtime data. The
keeper's `--namespace` must point to the same namespace.
[Flux apply policies](https://fluxcd.io/flux/components/kustomize/kustomizations/#controlling-the-apply-behavior-of-resources)

Install a `ValidatingAdmissionPolicy` with `failurePolicy: Fail` and a `Deny`
binding. Match this ConfigMap by namespace and name and allow `UPDATE` and
`DELETE` only from the operator and keeper service accounts.
[Kubernetes admission policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)

Grant the operator and the keeper each `get` and `update` on core
`configmaps` with `resourceNames: ["dev-env-phone-notices"]` in that
namespace. These are the only extra Kubernetes permissions. The operator
appends notices and the keeper leader records receipts and prunes sent
entries. Both updates use the resourceVersion from a named, uncached read.

The operator approval flags and keeper phone notice flag default to off.
With them off, the route is absent and neither process accesses the ConfigMap.
Enable the flags in the same rollout. Start the keeper with
`--enable-phone-notices` first and verify it can read the ledger. Then set
the operator's `--enable-portal-approvals` and `--portal-approvals-issuer`
together. Enabling the operator alone accepts notices with no sender running.

## Time and approval scope

The server truncates its clock to whole seconds once per request and stores
`createdAt`, `expiresAt` and `answeredAt` at that precision. `expiresIn` must
be a whole number of seconds. `scope.expiresAt` must also be a whole second;
a fractional second is a 400, so a value Kubernetes would truncate cannot fail
validation after it is stored.

An approval scope lasts from 1 minute to 24 hours after creation. An approval
ask expires no later than its scope. With no `expiresIn`, an approval ask
expires at `scope.expiresAt`.

## Limits

An identical `requestId` is resolved before validation and the room check, so
a retry needs no slot and is not refused because the clock has moved. A new
create counts, then creates. The bounds are 16 open info and approval asks
per requester, 512 asks per requester, and 4096 asks in the namespace. Grant
asks are counted apart: 3 open grant asks per session and 48 open grant asks
in the namespace. Those opens still sit inside the 512 and 4096 lifetime
bounds, and a grant ask does not take one of the 16 info and approval slots.
Open info and approval asks are counted from the state label, excluding the
grant type; a missing type label still counts toward the 16. Open grant asks
are counted from the state label and the grant type label. When an open count
is already at its bound, the operator reads the matching open-labelled asks
(at most 512) and counts only those whose stored state is open or absent and
whose effective state is still open. It repairs the other labels. An
unconfirmed count is 503. At or above 80 percent of a bound the operator logs
and increments `dev_env_asks_near_limit_total`.

## Ask sweeper

The operator reuses `--enable-asks` for a leader-only sweeper; enabling asks
requires leader election. Every minute it scans at most nine pages of 500
records, without trusting the state label. It applies `EffectiveState` to the
Ask deadline and, for approval, the scope deadline. An absent state is open.
A grant Ask has no sweep deadline. The sweeper repairs its open state label
without changing its status. Info and approval asks still expire. The list
snapshot selects records needing an expiry status or label change for an
authoritative GET.
Expiry and label repair still cover pages already read if the scan fails or
reaches its page bound.
An expired open info or approval Ask becomes `expired` through a status update carrying its
resourceVersion. On conflict it rereads, so an answer that already committed
wins.

After a complete scan, the sweeper checks the requester of each open info or
approval Ask. It can withdraw the Ask if the live Session matches its stored
name and UID, is in task mode, has a final result, and reports that the agent
has exited. Summoned and Cursor tasks qualify. An ordinary private Claude
or Codex task qualifies if the operator would set the retention latch at the
next boot and any running executor already has it. Shared tasks and tasks that
can still boot or restart without the latch keep their own deadlines.
The recorded task finish must follow the Ask's creation. An Ask from the
same second or later keeps its deadline. The sweeper rechecks the Session
before writing and checks whether its pod could be running a continuation.
For a private Claude task with a running pod, the sweeper waits for evidence
that the supervised Remote Control continuation has also exited.
If the exact Session UID is gone, the sweeper waits for two live observations
at least one minute apart. An incomplete scan clears that evidence.
The history keeps the Ask with the recorded closure time and the reason
`requester-ended`. The portal shows “The agent has finished. This request no
longer needs an answer.” A late answer gets HTTP 409. The keeper checks
the selected Ask again before sending a reserved push.
The sweeper reads the Ask back after the write. If the stored Ask lacks the
closure fields, it logs the error and pauses requester closures until the operator restarts.

Label repair uses an optimistic CAS patch. A crash after the status write
leaves a label the next pass can repair. With the flag off, the operator
registers no Ask sweeper. Answer-time expiry checks still apply independently.

## Standalone decision page prototype

Open `/portal/projects/dev-env/environments/internal/asks/<ask-id>` to see one
request. If the portal needs a sign-in, it returns to that exact request after
sign-in and checks current group membership before showing it. A link to the
Asks board with `?ask=<ask-id>` forwards to the page for that request.

Tom decided on 2026-12-30 that one tap approves a request or grant, with the
target, action, duration or expiry, and shell safety details above the buttons.
The buttons appear 0.6 seconds after the page, so the second tap of a double tap
on a link cannot answer the request that just opened.
Questions offer listed options and free text where the requester allows it.
The form binds to the displayed request. The portal reads it again before
sending the answer. A changed request must be read again.

Receipts put the outcome first, use New York date and clock time, and offer
Next request when another one is open. A finished page that becomes visible
again after more than five seconds opens the current list of open requests.
If access ends after a confirmed save, the portal confirms the save without
showing request details.

If sign-in ended, the page links to sign in again and return to this request.
If access was removed, the page gives no recovery link. A refused form,
conflict, or unavailable answer links back to the request, including when
the identity provider is unavailable or a reservation conflicts during a
live sign-in. A reservation conflict says the first answer may have been saved.

After an unclear result, the retry names the answer and checks the earlier
reservation. Reusing a reservation reads the request again without sending
an answer. The page shows a receipt if the same answer is already recorded
for this person. If the request still matches and is open, the first send
may still land. The page offers only a resend of the same answer, bound to
the first attempt. Other fresh records are shown read-only. A send that
loses to an existing answer shows the current record when available.
The operator keeps one final answer per request.

Generate offline board and decision previews with
`go run ./web/portal/preview --asks /path/to/new-preview-directory`. The
`ask-decision-*.html` files use synthetic data and follow the browser's light
or dark appearance. The prototype is tested with fake sign-in. Installation,
the keeper link switch, and acceptance on a phone are separate steps.

## Keeper notifications

The keeper adds `--enable-ask-notifications` (default false). It requires
leader election, the existing Pushover credential files and endpoint flags,
and `--ask-notify-portal-origin`. The optional `--ask-notify-approval-origin`
must be a different origin. Each must be HTTPS, with no credentials, query,
fragment, or path beyond an optional trailing slash. Ask notifications run
independently of login notices.
Ask pushes are live. In Q-255-02 on 2026-11-10, Tom approved the daily window
from 07:00 to midnight America/New_York.
Invalid Ask notification settings log one fixed diagnostic and disable only
Ask notifications; the credential keeper continues minting tokens.

Every 30 seconds, the keeper reads a bounded Ask list from the API server and
rechecks the selected Ask with GET. Only effectively open Asks can notify.
An unreadable Ask does not block pushes for readable records. An incomplete
scan preserves all dedupe entries because it cannot prove any Ask absent.
The title is `An agent needs your answer` and the priority is 0. For a
home portal push, the body is `An agent needs your answer. The link opens on
your home network.` The `Open Asks` link is the portal origin plus
`/portal/projects/dev-env/environments/internal/asks?ask=<id>`. The portal
forwards it to the page for that request. If sign-in is needed, the portal
returns to that page after sign-in and checks the person's current access. If
the callback fails, its retry link returns to the original Ask when it can recover
the validated link from the login cookie and state. Otherwise it opens the Asks
page.

The phone approval link is off by default. With
`--ask-notify-approval-origin=https://<approval-host>`, approval and grant Asks
get the body `An agent needs your answer. Tap to approve or deny.` Their
`Open request` link goes to the phone approval app at the configured origin plus
`/portal/projects/dev-env/environments/internal/asks/<id>`, with no query.
Info Asks keep the home portal push. The keeper chooses the link from the
type returned by the GET of the representative Ask. The Ask ID in the link
is the only request data in either push.

Switch the keeper link last, after the approved public route and phone app
are installed and verified. Add `--ask-notify-approval-origin` alongside
the required `--ask-notify-portal-origin`. To roll back, remove only
`--ask-notify-approval-origin`. Keep the Ask notification ConfigMap in both
directions. Already recorded groups, including mixed groups from before the
switch, keep their dedupe entries and rate timestamps. Earlier pushes keep
their original links. An eligible retry uses the current flag and the fresh
type of the original representative. Asks without a ledger entry use the
grouping and link rules in effect when their next slot is available.

Pending Asks from the same original requester coalesce into one push linking
the oldest pending Ask in the group. With the phone origin set, approvals
and grants share a group and info Asks get their own group. Each poll tries
approval and grant groups first. An info group from the same requester
then waits for the next eligible slot. Without the phone origin, the keeper
groups all types together by requester and uses the oldest Ask as the link.
All IDs in a group are deduplicated with their representative, including
after a failed attempt. If the representative closes before its eligible
retry, its coalesced siblings get no separate push; their durable questions
stay visible on the board. Caps are
one Ask push per requester per five minutes and six Ask pushes per configured
recipient per rolling hour. Reservations, including failed attempts, consume
slots conservatively. The keeper has one configured Pushover recipient; its
Ask ledger applies across credential rotation. Login notices use their own
existing policy.

A reservation allows at most five seconds for the ConfigMap write and the
final Ask read combined. Caps use
the rounded-up latest permitted dispatch time, so slow storage cannot shorten
the intervals. A late write, closed window or expired selected Ask prevents
dispatch after the reservation. Cap intervals include that five-second budget
and whole-second rounding.

The GitOps-precreated ConfigMap `dev-env-keeper-ask-notifications`, in the
keeper's namespace, is selected by `--ask-notify-state-configmap`; it must
differ from the login-notice ConfigMap.
`state.json` holds only Ask/group IDs, SHA-256 requester UID IDs and UTC
Unix-second attempt/retry timestamps, plus a schema version. It retains at
most 4096 Ask IDs and groups, with at most two reservation timestamps per
group. A separate bounded ConfigMap key carries any displaced timestamps
from confirmed no-dispatch attempts for the remainder of their rate window.
Older keepers can still read the state and page keys. Entries for
existing Asks remain deduplicated; an absent Ask's entry can be removed only
after a complete authoritative scan and the one-hour rate window. Size bounds
are 896 KiB for state and 960 KiB for state plus page records. Capacity, ledger/list read,
corruption and CAS failures stop sending; they never reset dedupe to empty.
Keep this ConfigMap across upgrades and flag changes.

The same ConfigMap holds `pages.json`, using DESIGN-031's bounded page schema
(at most 100 records / 256 KiB). Correlation is the representative Ask ID and
source/event kind is `ask-new`; title, body, URL and human identity are absent.
State, rate reservation and the `recorded` page commit in one CAS before the
send. Confirmed Pushover acceptance becomes `sent`; it proves neither phone
delivery nor reading. A transport timeout, 5xx, unconfirmed 2xx or lost outcome
is Unknown (`ambiguous`, or `recorded` when no outcome was saved), and is never
automatically repeated. A late reservation, closed delivery window or a failed
final Ask read can defer dispatch again after at least five minutes while the
selected Ask is still open and the caps and window allow. Missing credentials
at the sender keep the existing one-retry limit. Other 4xx responses are `failed` without an
automatic retry. The existing pages lookup is not extended to this separate
ConfigMap by lane B.

`--ask-notify-window` defaults to empty: all hours within caps. When set,
it names the **allowed delivery window**, for example `09:00-21:00`, with
`--ask-notify-timezone=America/New_York` (the default timezone). Start is
inclusive, end exclusive; overnight windows are supported. Outside the window,
pending Asks wait until its next start, observed on the next 30-second poll.
IANA timezone rules handle DST. A skipped start waits for the first real
minute in the window; either occurrence of a repeated minute is eligible,
with caps still measured in elapsed UTC time. Agents cannot override it.
This source default does not settle Tom's quiet-hours ruling or permit go-live.

## Status codes

Validation failures, including a fractional `scope.expiresAt`, are 400.
`POST /v1/asks` with `type=grant` is 400. Withdraw of an Ask whose type is
`grant` is 400. A session cannot set labels. On this route `ask-origin` is
dropped and is not stored.
The same `requestId` with a different body is 409. Withdraw of an ask that is
not open is 409. An answer when the ask is answered or withdrawn is 409. The
same issuer and subject repeating the identical answer is 200, including when
only the display name differs. A different subject is 409. An answer when the
ask or its approval scope has expired is 410 (`expired`). A count bound is
429 (`limit_exceeded`). An unconfirmed count is 503. Another session's ask is
404.

## Who can answer a grant Ask

A pod-exec Ask shows the pod, namespace, container, pod security details,
reason and requested time for new shells. Approval is bound to the stored pod
UID. Expiry and release stop new connections. A shell opened before the
deadline keeps running until it is closed.

Any portal admin can approve or decline a pod-exec Ask. The broker records
the approver as `authentik/<preferred_username>`. Once grant Asks are enabled,
the portal can answer every grant Ask type routed to it, including kube,
egress, breakglass and pod-exec.

The broker trusts the stored answer. It cannot tell who wrote it. Whoever may update `asks/status` in `dev-agents` can store an answer the broker will apply. Whoever may create an Ask, patch its metadata, or delete an Ask can occupy the grant's Ask name, change the origin label, or remove the Ask the grant already named. By design the operator stores the portal's answer for a signed-in person, and the broker creates the grant Ask. The coordinator checks the live writers of create, metadata patch, delete, and `asks/status` before the flag is set.

## Broker verbs on Asks and TaskClaims

These are the Kubernetes verbs the broker's grant-Ask code uses. This repository does not grant them. ADR-021's build plan also lists `get` on TaskClaims, which this code does not use, and it does not list `patch` on Asks, which the state-label repair uses. Origin is set in the create, not by a patch.

| Verb | Resource | Function |
| --- | --- | --- |
| get | asks | `loadGrantAsk` reads the grant's Ask. `KubeStore.load` reads it again from `KubeStore.Create` and `KubeStore.Withdraw`. |
| list | asks | `KubeStore.countAtMost`, from `KubeStore.checkRoom` during `Create`. `KubeStore.recountMatching` lists when an open count is already at its bound. |
| watch | asks | `Broker.SetupWithManager` watches Asks and wakes grants through `enqueueGrantAsk`. A pending grant is woken for its answer. A terminal grant is woken so its Ask can be withdrawn. A failed owner list is retried only when that retry is due, with one grant list for the held Asks. At most 32 are held, oldest first. A newer Ask is dropped and found again when its grant is next reconciled. A session that has ended is not woken. |
| create | asks | `KubeStore.Create`, called from `ensureGrantAsk`. The origin label is on this create. |
| update | asks/status | `KubeStore.ensureOpen`, from `Create`, and `KubeStore.Withdraw`, from `withdrawBrokerDenial` and `withdrawOpenGrantAsk`. |
| patch | asks | `KubeStore.setStateLabel`, from `syncLabel`, which `Withdraw` and `recountMatching` call. This patches the state label only. A grant withdrawal checks the Ask UID and the full identity on each read, and the patch tests that UID and the resourceVersion. |
| list | taskclaims | `grantAskWorkPackage` lists the session's TaskClaims for the story link. |

## Operator RBAC

Before the flag is turned on in a cluster, the operator ServiceAccount needs
get, list, create and patch on `asks`, and update on `asks/status`, in
`dev-agents`. Patch updates the state label without rewriting the immutable
spec. This repository does not grant that. DESIGN-034 section 4 records the
same rights.

For the separate haynes-ops installation, give the keeper only `get,list` on
`coordination.dev-env.haynesops.com/asks` in `dev-agents` (no watch, patch,
status update or answer rights). Precreate its ConfigMap in the keeper's
namespace and grant `get,update` on that exact ConfigMap name only; no create,
delete or list. It needs neither a new credential nor general inbox rights.
Review its network policy for the API server and Pushover. No haynes-ops,
runtime or RBAC change is included in lane B.
