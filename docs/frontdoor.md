# Dev-env front door

## Meatball

`dev-env-frontdoor` is the MCP server Meatball calls. It serves streamable HTTP
at `POST /mcp` and speaks JSON-RPC. This page is the behaviour. The design is
[DESIGN-060](../.agents/sagas/distributed-dev-env/designs/060-meatball-front-door.md).
This repository does not install the cluster objects below, does not create
a secret, and does not install the standing-authority text.

The process accepts one bearer token. A request without that exact token gets
401 and an empty body, on every path, including `OPTIONS *`, with no
`WWW-Authenticate` header. The token is read from a file on each request and
is never logged. A log line names a fixed HTTP method, the path `/mcp` or
`unknown`, and a fixed JSON-RPC method (`initialize`, `ping`, `tools/list`,
`tools/call`, `resources/list`, `resources/templates/list`, `resources/read`,
or `unknown`). Resource reads log a fixed operation and outcome. Raw paths,
methods, resource URIs and content are omitted.
Tool text is scrubbed of that token and of an OpenProject `opapi-` token
before it is returned.

## Flags

| Flag | Required | What it is |
|---|---|---|
| `--token-file` | yes | The one MCP bearer token. |
| `--tracker-token-file` | yes | The OpenProject credential opwork already uses. A separate file from the bearer. |
| `--operator-token-file` | no | This process's projected ServiceAccount token for the operator. Empty uses `/var/run/secrets/dev-env/token`. |
| `--api-url` | no | Operator API. Empty uses `https://dev-env-operator.dev-env-system.svc.cluster.local:8443`. |
| `--ca-file` | no | PEM CA for that API. |
| `--listen` | no | Listen address. Default `:8080`. |
| `--opwork` | no | opwork executable. Default `opwork`, which the image installs on `PATH`. |
| `--project` | no | OpenProject project. Default `haynes-engineering`. |
| `--authority-file` | no | Standing-authority text for this caller. `standing_authority` re-reads it on every call. Absent, missing or empty returns a fixed sentence. |

The operator token is sent only to the operator, as `Authorization: Bearer`.
The tracker credential is passed to opwork by file path (`OPWORK_TOKEN_FILE`)
and is not an argument. Neither file is logged. The process does not call the
Kubernetes API and does not mint a token. The bearer and operator credential
files must be readable and nonempty before the process listens. The tracker
credential file must be regular, nonempty and at most 64 KiB.
A missing authority file does not prevent startup.

## Tools

