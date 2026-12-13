# Launch profile preflight

This is the launch-correctness guidance for [incident #168](https://work.haynesnetwork.com/work_packages/168): a native coordinator thread was used for an Unraid planning task while it was attached to a `full`-profile host. The image contained `ssh` and `hw-ssh`, but that did not make a hardware key, LAN egress, or a hardware-operation approval available.

The current profiles, their ServiceAccounts, profile labels, mounts, and standing-grant selectors are the authority for what a newly created pod can receive. This document maps the existing launch paths to those facts; it does not add a profile policy, an approval path, or a capability grant.

## Capability map

| Declared work scope | Existing profile selection | What must still be true before use |
| --- | --- | --- |
| Routine repository work and public-web access | Use the caller's resolved profile. For a trusted client or a workbench session, an omitted profile resolves through the templates' default (`full` unless the deployed templates say otherwise). | Normal session and repository authorization rules apply. A program included in the image is not evidence of a credential or network capability. |
| Bounded cluster reads or routine runtime verbs | Use the caller's resolved profile; this scope alone does not select `workbench`. | `full` retains its documented bounded cluster/runtime access. Check the required operation's existing policy instead of treating all cluster work as a profile escalation. |
| Explicit workbench-only control or hardware/host operations | Start from, or dispatch to, an existing authorized `workbench`-profile session when the work record explicitly names that role. A workbench session's child runs on `workbench` only when the request names it. | `workbench` uses `dev-env-workbench`, `DEV_ENV_WORKBENCH`, and its workbench-specific mounts and profile labels. The required grant or standing policy, egress, target authorization, and any action-specific approval remain separate checks. |
| Accepted-project task from a configured coordinator host | The existing coordinator API ceiling permits only `dev`, task mode, S/M sizes, and a declared project. | `dev` is the accepted-project executor profile for this narrowly configured route; it is not an automatic substitute for `workbench`. |
| Summoned automation | `ops` is reserved for the restricted `dev-env-ops`/summoned-session route. | `ops` is not a manual escalation profile and is excluded from the ordinary grant-policy match. A trusted client or a workbench session may still name it for a child, as it may name any profile in the templates (OP502); it holds less than `workbench`. |
| A remote Codex coordinator host | A workbench-session origin must omit `profile`, which selects the templates' default. A human or trusted client may select a valid profile whose account is not `dev-env-workbench`. | The resolved default must also use an ordinary account. In the DESIGN-067 guarded build, all API creates of workbench-account Codex remote hosts refuse with `403 codex_workbench_host_git_only`. Every later native thread or turn has the host's already-selected resolved profile; it cannot choose a Kubernetes profile. Dispatch hardware/host work to an authorized workbench session instead of treating a coordinator host as workbench. |

The `hw-ssh` key is mounted only for `workbench` sessions. General agent SSH certificates remain unfinished, and the keeper's Proxmox token minting is a separate path. Neither the image's binaries nor an existing host's profile replace those controls.

The workbench-origin Codex-remote default-profile exception has a narrower
purpose: it stops that phone-driven host from inheriting the workbench control
identity, including its pod-exec capability. It is not a hardware/SSH
eligibility check. In particular, that downscoped remote host must not be
treated as having the workbench `hw-ssh` mount or its LAN-policy eligibility.

Since 2026-11-09 (OP502), a workbench session's other children do not inherit
`workbench` either. One that names no profile runs on the deployed template
default; one that names a valid profile, `workbench` included, runs on it. The
coordinator stays unguarded and its workers run guarded unless it says
otherwise. Native in-pod subagents are not sessions: they share the
coordinator's pod and identity, and no profile rule applies to them. The rule
and the owner's direction are recorded in
[DESIGN-001](../.agents/sagas/distributed-dev-env/designs/001-dev-env-v2.md),
"D-19 and D-46, workbench workers on the default profile".

## Entry-point inventory

| Entry point | Where profile is selected | Current protection and limit |
| --- | --- | --- |
| Native Codex thread or turn on an existing host | Nowhere in the native thread/turn operation. The host's pod was already created with its resolved profile. | The dispatcher must select an already-authorized host and inspect its resolved profile and relevant existing capability metadata before starting the task. Native start cannot change that profile. |
| `agent-run` CLI | `--profile` is the only structured profile input, sent in `CreateSessionRequest`. An omitted profile uses the deployed template default for a trusted client and for a workbench session's child, its Codex remote host included, and the parent's resolved profile for an ordinary session's child. | The CLI has no declared capability or role field and must not scan the prompt for words such as `ssh`, `Unraid`, or `hardware`. An ordinary session's child inherits its parent's profile, so it cannot self-upgrade. |
| Managed session API | `CreateSessionRequest.profile`, validated against the deployed templates. | An ordinary session's child is pinned to its parent profile. A workbench session's child runs on the profile it names, or on the deployed template default when it names none. The explicit Codex-remote exception above is enforced by the API only for a workbench-session origin: it must omit the profile; the resolved default must not use the workbench account. |
| `agent-run mcp` toolbox | It does not select a profile or launch a session. | Its three tools only use existing grant routes; they do not approve or install grants. An external terminal wrapper has the same already-selected host/CLI profile rules and no inferred selector. |
| Phone/browser UI | No v2 web UI currently selects a profile. Phone remote-control opens an existing session or host. | A future UI needs a reviewed structured role/capability contract before it can choose profiles. It must not claim enforcement merely by displaying this map. |

These statements describe the existing contracts in `internal/agentrun/create.go`, `internal/apiserver/apiv1/types.go`, and `internal/apiserver/validate.go`. The Codex-host exception and the workbench child default have focused regressions in `internal/apiserver/workbench_test.go`. The deployed workbench behavior, network/Proxmox access, and `hw-ssh` mount are documented in the [v2 quick start](v2-quickstart.md#what-a-workbench-session-can-do).

## Existing enforced cases

The following are server-side checks on the structured `profile`, `agent`, and
`mode` fields. They occur before the API creates an `AgentSession`; `agent-run`
does not substitute its own profile policy.

| Explicit request | Existing result | Remedy |
| --- | --- | --- |
| A session that is not a workbench session tries to create a child with a profile other than its own | `403`: `a session's child runs on its parent's profile <parent>, not <asked>`. | Use the inherited profile, or have a separately authorized trusted client dispatch the intended profile. A child cannot elevate itself. |
| A workbench session creates a child (not a Codex remote host) and names no profile | Created on the deployed template default, not `workbench`. | Name `--profile workbench` only when the work record explicitly needs a workbench child. Workbench automation that relied on inheritance must pass it. |
| A workbench session creates a child (not a Codex remote host) and names a valid profile, `workbench` included | Created on that profile, subject to the later checks (an unknown profile is a `422`; a named coordinator profile keeps its own launch rule). | None needed. |
| A workbench session creates a Codex remote host and sends any `profile` | `403`: `a codex host started by a workbench session runs on the default profile; omit the profile`. | Omit `--profile`; the API also refuses if that default resolves to the workbench account. Dispatch hardware/host work separately to an authorized workbench session. |
| A client explicitly names a profile missing from the deployed templates (other than a Codex remote host) | `422` profile validation; the profile lookup says it is not in the templates. | Choose a current deployed profile after inspecting its metadata. Do not add or guess a profile at launch time. |

DESIGN-067 slice (a) is built, not installed. Its always-active account guard
resolves defaults and aliases once, and refuses unreadable templates. The new
`--codex-workbench-hosts` setting is empty by default; it accepts zero or one
exact DNS name. Only that name, in the session namespace at depth `"0"`, with
parent `flux-system/kustomize-controller` and the ordinary remote shape can
qualify through a manifest. The name cannot be used by another account, agent
or mode. No fresh HOME or agent pod is allocated on refusal. Existing running
pods are preserved; the ordinary-account rescue hold remains possible.

An operator with this build and an empty setting cannot resume the reported
suspended legacy workbench Codex host. Installation, including the named host,
is held for the confirmed packet in [DESIGN-067](../.agents/sagas/distributed-dev-env/designs/067-named-codex-workbench-coordinator.md).
Its thread and pool fences are merged source from slice (b) (PR 1165,
`16921a30`, 2026-11-16). The review by another model family approved heads
`15de34da` and `0782e3fc`; `cf4a607a` added only a message and wording and was read
as well, recorded on story 858 and in design section 14. Nothing is installed
or accepted; the setting is empty and no named coordinator host exists. Safe stop
remains slice (c1). Stop and preserve
any privileged host before removing its name or rolling back; a flag change
does not revoke a running pod.

For the later named host, use `thread start --agent codex --coordinator --host
<reserved-name>` with a full model ID, explicit effort, fresh explicit tmux name
and bounded handoff. ADR-034 proposes `gpt-6.1-sol` with `medium` or
`gpt-6.3-astra` with `high`.
[ADR-034](../.agents/sagas/distributed-dev-env/adrs/034-model-and-effort-pairs-on-the-named-codex-workbench-coordinator.md)

The command uses the operator API for every caller. It verifies both the resolved host account
and actual pod account, creation eligibility, caller authority and target UIDs.
Only Tom, configured trusted clients and workbench-by-creation sessions on an
actual workbench pod qualify. A raise or profile label does not qualify. Agentd
independently checks controller host/Session metadata, purpose and both expected
UIDs. The one-use RC route stays unavailable for this host. No failed request
falls back to ordinary intent, pool selection, another host or a new thread.

Pool selection, facts and lease rechecks exclude the reserved name, workbench
accounts through defaults/aliases or a present pod, and unknown accounts. They
need no editable annotation or hands-off list to enforce those exclusions.
Native title metadata is set and read back on the exact bound ID; phone display
and pairing are still unproved. The review by another model family approved
heads `15de34da` and `0782e3fc`; `cf4a607a` added only a message and wording and
was read as well (story 858 and design section 14). Nothing is installed or accepted;
the setting is empty and no named coordinator host exists. These source contracts
grant no permissions or custody transfer.

An eligible trusted client may still explicitly create a workbench Claude
session or an admitted Codex task. A Codex remote host uses the guarded manifest
route above. Successful creation says only that the session uses
the selected template profile. It does not establish the availability of a key,
an egress path, a target account, or an approval.

## Managed Codex task admission

Managed Codex execution is a distinct operator task route. It is not the native
thread/turn path and it is not a fallback when native or external dispatch is
unavailable. A successful local clone, an authenticated CLI, or a reachable
host does not establish managed-task admission.

Before a launcher submits this route, it needs all of the following existing,
server-side prerequisites:

1. Use task mode with an explicit `--project`. The project must be in the
   accepted server catalog and must yield an accepted server-side project
   snapshot. `--repo` is optional only to select a repository declared by that
   project; it does not nominate an arbitrary local or reachable repository.
   Omit `--repo` only when the accepted project has one selectable repository.
2. The operator's managed-Codex capability must already be enabled. It is not a
   CLI flag and a caller must not attempt to enable it, select a fallback
   profile, or retry another route to bypass its absence.
3. Supply a valid Codex model and use a supported task timeout when a limit is
   needed: `--timeout` maps to `limits.timeout`. Omit `--max-turns`; native
   Codex execution has no exact max-turns contract.

| Server refusal | Meaning and safe next step |
| --- | --- |
| `422 agent: managed codex tasks require the enabled feature and an accepted project snapshot` | This refusal arises when `--project` is absent, task mode was not requested, or the feature is off after the server accepted the project snapshot. An unavailable project/snapshot instead fails earlier with the project `422` below. Only when the work record names an already authorized project and task mode should the launcher use those declared arguments; otherwise stop. Do not infer catalog acceptance, enable a feature, alter a profile, or route the task to a native host. |
| `422 project: accepted project catalog is not configured` or `accepted project/repository is unavailable or invalid` | Stop. The requested project/repository is not proven by the server catalog. Obtain an owner-delivered catalog/launch decision; do not treat `--repo`, local checkout state, CLI login, or network reachability as acceptance. |
| `422 limits.maxTurns: native Codex exec has no exact max-turns contract; use limits.timeout` | Remove `--max-turns` and use a positive `--timeout` only if the task's existing scope permits a timeout. This changes no admission or profile decision. |

A Codex remote host has a separate bootstrap contract: it runs the pairing daemon
and therefore does not require a managed-Codex feature or accepted project
snapshot. That fact does not make the host a managed task executor, select or
change its resolved profile, or authorize it as a workaround for a managed-task
`422`.
The configured coordinator route remains separate as well: its accepted-project
tasks retain the `dev` profile ceiling described above, including its own caller
and size restrictions. Ordinary session children still retain the parent-profile ceiling.

## Dispatcher preflight

Run `agent-run preflight` with the exact intended selectors before submitting a
launch. For a project task, specify the agent, model, effort, project and profile,
and include `--repo` when the project has several repositories. For a thread on an
existing Codex host, specify `--host` and use `--profile` to check the host's
current profile. Use `--coordinator --name <thread>` for an explicit privileged coordinator
thread. That path requires the operator's reserved workbench host. The coordinator
line uses the launch's model and effort rule, which accepts `gpt-6.1-sol` with
`medium` or `gpt-6.3-astra` with `high` in source.

The command uses an existing operator token, such as the projected session token
or an existing `--token-file`. It reads catalog eligibility, profile and dispatch
level, and reports the client, operator and image evidence. The image and login
helper catalogs are shown separately. The agent image serves the model, while
the helper handles sign-in and its catalog is informational. Remote Control
status can show a usable daemon or an issued pairing code. The phone's actual
view has no operator read.

Use `-o json` for the versioned `launch-preflight.v1` report. Exit 0 requires
evidence that every applicable check is ready. Exit 1 means a prerequisite is
not ready. Exit 2 means invalid usage, and exit 3 means authentication or
authorization failed. Exit 5 means the operator connection was unavailable or a
read failed. The command prints one redacted diagnostic line to stderr. Exit 8
means an applicable check is unknown with no definite refusal. The command
checks no provider availability and changes no
platform state. A new session naming only a repository has no accepted project
catalog lookup, so its project check is unknown. See [the model pin checklist](cli-model-upgrades.md)
and [the report contract](../.agents/sagas/distributed-dev-env/designs/072-launch-readiness-preflight.md).

Run this before a native task/thread start or before asking another launcher to create a session:

1. Read the work record's explicit scope or role. Do not infer hardware or host-operations intent from a task name, prompt, repository, binary, or model.
2. For explicitly declared hardware/host-operations scope, select an existing authorized `workbench` session/host. Before task start, use an authorized read-only client to inspect `agent-run show <session> -o json` and confirm its `profile`, then compare it with the deployed template's ServiceAccount, labels, mounts, and profile policies. A missing stored `profile` field is not proof of `workbench` or any capability: resolve it only through the deployed template default for that caller's route. Do not read a key or other credential to infer capability.
3. Resolve an omitted profile by caller before launch: a trusted client gets the deployed template default; a workbench session's child, its Codex remote host included, gets the deployed template default; and an ordinary session's child gets its parent's resolved profile. If the dispatcher cannot make the authorized host selection and readback, stop rather than infer `workbench` or a capability from an omitted profile.
4. For `agent-run`, make profile selection explicit only where that client is authorized to do so. Preserve the server's parent-profile ceiling for ordinary sessions and its Codex-remote default-profile rule. A workbench session that needs a workbench child names `--profile workbench`. Never translate `full` to `workbench` automatically.
5. Separately verify the required existing grant/policy, egress, target authorization, and action-specific approval. Do not inspect or print credential material while doing this preflight.
6. Where the task has no structured scope/role, state the limitation to the requester and obtain a dispatch decision outside the native thread/turn path. Current clients cannot enforce intent from free-form text.

This preflight does not alter a running native host, create a session, request a grant, mint a credential, or make a host operation authorized. It records the boundary that was missing in #168: profile selection happens before task start, and a profile alone never proves a usable key, network path, or approval.
