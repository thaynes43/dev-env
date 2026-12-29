# Agent-only Codex 0.177.3 qualification (OP1088)

This source change pins the agent image to Codex CLI 0.177.3 and admits the
explicit model ID `gpt-6.3-astra`. The platform host config continues to set
`gpt-6-astra` with `max` effort. The privileged coordinator model gate has a
separate work order. The login helper and its CI assertion stay at 0.160.1.
Build, installation and runtime acceptance are separate milestones.

## Exact source and catalogue

The annotated `rust-v0.177.3` tag peels to
`58a34cdec07973026e933ce8ee6d436df11d22b9`. The SHA-256 manifest covers 51 files
whose bytes were compared between the tag archive and the immutable commit
archive. The embedded experimental export archive SHA-256 is
`e1bcb9e0dcd6034d2f05b342c34033b10728124f2d1b0d9ef029c668fcc148b0`.
[Upstream release](https://github.com/openai/codex/releases/tag/rust-v0.177.3) ·
[Source audit manifest](codex-cli-source-audit.json)

0.169.1's bundled catalogue starts with `gpt-6.2-sol`. 0.177.3 moves
`gpt-6.3-astra` first and lists low, medium, high, xhigh, max, ultra and
persistent for it. Dev-env keeps the existing generic effort set of empty,
low, medium, high, xhigh, max and ultra. Empty leaves that explicitly named
model's native effort default in effect. Platform host config and the
mounted base config provide explicit model and effort values. Managed and
clean launches also pass the selected model. An agentd regression starts with
a retained user `config.toml` naming `gpt-6.3-astra` with `low` effort and
verifies the composed host config sets `gpt-6-astra` and `max`. The protocol,
client and API tests cover explicit admission, with refusals for aliases,
near-misses, wrong case and unsupported efforts.
[Pinned catalogue](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/models-manager/models.json) ·
[Native model selection](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/models-manager/src/manager.rs#L1218)

## Access-only authentication and refresh

The source comparison uses 0.169.1 as the baseline. The offline auth writer
test exercises file layout with a synthetic API key through app-server stdio.
The agent image job also runs `TestPinnedCodexCatalogueRefreshDoesNotRotateProjectedAuth`
with the real 0.177.3 binary. It installs a synthetic keeper projection through
agentd and runs `codex debug models` while the access token is valid but within
the five-minute refresh window. The loopback token endpoint requires the empty
proactive refresh grant, checks for credential-bearing headers and responds
with `invalid_grant`. The test requires the subsequent catalogue fetch to use
the original access token and checks that the projected `auth.json` is
byte-identical after exit.

The catalogue test exercises the native fetch and refresh path. The separate
`auth_requires_resolution()` check that can make an initialized catalogue
resolve auth is source-qualified. Live ChatGPT authentication, the authority's
response to an empty grant and a running daemon's adoption of a keeper
generation are open runtime checks.

| Claim | Source evidence |
| --- | --- |
| Old-format access-only login loads | The file and token structures are byte-identical to 0.169.1. Dev-env's projection omits OAuth provenance and login-owner metadata and writes an empty refresh string. Upstream defaults the optional metadata and reads the ordinary ChatGPT access token. [Auth storage](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/storage.rs#L53) · [Token data](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/token_data.rs#L11) · [Platform projection](../internal/codexauth/access.go) |
| The projected file cannot rotate the keeper token family through refresh | A native refresh attempt can still occur. It sends the public client ID, grant type, refresh reason and the empty refresh string. The audited request carries neither access token nor account ID nor bearer authorization. The empty string gives the authority no keeper refresh token to rotate or revoke. An error returns before persistence. The guarded reload, five-minute proactive window, bounded unauthorized recovery and per-snapshot permanent error are still present. The 0.177.3 model-catalogue path can ask for auth resolution when the cached login needs proactive refresh. It uses the same grant and failure path. [OAuth form](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/oauth/client.rs#L97) · [Default auth client](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/default_client.rs) · [Auth manager](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L3585) · [Catalogue auth resolution](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/model-provider/src/models_endpoint.rs#L387) |
| Keeper rotation still uses its own transport | The keeper refreshes through its fenced Go HTTP transport. It checks the separate exact 0.160.1 login helper for login ceremonies. Upgrading that helper would require qualification of the full-login token schema and keeper adoption. [Keeper transport](../internal/keeper/codex_transport.go) · [Helper check](../internal/keeper/codex_helper.go) · [OP921 helper prerequisite](codex-169-upgrade-audit.md#prerequisite-for-upgrading-the-codex-login-helper) |
| Legacy metadata cannot supply a stronger account grant | Account-grant eligibility still requires populated issuer, client and login owner, a nonempty refresh token and matching account credentials. Ordinary access and remote-control auth retain the existing ChatGPT path and account binding. [Account-grant eligibility](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/login/src/auth/manager.rs#L2932) · [Remote-control auth](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server-transport/src/transport/remote_control/auth.rs) |

## Native protocol and retained readers

All 16 consumed experimental exports were regenerated with a user-local
`@openai/codex@0.177.3` install under `~/.local`, using an empty scratch HOME,
and compared byte for byte with the digest-checked standalone release.
Image smoke repeats the comparison with its installed standalone CLI.
[Discovery export provenance](../internal/codexrc/testdata/schema/codex-cli-0.177.3/provenance.json)

| Contract | Source and test boundary |
| --- | --- |
| Project discovery | `ProjectListResponse` removes the previously required `position`. The decoder selects the exact wire shape by version. 0.160.1 and 0.169.1 still require `position`, and 0.177.3 refuses it. Tests check both retained versions, the new shape, cross-version refusal, and unknown versions. `RemoteControlStatusReadResponse` is byte-identical. Live inventory and pairing are read-only qualifications. |
| Thread list, turns, items and title | `ThreadListParams` adds `includedThreadIds`. `ThreadListResponse` adds thread and turn fields and updates nested item definitions. `ThreadTurnsListParams` describes optional summary metadata. `ThreadTurnsListResponse` uses `ThreadTurnsListTurn` with optional metadata and retains `id` and `status`. `ThreadItemsListResponse` changes nested moderation and image definitions and keeps the `ThreadItemEntry` wrapper and agent-message text. `ThreadItemsListParams` and both `ThreadSetName` exports are byte-identical. Schema tests and synthetic RPC tests cover the consumed fields. Real-daemon reconnect uses `thread/read` and `thread/resume`. Title write/readback and list/turns/items against an enrolled daemon remain source and synthetic evidence. |
| One-use start | `ThreadStartParams` adds the optional Daybreak propagation and search selections and tool output schemas. `TurnStartParams` clarifies optional context and environment behavior. `ThreadStartResponse` and `TurnStartResponse` update nested turn/item definitions. The local observer consumes the same thread, turn, model, directory and environment fields. The platform checks a sole local environment where needed. The real loopback test exercises `thread/start` and `turn/start` on the owned native control path. One-use authorization and unconfirmed-result handling are tested with synthetic RPC. |
| Folder trust and wrapper policy | Both `config/value/write` exports are byte-identical. User-layer versions still use `sha256:` plus 64 lowercase hex digits, and the service checks the expected version before applying edits. Synthetic tests exercise conflict refusal and write/readback. Upstream describes a changed default approval reviewer for eligible OpenAI sessions. Dev-env's explicit approval policy and image smoke continue to cover the mounted policy and wrapper flags. [Config fingerprint](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/config/src/fingerprint.rs) · [Version-checked writes](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server/src/config_manager_service.rs#L317) |
| Retained history and allowance | The portal rollout reader and remote allowance helper accept only 0.160.1, 0.169.1 and 0.177.3. Tests include adjacent version refusals. The consumed `session_meta` identity fields, turn context and cumulative token events still exist. The audited `account/read` flag and quota fields retain their shape, including nullable `ordinaryUsageAllowed`. The allowance RPC uses `refreshToken=false`. Live quota capture and full retained history are separate runtime checks. |
| Remote control and stop | DisabledEphemeral and the managed Unix listener still support local operation with enrollment suppressed. The explicit remote start/pair contract, account binding and status were read at source. The stop subcommand still returns `stopped` with backend `pid` and no PID or app-server version after a graceful managed stop. `notRunning` supplies no stop proof. The isolated package fixture verifies the real stop acknowledgment and fresh absence. Platform stop also requires its already bound process and explicit lifecycle checks. Live relay, enrollment, TUI pairing and production stop remain open runtime checks. [Remote-control command](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/cli/src/remote_control_cmd.rs#L123) · [Native stop](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server-daemon/src/lib.rs#L700) |

`thread/start.daybreakProgramPropagationEnrolled` controls whether the new
root thread is eligible to pass its saved, account-bound Daybreak preference
to native helpers. Omitted, null and true defer to the configured enrollment
rule. The upstream `daybreak_program_propagation` feature defaults to disabled.
False opts out unless managed policy requires the feature. Enrollment alone
grants no access. Dev-env's thread-start requests omit the field.
[Thread-start field](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server-protocol/src/protocol/v2/thread.rs#L142-L152) ·
[Feature default](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/features/src/lib.rs#L1795-L1800) ·
[Upstream enrollment cases](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server/tests/suite/v2/thread_start.rs#L108-L156)

The hostexecutor reconnect test checks that the helper passes
`CODEX_INTERNAL_APP_SERVER_REMOTE_CONTROL_DISABLED=1` and exercises the
native Unix listener on a fresh HOME. The pinned transport source defines
and consumes the variable. A real-binary launch with an account-bound
retained enrollment still needs a fixture with that enrollment in native
state. The retained-package test disables the saved setting before daemon
argument construction.
[Suppression marker](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server-transport/src/transport/remote_control/mod.rs#L90-L100) ·
[Native startup mode selection](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/cli/src/main.rs#L1381-L1392)

## Retained package replacement

The current CLI, peer RPC and selected package still require the exact managed
version. Receipts and local packages gain exactly one additional retained
version, 0.169.1, alongside 0.160.1. Before replacing an eligible predecessor,
agentd requires positive absence and, on the persistent host path, a missing or
valid Stopped receipt. Interrupted receipts, mismatched bindings, active or
unknown processes and unknown versions still refuse. Agentd leaves the prior
receipt bytes in place until the normal durable start sequence.

Native `app-server daemon update --from-cli --yes` stages the complete local
package, holds the native locks, rechecks selection and replaces the current
symlink by rename. With no backend it starts none. 0.177.3 adds a managed
`features.daemon_updates` gate, which allows updates when unspecified. A policy
refusal remains a refusal. Native also adds repair behavior for missing
selections. Agentd retains the earlier fail-closed boundary for broken
`current` links and for a missing selection alongside prior-launch artifacts.
Remote mode still removes verified stale PID files before native start.
The package and process checks repeat before launch. [Native replacement](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server-daemon/src/prepare_install.rs) ·
[Managed update policy](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server-daemon/src/update_policy.rs)

The isolated native test runs real replacement from each synthetic Stopped
predecessor layout, verifies the original receipt during update, preserves
a history sentinel, checks the exact replacement and then validates local
stop. Unknown receipt and package versions each refuse before mutation.
The test suppresses remote enrollment by substituting native daemon start
with the remote preference disabled during argument construction. Mount
preflight and keeper projection use test seams. The image job removes each
retained receipt and package admission case in turn, observes its failure
and restores the source bytes.

## Effective model evidence

The launch receipt and the rollout's `turn_context.model` report the selection
made by the client. A response's `openai-model` HTTP or WebSocket metadata can
produce `ResponseEvent::ServerModel`. Core emits a match or mismatch trace.
Mismatch can also emit a reroute event carrying the requested and reported
slugs. The log DB can attach thread identity from trace scope. Managed stderr
is bounded and asynchronous. [Selected model serialization](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/core/src/session/turn_context.rs#L1049) ·
[HTTP header](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/codex-api/src/sse/responses.rs#L48) ·
[WebSocket header](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/codex-api/src/endpoint/responses_websocket.rs#L909) ·
[Match and mismatch traces](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/core/src/session/mod.rs#L5177) ·
[Thread attribution](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/state/src/log_db.rs#L425)

The loopback reconnect test supplies a synthetic `openai-model` header and
requires a matching line in managed stderr tied to the exact completed thread
and turn. It qualifies the positive HTTP trace and local correlation with a
targeted Rust log filter. WebSocket metadata, mismatch and the SQLite log path
were read at source. Real provider entitlement, live log availability and the
served model remain open. The pilot should correlate bounded metadata with
the original thread and turn. Without an attributable provider value, record
`UNKNOWN`.

## CODEX_HOME qualification

The 0.177.3 standalone snapshot used an empty HOME, version and schema
commands, one loopback `exec --json` turn and the offline file-auth writer.
The names-only check observed the same classes as the
[0.169.1 qualification](codex-169-upgrade-audit.md#observed-top-level-names),
plus the first three files below.

| Observed name | Archive classification |
| --- | --- |
| `turn_metadata_1.sqlite` | Derived native turn cache, excluded |
| `turn_metadata_1.sqlite-shm` | Cache sidecar, excluded |
| `turn_metadata_1.sqlite-wal` | Cache sidecar, excluded |
| `turn_metadata_1.sqlite-journal` | Cache rollback journal, excluded. Added 2026-12-29 (OP622), see below |

The cache stages and indexes facts taken from committed thread items against
their rollout positions. It may contain derived steering or search metadata.
The existing archive rule excludes caches, and its plan lists these exact
names. The authoritative rollout and thread-item store remain history. Native
may mark cached metadata unavailable when this database is absent. The cache
stays on the retained HOME through package replacement. The layout and archive
fixtures cover the exclusion and unknown names keep refusing export.
[Cache writer](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server/src/turn_metadata/worker.rs) ·
[Cache reader](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/app-server/src/turn_metadata/reader.rs)

The rollback journal is a short-lived state of the same cache. SQLite writes a
new database's header under a rollback journal before it switches to WAL. The
cache writer is a background task, so a Codex process can end in between. That
leaves the database with `-journal` and without `-shm` and `-wal`, as image CI
saw on 2026-12-17. The journal holds only earlier pages of the cache, so it is
excluded with it. The history databases match `<name>_*.sqlite*`, so a journal
of theirs is exported with its database, which needs it for the rollback.
[Database creation](https://github.com/openai/codex/blob/58a34cdec07973026e933ce8ee6d436df11d22b9/codex-rs/state/src/sqlite/connection.rs) ·
[Rollback journal](https://www.sqlite.org/tempfiles.html#rollback_journals)

## Qualification and delivery evidence

- **Source-qualified.** The manifest pins the reviewed catalogue, auth,
  daemon, protocol, transport and layout source. The docs above identify
  contracts exercised only by source review or synthetic RPC.
- **Tested offline.** The npm and standalone exports matched. Local Go tests
  cover exact model and version admission, strict project decoding, config
  defaults and lifecycle refusals. The digest-checked standalone passed local
  reconnect, provider trace, both retained replacements, local stop proof
  and names-only layout. The follow-up adds a real-binary loopback catalogue
  refresh regression for projected access-only auth and individual refusals
  for the four prior-launch stderr log names.
- **Built.** Final-head agent image smoke and the separate helper image at
  0.160.1 are tracked by [PR #1298](https://github.com/thaynes43/dev-env/pull/1298).
- **Installed and accepted.** Pending separately authorized rollout and live
  acceptance. Provider inference, account renewal, phone visibility and
  recovery from an unclean stop require live evidence.