[Dot's catalog and runbook](../internal/frontdoor/catalog.md) lists each tool
and resource with its parameters, scope, example and failure boundaries. The
same page is served at `dev-env://catalog/v1`. `tools/list` returns 15
schemas. Each tool description is at most 30 words and they total 222 words.

A tool failure is a result with `isError` true and a plain-text message. An
unknown tool name is a JSON-RPC error.

### Backlog

The backlog tools run `opwork` with a fixed argument list. They do not build a
shell command. Every write sets `OPWORK_WRITE_ORIGIN=meatball` and
`OPWORK_SESSION=meatball`, so the activity comment or the create provenance
carries a line `Origin: meatball`. opwork refuses a write whose session is Tom.

`backlog_groom` takes `id` and `fields` (`description`, `acceptance`,
`constraints`). At least one field. The text is written to a private temp file
and passed as `--description`, `--acceptance` or `--constraints`.
`backlog_order` takes `id` and `priority`. `backlog_close` takes `id` and
`evidence` and first runs `opwork complete` without `--force`. `backlog_create` takes
`epic`, `title` and `scope`, and optional `acceptance`, and sends a source key
so a repeat finds the same item.

Only `backlog_close` has a bounded ownership exception. If opwork's guard
refuses because another session owns the item, the server checks the caller's
coordinator for that exact item through the same operator lookup as
`session_status(item)`. The owner must name that session in opwork's worktree
and branch format. Its task must have exited with a Succeeded or Failed
result. A starting or running task, missing or unknown result, TimedOut
result, another caller's session, a different owner, ambiguous lookup or
operator error writes nothing.

The same session GET must also show phase `Suspended` and exactly one
`TerminalTaskPodReclaim` condition with reason `Reclaimed`. The caller can
close its finished coordinator's item only after the operator has reclaimed
that session's pod, about ten minutes after the task ends and only once
every worker it started has stopped. Before then, `backlog_close` returns
the original refusal and one sentence naming what was not proven; the
caller tries again later. `Grace`, `ChildrenActive`, any other reason or
phase, and missing or duplicate conditions all refuse takeover. A resume
before reclaim settles can restart `Grace`; a settled `Reclaimed` condition
is not reset by resume. If terminal task reclaim is disabled, the
condition never appears and takeover never happens.

Accepted residual: the condition records the moment of reclaim. If someone
else later resumes one of the coordinator's workers by hand, that worker
can write while the item is Accepted. Checking descendants live at close
time would need a new field on the operator's session view, a contract
change for its own story if needed.

The refusal carries an opt-in `complete --guard-json` signal. It contains
the guard reason and the item snapshot, including the lock and opwork's hold
decision. Exit 3 or words in an error message never authorize takeover.
Needs answer, Needs approval and Paused are opwork's explicit hold statuses;
In review itself is not a hold. Missing or malformed proof fails closed.
Older opwork versions without that signal also fail closed.

With every condition proven from this call's fresh reads, the server claims
with `--force`, `--expect-lock` set to the refused item's lock, and a note
naming the caller's own finished coordinator. It then completes with the
original evidence, without force. Both writes are attributed to meatball.
If the item changed, including into a hold, the claim conflicts and writes
nothing. Failed proof or a refused claim returns the original refusal and
exit diagnostic, with one added sentence explaining the unmet condition.

A successful claim is kept even if completion fails. The tool then reports
the completion result and a fresh read of the actual tracker state. A failed
state read is reported as unconfirmed. An uncertain claim also stops and
reads back; it does not complete or undo the claim. Do not retry mutations
automatically. `backlog_groom` has no takeover exception; changing scope or
acceptance is a separate work decision.

The same two commands exist on opwork itself, for a person or a session:

```
opwork groom ID [--description FILE|-] [--acceptance FILE|-] [--constraints FILE|-]
opwork order ID --priority PRIORITY
```

One groom field may be stdin (`-`). Both commands read the item back and print
it. They keep opwork's rules: the write is attributed, it sends `lockVersion`,
create stays search-first, and nothing writes as Tom.

`backlog_show`, `backlog_groom`, `backlog_order`, `backlog_close`, and the
epic on `backlog_create` refuse when that item is not in `--project`. opwork
checks the item when it resolves it, before it prints the item or writes. The
refusal names the project and does not include the item's text. The same check
applies to `opwork show`, `groom`, `order`, `complete`, and the parent epic of
`create`.

`order` reads priority names from the exact path `/api/v3/priorities`. The
tracker client allows that path and no other priorities path.

If groom or order applied a change, or may have, and the tracker then failed,
opwork reports an unconfirmed mutation and keeps the intent. It does not say
the read failed. The retained groom record stores the field text, not the path
of the temp file this server removes when the process exits. `flush` retries
the attribution note with the original text.

opwork rejects a tracker HTTP body larger than 8 MiB before it decodes JSON.
A scan, which `search` uses for a source key or an owner and which create uses
to find a source key and likely duplicates, reads 100 items to a page and keeps
only the rows that match. Its memory is one page plus the matches, however
large the project is. It stops at 500 pages (50,000 items read) or 2000
matching rows, and past a bound it refuses instead of returning a partial
list. These bounds are opwork's own, so they hold for every agent, not only for
this server. On 2026-11-10 the project had 326 items and a 100-item page was
about 1.2 MiB.

### Coordinator sessions

`coordinator_start` takes `item`, exactly one of `repo` or `project`, `model`,
`hours` (1 to 4) and `workers` (1 to 4). `model` is required. There is no
default and there is no effort argument. An optional `title` is role text,
set at create and not changed later. The front door trims its ends, as
agent-run does, and a refusal names the title argument. There is no default title. An `effort` field is refused before
any operator request, and so is a missing or unknown model. The accepted full
ids under the current CallerPolicy are `claude-opus-5-5`,
`claude-fable-5-2` and `gpt-6-astra`. The shared CLI also accepts
`claude-opus-5-6` for trusted human or client callers; the front door remains
bound by CallerPolicy. The Codex id needs `project`.

The call is `agent-run coordinator start`: the same prepare, lookup and
`POST /v1/sessions` body, including the embedded brief, the idempotency key
`coordinator-<item>`, profile `dev`, mode `task`, and `limits.timeout` and
`limits.maxWorkers`. The body has no effort key. The operator writes the
model's preset itself.

`session_status` takes a session `name` or an `item`, not both. `session_stop`
takes a session `name`. The operator allows either only for a session this
caller started. A 401, 403 or 404 comes back as `refused:` and the operator's
message. The text includes the session name, state, the OpenProject item link
when the item is known, and a retained outcome when the session has one.
After a successful read it adds one line, `parent notes waiting: N`, counting
notes from that session that have no reply. The sender name and the sender UID
both have to match the session. If that list cannot be read, the line is
`parent notes waiting: unavailable`. If the bounded scan still has a
continuation, the line is `parent notes waiting: incomplete`. The session read
still returns. None of these lines carries note text.

### Parent notes

`parent_waiting`, `parent_read`, `parent_answer` and `parent_send` are the
only parent-note tools. They call the operator as this process's ServiceAccount.
A session this caller did not start is hidden: the tool returns the operator's
status and does not return the note text, the key or the kind on a refusal.
`parent_waiting` lists notes that have no reply. It takes an optional `limit`
and an optional `continue`, and it returns `continue:` when another page
remains. An empty page that still has a continuation says `notes: none on this
page` and still returns `continue:`. `notes: none` means the list is finished.
A continuation is not bound to the caller or the box; reusing one across boxes
can skip the caller's own records and reveals nothing.
Names, kinds and ages only. An age is the whole seconds, minutes,
hours or days since the note was stored. It has no text and no key. An unknown
argument on these four tools is a fixed sentence that does not repeat the
argument name.
`parent_read` returns the stored text unchanged. `parent_answer` stores one
reply. The same key and text confirm the stored answer; a different second
answer is refused. `parent_send` stores one plain message for a session this
caller started. The text is the text that was stored. These tools do not wait.
The operator routes stay off until `--enable-parent-notes` is set, and this
repository does not set it.

### Waiting on Tom

`waiting_on_tom` asks the operator for this caller's open Asks and asks opwork
for items in `Needs approval` or `Needs answer`. The operator's Asks route
admits a session caller only, so this ServiceAccount has no route. The tool
then returns the tracker half and one sentence: the operator has no route that
lists open Asks for sessions this caller started. When a route exists, the
tool lists open Asks by id, session name, item and question. It does not print
a session UID.

## Annotations

Every tool carries an `annotations` object with `readOnlyHint`,
`destructiveHint`, `idempotentHint` and `openWorldHint`. Those four fields are
`Tool.annotations` (`ToolAnnotations`) in the MCP schema for protocol
2025-03-26 and for 2025-11-25. The names and the nesting are the same in both.
This server follows that shared object and sets every field, so a client does
not fall back to the schema defaults. In both schemas an omitted
`readOnlyHint` means false, an omitted `destructiveHint` means true, an
omitted `idempotentHint` means false, and an omitted `openWorldHint` means
true. An unannotated tool is therefore not read-only, destructive and
open-world.

| Tool | readOnlyHint | destructiveHint | idempotentHint | openWorldHint | Why |
|---|---|---|---|---|---|
| `backlog_find` | true | false | true | false | It only searches the tracker. A repeat writes nothing and deletes nothing. |
| `backlog_show` | true | false | true | false | It only reads one item. A repeat writes nothing and deletes nothing. |
| `backlog_create` | false | false | true | false | It creates an item and keeps it. A repeat with the same epic and title reuses that source key and writes nothing when the text still matches. |
| `backlog_groom` | false | false | false | false | It sets field text. `opwork groom` patches and adds a journal note on every call, so a repeat is not the same state. Nothing is deleted. |
| `backlog_order` | false | false | true | false | It sets priority. `opwork order` writes nothing when that priority already matches. Nothing is deleted. |
| `backlog_close` | false | false | false | false | It closes an item and keeps it. When Accepted is not an allowed transition, `opwork complete` posts another evidence comment on every call. |
| `coordinator_start` | false | false | true | true | It starts an agent that can reach the web. A repeat returns the retained session for `coordinator-<item>` and does not post another create while that record exists. |
| `session_status` | true | false | true | false | It only reads one session this caller started. A repeat writes nothing. |
| `session_stop` | false | true | true | false | It reaps the session. Clean-up then removes the task and keeps only rescued unpushed work. A second reap during that delete changes nothing. |
| `waiting_on_tom` | true | false | true | false | It only lists Asks and held items. A repeat writes nothing and deletes nothing. |
| `standing_authority` | true | false | true | false | It only reads the configured authority file. A repeat writes nothing and reads no other path. |
| `parent_waiting` | true | false | true | false | It only lists notes waiting for this caller. A repeat writes nothing. Names, kinds and ages only. |
| `parent_read` | true | false | true | false | It only reads one note, including its stored text. A repeat writes nothing. |
| `parent_answer` | false | false | true | false | It stores one answer. The same key and text confirm the stored answer. A different answer is refused. Nothing is deleted. |
| `parent_send` | false | false | true | false | It stores one message to a session this caller started. The same key and text confirm it. Nothing is deleted. |

`backlog_create` builds the source key `meatball-<epic>-` plus the first eight
bytes of SHA-256 of the epic, a newline and the title. `opwork create` searches
for that key first. When one item exists and its subject and supplied text
still match, it reuses the item and writes nothing. When the text no longer
matches, it refuses and writes nothing.

`coordinator_start` calls `ExecuteCoordinatorStart`, which looks up the
caller's retained session for `coordinator-<item>` and returns it without
posting another create. This server does not pass a run label. After that
Session record is deleted, a repeat starts a new session. The lookup is not a
cross-replica lock; section 7.2 of the design states that limit. The started
agent uses profile `dev`, which has web egress, so the tool is open-world.

`opwork complete` writes an evidence comment and then accepts when that
transition is allowed. A later call, once the item is Accepted, writes
nothing. When Accepted is not allowed, each call posts another "Ready for
acceptance" comment and tells the caller not to re-run, so `idempotentHint`
is false. A client must not retry it on its own.

## Instructions

`initialize` returns `instructions` beside `protocolVersion`,
`capabilities` and `serverInfo`. It points to tool and resource discovery
in 68 words. The server and the operator enforce the caller's
limits. Call a tool and report the result. Record a refusal and stop that
operation without trying another identity or route.

## Resources

`resources/list` exposes the catalog, versioned operating rules and handoff
lookup guidance on the existing `/mcp` endpoint. `resources/templates/list`
advertises the per-item handoff URI. The server has a fixed, read-only
resource set without subscriptions. Work-item reads use the existing
project-scoped OpenProject credential through a bounded opwork projection.
See [DESIGN-071](../.agents/sagas/distributed-dev-env/designs/071-front-door-discovery-and-handoffs.md)
for the handoff format and authority boundaries.

## Standing authority

`standing_authority` takes no arguments. On every call it re-reads the file
named by `--authority-file` (`Config.AuthorityFile`). The path comes only from
that flag. A call cannot name a path. The file must be a regular file of at
most 4096 bytes and valid UTF-8. A larger file is a tool error and is never
truncated. A control character other than newline (U+000A) and tab (U+0009),
using Go's `unicode.IsControl`, is a tool error. Carriage return is refused.
With no flag, or a missing or empty file, the tool returns exactly: "No
standing authority is installed for this caller. Ask the owner once, and
record the answer on the work item."

The authority text is installed by haynes-ops as a ConfigMap and is Tom's
text, changed only by a PR he approves. This repository installs none.

## Limits

Each tool call or resource read has one deadline of 90 seconds. The operator
client and the opwork process share it, and a client disconnect cancels both.
At most four tool calls or resource reads run at once. Excess calls return
`busy, try again` as a tool error or resource RPC error before contacting any
backend.

## What the cluster needs

haynes-ops installs these. This repository does not.

- **ServiceAccount** `dev-env-system/dev-env-meatball`. A projected token for
  the audience `dev-env-operator`, mounted at `/var/run/secrets/dev-env/token`.
  The process needs no other Kubernetes right.
- **CallerPolicy** `dev-env-system/meatball`, admitting that account. The
  contract is DESIGN-060 section 7.1: mode `task`, profile `dev`, the three
  full model ids, at most 4 hours, at most 4 workers, at most 2 at once. The
  account may `POST` and `GET /v1/sessions`, `GET` and `DELETE` one session
  it started, and `POST` and `GET` parent notes for those sessions. It gets no
  exec, no grants, no workbench profile, no wait on a parent note, and no
  other caller's sessions. The parent-note routes are in the operator and stay
  off until `--enable-parent-notes` is set. This repository does not set that
  flag and does not change the CallerPolicy object: the route list is the
  operator's code. The account needs no new Kubernetes verb. The operator's
  existing inboxmessage get, list and create cover these records.
- **Internal ingress** to the Deployment, path `/mcp`.
- **One Secret** for the MCP bearer, mounted as a file and passed as
  `--token-file`.
- **The tracker credential**, a separate file passed as
  `--tracker-token-file`. It is the OpenProject token, not the bearer.
- **Standing authority**, optional. A ConfigMap of Tom's text, mounted as a
  file and passed as `--authority-file`. Changed only by a PR Tom approves.
  This repository does not install it. With no file the tool returns the
  fixed sentence above.

The image is `ghcr.io/thaynes43/dev-env-frontdoor`. `publish.yml` tags it
`sha-<short>` from main and signs that digest. A pull request builds the image
and does not push it.

## Claude Duet's operator contract

The operator reads `dev-env-system/claude-duet` for the account
`dev-env-system/dev-env-claude-duet`. The schema reserves that object name
for that account. Its task sessions use profile `duet` and the ordinary
session ServiceAccount. The policy can allow `claude-opus-5-6` with
`xhigh` effort, and `gpt-6.3-astra` and `gpt-6.2-sol` with `max` effort.
It permits up to 3 hours, 2 direct workers per coordinator and 2 unfinished
sessions. Codex task starts require managed Codex tasks to be enabled and an
accepted project snapshot.

The policy requires `startWindow` with `timezone: America/New_York` and
`from` and `to` in `HH:MM` format. Starts include the opening minute and
exclude the closing minute. The operator uses Eastern daylight saving time
and reports the next opening on refusal. An earlier closing time crosses
midnight. The two times must differ. Start hours apply to coordinators.

`weeklyAllowanceCutoffPercent` is required, from 1 to 95. The operator reads
the requested provider's weekly window from `dev-env-session-allowances`
for every coordinator start and every worker start or resume. The requested
provider can differ from the coordinator's. Confined sessions cannot update
the reading. Use at or above the cutoff refuses admission. After its reported
reset, a reading counts as zero while it is fresh. A missing reading or one
older than 24 hours also refuses admission.

Duet can list and create sessions, read its own sessions, and suspend them
with `POST /v1/sessions/{name}/suspend`. Suspend returns 202 when requested
and 200 when already suspended. The operator marks the coordinator first.
The controller suspends its unfinished workers and retries partial failures.
The coordinator's `ConfinedWorkersStopped` condition shows progress and
retry status. The controller attempts rescue for each running pod and keeps
each HOME volume. A confined executor's rescue has up to two minutes.
A failed or timed-out rescue is reported before the operator removes the
pod. An authorized resume of a coordinator brings back only the coordinator.
Missing and foreign sessions get the same refusal. Delete, resume and raise
are outside Duet's route list. Suspend of an owned session still works
after policy removal.

The operator measures each limit from the Kubernetes Session creation time.
Queue time and suspend time spend that budget. A worker's timeout is capped
by its coordinator's remaining time. A coordinator with less than ten
minutes left cannot start a worker. The operator suspends expired confined
sessions after a ten-minute grace period, even without a heartbeat. A
replacement pod gets only the time left on the original Session.
A running executor occupies its slot by owner UID even after its Session
record is gone. Kubernetes must show that it has stopped before the slot
is free. A rescue-only hold pod occupies no executor slot.

`maxStartsPerDay` is required, from 1 to 24, for coordinators.
`maxWorkerStartsPerDay` is required for Duet alone, from 1 to 12, across
all its coordinators and providers. The proposed limits are 6 and 12.
The two counts use the same ledger and separate 24-hour budgets.
A charge survives suspension, reap, record cleanup and failed creates.
The ledger retains its highest recorded clock, so a clock rollback cannot
free a start.

Each create attempt that reaches the Session write has its own charge. A repeat
with the same key and request returns an unfinished session without another
charge. A repeat that attempts a new create takes a new charge, including
after a suspension, record removal or unconfirmed create. An unconfirmed
write reserves a concurrency slot. After 15 minutes, a live Session list
read after the ledger can release the slot if it finds no matching write.
The start remains charged. Resumes take a concurrency slot without a daily
charge. The ledger's resource version serializes these reservations across
API replicas.

**Repair a ledger clock that jumped forward.** Stop Duet admission using the
rollback sequence in DESIGN-081 and let in-flight writes drain. Save the
`dev-env-duet-starts` ConfigMap and fix the clock on every operator replica.
Use trusted API audit timestamps to correct any future charge or hold timestamps
and restore any verified charges that were pruned early. Set `clock` to the
correct UTC time at repair. Every retained charge or hold timestamp must be at
or before it. Apply the repair with the ConfigMap's current resource version.
Keep admission off for a full 24 hours after the last possible admission if
the audit cannot establish all charges that still count. Verify the repaired
ledger before re-enabling admission. Keep the original copy for the incident
record.

Every error on an authenticated Duet create has a reason in `error.reason`.

| Reason | Result |
| --- | --- |
| `start_not_charged` | The operator made no session and used no start. |
| `start_charged` | The operator made no session and used one start. |
| `start_unknown` | A Session write or the charge is unconfirmed, or an idempotency key is already bound. Check `session_list` before releasing the item. |

If Kubernetes loses the ledger write acknowledgement, the operator reads
back the attempt. An unresolved charge gets `start_unknown` and a message
saying the operator made no Session write. The claim stays in place while
the front door treats the result as unknown.

GitOps creates this ConfigMap once in `dev-env-system` and preserves its
data through subsequent reconciles. Keep the object writable and preserve it
through operator upgrades. A missing, unreadable, malformed or full ledger
refuses a start.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: dev-env-duet-starts
  namespace: dev-env-system
data:
  claude-duet: '{"schema":"dev-env.duet-starts.v1","clock":"1970-01-01T00:00:00Z","charges":[],"resumes":[]}'
```

Bind this namespaced Role rule in `dev-env-system` to the operator's service
account.

```yaml
- apiGroups: [""]
  resources: ["configmaps"]
  resourceNames: ["dev-env-duet-starts"]
  verbs: ["get", "update"]
```

Duet's parent-note inbox is scoped to its account and current policy UID.
It can send to sessions it started. A coordinator can answer a Duet
message with `agent-run parent answer <name> --key <key>`. Duet can read
the answer in `GET /v1/parent-notes?box=inbox` or by its note name.
`inReplyTo` identifies the original message by name and UID.

This contract is part of [DESIGN-081](../.agents/sagas/distributed-dev-env/designs/081-claude-duet-remote-mcp.md).

### Duet's session fence

The operator writes `spec.confined: true` on new Duet sessions and their
workers. The request cannot supply the field, and a stored true mark cannot
be removed. A confined session can read its own state and report its own
heartbeat and outcome. It can read, message, log, suspend and resume its
direct children. A child is bound to the original parent's Session UID.
A missing or foreign target gets the same refusal. The session list contains
only direct children. Parent notes reach the recorded parent and its direct
children. A worker can receive inbox messages from its parent and uses
parent notes to send back.

Only a confined coordinator can start workers. Workers use the coordinator's
repository and run as tasks on `duet`. The operator checks the live policy,
model spend budget and worker cap. The ledger reserves slots across operator
replicas. A heartbeat cannot release a slot. The operator checks whether
the executor pod is gone or every container in a terminal pod has stopped.
A running Session that can still get a pod continues to hold a slot.
Removing the Duet CallerPolicy stops new creates and bounded resumes.
Running sessions can still report heartbeats and outcomes. Authorized
session callers can still read and suspend them. Duet's front-door token
loses access while the policy is absent.

The `duet` profile requires `kubernetesAccess: none`. Agent pods
keep the projected operator token. Confined hold pods have no token.
Both omit the Kubernetes API
ServiceAccount projection, and agentd skips kubeconfig refresh. Confined
pods omit profile-wide environment imports and grant storage. Both
`opwork` and `opwork-mcp` exit immediately with one line. Configure the
profile and network policy without OpenProject credentials or reach.

Each confined session's name is generated from its create attempt. Before
creating the Session, the operator asks the dedicated shelf to reserve its
rescue path. The shelf creates a private directory under its own UID. An
existing path or unavailable shelf refuses the create. Agent and hold pods
mount only that directory from the shelf, under a small private `~/.shared`
emptyDir. The shelf and the pods must run under the same UID. The kubelet's
nested mount and the actual claim's write permissions need a live check
before use.

Rescue and history export check the dedicated mount. A failed rescue keeps
HOME. The ordinary shelf verifies, archives and prunes through the same
rescue paths. Session pods never serve as shelf executors. Logs are local
to the pod. After it goes, `agent-run log` reports that the log was local
to the pod.

Confined Claude starts require the configured model gate, an enabled Duet
switch and available daily and weekly model spend. A refusal leaves the
start uncharged. Agent pods hold only the projected operator token for
model calls. The [model gate](duet-model-gate.md) adds the Console key
outside those pods. The `duet` profile must omit `codex-access` and `gh-token`.
Confined sessions clone public repositories over anonymous HTTPS and use
the operator to publish.

Confined inbox and parent note lists skip messages outside the caller's
scope. They return their own continuation for the same session and list.
The operator derives the cursor key from its existing TLS key. Start the
list again if the cursor expires or the TLS key rotates.

Shelf commands treat files inside a confined rescue directory as untrusted.
Listing and pruning bound the work per directory so a bad rescue cannot hide
another one. Trusted readers take only bounded regular files with one link.
Restore stages the checked bytes in private storage before handing them to
Git. Archive and clean-up verify names and digests within the saved Session's
directory. A confined rescue report cannot name someone else's rescue. Its
own HOME still requires the operator's normal UID, owner and lifecycle
checks before removal.

## Claude Duet

Run a separate process with `--caller=claude-duet`. The default caller remains
`meatball`. The two callers use different operator accounts, tracker identities
and authentication modes. Duet uses the `haynes-engineering` tracker project
and the operator's `duet` session profile.

| Required Duet flag | Value |
|---|---|
| `--enabled-file` | Path to the switch. The exact text `true` enables it. One trailing newline is allowed. |
| `--oauth-resource-url` | Exact public HTTPS MCP URL ending in `/mcp`. |
| `--oauth-issuer` | Exact HTTPS issuer from the access token. Preserve its trailing slash if present. |
| `--oauth-client-id` | Registered OAuth client ID. |
| `--oauth-scope` | `dev-env-duet`. |
| `--duet-models` | Comma-separated full model IDs for coordinator starts. The default is `claude-opus-5-6,claude-sonnet-5-6`. |
| `--oauth-jwks-file` | Local JWKS with public signing keys and unique key IDs. |
| `--oauth-subject-sha256` | SHA-256 of the allowed subject, as 64 hexadecimal characters. |
| `--oauth-client-ranges` | Comma-separated client CIDRs. |
| `--tracker-token-file` | Claude Duet's OpenProject credential. |

URLs use HTTPS and must be free of queries, fragments and embedded credentials.
Use the configured resource URL exactly when adding the connector. Duet refuses
`--token-file` and `--authority-file`. The default caller refuses OAuth flags
and `--enabled-file`.

The switch is read first on every request. Off, missing, unreadable or any
other file content gives 503 on every path. When enabled, public discovery at
`GET /.well-known/oauth-protected-resource/mcp` returns the resource, issuer,
supported scopes and header bearer method. The server serves MCP over POST at
`/mcp`. It is stateless and replies with 405 to authenticated GET requests.
It accepts a single `Cf-Connecting-Ip` within the configured ranges and, when
present, a single `Origin` equal to the resource origin. Other paths give 404.

Send the access token in the Authorization header. A missing or invalid token
gets the same empty 401 response body. The challenge supplies the metadata URL
and the scopes `openid dev-env-duet offline_access`. An invalid presented
token adds `invalid_token`. The server caps a token at 8 KiB and verifies RS256
with the matching key from the local file, which it re-reads for validation.
It checks the exact issuer, resource audience, client in `azp`, scope and
subject SHA-256. It requires `iat` and `exp`, applies 30 seconds of clock
leeway, caps the declared lifetime at ten minutes and refuses `act`.
A refreshed token that loses the resource audience gives 401. The issuer owns
authorization code, PKCE and refresh handling.

| Tool | Scope |
|---|---|
| `backlog_find`, `backlog_show` | Search the project or read an item with a bounded view of its comments. |
| `backlog_comment`, `backlog_create` | Comment on an item or create a story under an epic after searching for it. |
| `backlog_groom`, `backlog_order`, `backlog_status` | Update an editable item's scope, acceptance, constraints, priority or working status. |
| `coordinator_start` | Claim an editable item and start a coordinator. |
| `session_list`, `session_status`, `session_stop` | List, inspect or request suspend for sessions Duet started. |
| `parent_send`, `parent_waiting`, `parent_read`, `parent_answer` | Exchange notes with sessions Duet started. Match replies by the original note name and UID. |
| `waiting_on_tom` | Read items that need Tom's approval or answer and any open Asks the operator can show. |

Duet serves tools only. It refuses all unlisted tool names before calling a
backend. Tracker writes use the `claude-duet` origin and session label. Story
source keys start with `claude-duet-`.

`backlog_show` includes the item's lock and the full scope, acceptance and
constraints. The comment view shows up to ten comments. It quotes each
comment as a JSON string and omits text that exceeds the per-comment limit.
If the output cap would cut a board field, the call fails and names the field.
Use the observed lock as `lock` in `backlog_groom`. If the item changed, read
it again before grooming. Groom replaces the whole field. It refuses text
containing `[redacted]` or `[truncated]` to avoid saving display placeholders.
Titles, fields, comments and notes can mention Meatball. Board comments reject
`opwork:` in any letter case and `Structured checkpoint` at the start after
whitespace. The check-in reader ignores comments from the Duet envelope.

Editable items are open, free of holds, and either unowned or owned by Duet or
a session it started. `backlog_status` allows `Ungroomed`, `In progress` and
`In review`, subject to the tracker's current status and workflow. Board edits
carry the lock from the ownership and hold check. Groom also requires that
lock to match the one supplied by the caller. A race returns a conflict.

`coordinator_start` refuses an item with a live coordinator. It reads the
item and claims it as Claude Duet with the observed lock. The confirmed
claim is required before the session create. After a confirmed refusal, the
server restores the previous owner and status with the lock returned by
the claim. If the item changed, it leaves the newer board state in place.
The reply reports whether a start was charged when the operator says so.
When the outcome is unknown, the claim stays with Duet. Check
`session_list` before trying again. A retry can use another daily start.
Setting `Ungroomed` with `backlog_status` releases a claim held by Duet or
one of its coordinators. An item with a live Duet coordinator keeps its
claim.

Duet can request a model advertised in `coordinator_start`. It offers
Claude Opus and Claude Sonnet by default. The front door accepts 1 to 3
hours and 1 to 2 workers. The operator applies the model preset, including
high effort for Sonnet. It also applies the start window, daily start cap,
daily and weekly model spend caps, time limits and worker limits. Its structured
refusal message is returned to Duet. The coordinator's
brief carries the subject, full scope, acceptance, constraints and
repositories as JSON inside a marked data block. If a field would exceed the
operator's 64 KiB prompt limit, the call names it and refuses before claiming
the item. The parent
maintains the tracker. The coordinator reports through parent notes and
delivers through `agent-run publish`, which is separate work.

`parent_waiting` has two lists. Unanswered notes use `continue`. Replies to
Duet's messages use `reply_continue` and are checked against the original
caller note's name, UID and recipient. `parent_read` includes the same
correlation with the reply text, which is displayed as a JSON string. The
waiting lists display metadata only.

`session_stop` requests suspend and returns `stopping` after the operator
acknowledges the request. It records one tracker comment and reports the
suspend and comment outcomes separately. Check `session_status` for
`Suspended` and the reported rescue result. After policy removal, the operator
can still acknowledge a stop for Duet's own sessions. The front door reports
that it could not read the session state back.

The process admits four simultaneous tool calls for up to 90 seconds each.
The rolling limit is 60 write calls per hour, for the board, start and
messaging tools. A stop is never refused for the limit; past it, only the stop's
tracker comment is skipped, and the answer says so. Argument validation comes before the limit check.
A refusal includes the earliest retry time. A process restart resets this limit.

Each Duet HTTP request has one JSON audit line. It records its audit ID, caller, time,
outcome, duration, fixed tool name, item or verified session, and a validated
Cloudflare ray when available. Verified subject and token IDs are hashed.
Token, argument and result text stay out of the audit line. Operator transport
errors, unrecognized answers and authentication failures have one public
message. Tracker diagnostics stay on the server. `waiting_on_tom` reports a
failed backend as an incomplete result. Server diagnostics use the request's
audit ID and redact credentials. Tool output redacts known credential shapes
including bearer headers, JWTs and private keys. Redaction is a safety net.
It cannot guarantee a secret pasted into a board item or note stays private.

OAuth and transport details follow the
[MCP 2025-11-25 authorization specification](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization)
and the [Streamable HTTP transport](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports).
