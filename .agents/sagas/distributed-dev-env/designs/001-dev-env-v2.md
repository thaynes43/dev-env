# DESIGN-001: dev-env v2, one pod per agent session

- **Status:** Accepted 2026-10-06 with ADR-001 (summary at the top of
  [ADR-001](../adrs/001-distributed-dev-env.md#ratification-summary)). Tom ruled on
  every open question, Q-01 to Q-11, on 2026-10-06 and widened the scope (tool pods,
  a VRAM budget per card, satellite inference workers, local models, access without
  in-pod prompts, summoned sessions, the console). Q-13 and Q-14 (repo setup) were ruled
  on 2026-10-06. Q-12 was settled on 2026-10-07, when Tom made the repo public (B,
  section 15).
  Research notes [R-01](../research/R-01-summoned-agents-audit.md) and
  [R-02](../research/R-02-remote-control-identity.md) are folded in.
- **Last updated:** 2026-10-10
- **Governed by:** [ADR-001](../adrs/001-distributed-dev-env.md) (Accepted 2026-10-06)
- **Saga:** [README](../README.md)

**2026-10-10 controlling scope correction (D-85):**
[ADR-003](../adrs/003-session-coordination-private-repositories.md) and
[the owner scope](../requirements/2026-10-10-owner-scope.md) supersede mandatory
shared Git/RWX and its storage trial. Share rules, messages, task ownership and
authorized live/stopped transcripts/memory; keep local repos/worktrees per pod.
The five product outcomes and pilot/migration distinction control conflicts with
D-74/D-75/D-77/D-79/D-80/D-81/D-82 and historical sections below. Existing credential
ownership, stop/retention proof and budget limits remain. No new runtime access or
rollout follows. Current delivery is [plan 11](../backlog/11-project-workspaces.md).

Decisions settled in this design carry a `D-NN` id. Questions only Tom can answer
carry a `Q-NN` id and are listed in full in [section 15](#15-open-questions). The
recommended option is always listed first.

## 1. Summary

v1 is one pod (`dev/dev-env`) that hosts every agent session in tmux on one 256Gi
volume. It has no CPU limit, so one runaway test run can starve its node. It runs
on the control-plane nodes, so that node is also where EMQX, traefik and the CNPG
operator live. Every image roll kills every session.

v2 runs **one pod per agent session**. An **operator** (control plane only) creates,
upgrades and prunes those pods and serves an HTTP API. **`agent-run`** becomes a
client of that API and runs anywhere: in an agent pod, on a laptop, or from a
phone-driven session. A small **keeper** owns every rotating credential, so no two
pods ever refresh the same token. Each agent pod has CPU and memory requests and
limits, runs on the worker nodes only, and keeps its work on its own volume, so a
pod can be stopped and resumed with its conversation intact.

Tom's rulings and new asks of 2026-10-06 add seven things:

- **The scheduler places pods.** Every pod carries requests and limits; there is no
  fleet cap and no allocation logic in the operator (7.3).
- **Session volumes live on gasha01**, the Proxmox-hosted Ceph, which keeps agent
  disk load off the in-cluster OSDs on the control-plane nodes (6.6).
- **No approval prompts inside a pod.** The agent runs with its vendor's
  skip-permissions mode. The control point is the platform: RBAC, egress tiers, and
  an **access broker** that grants more for a while, approved on Tom's phone or by a
  policy in git (6.10 to 6.12).
- **Tool pods.** Blender, audio, image and video generation, transcription and
  3D-printer tools run as pods that agents start, attach to and release, on any
  node, with a GPU when they need one (8.1).
- **GPUs and local models.** GPUs are counted in VRAM and claimed through the
  scheduler. Household AI keeps its full reservation on every card; agents get only
  what is left, control-plane cards included, and that share grows as Tom adds GPUs.
  Larger models run on satellites: Tom's 128 GB M5 MacBook and his 5090 and 4090
  PCs, used only while they are awake and he is not using them. Local-model agents
  (opencode on a Qwen coder model) join Claude Code and Codex as fleet members (6.13,
  8.2 to 8.4).
- **Summoned sessions are preserved.** The alert responder, the upgrade shepherd and
  the other automated callers keep summoning Max-plan sessions, now through the API,
  authorized per caller, with outcomes, lanes and watchdogs; the v1 executor
  `dev-env-ops` moves into the operator (3.7).
- **One login, one console.** The keeper is the sole owner of the Max login, and Tom
  renews it each month on a console page behind Authentik that also lists every
  session's link with an archive button (6.2, 3.8).

```mermaid
flowchart LR
  subgraph callers[Callers]
    cli1[agent-run in an agent pod]
    cli2[agent-run on a laptop]
    phone["Tom's phone"]
  end
  subgraph sys[namespace dev-env-system]
    op["dev-env-operator<br/>API + controllers"]
    broker["dev-env-broker<br/>grants + approval page"]
    keeper["dev-env-keeper<br/>credential owner"]
  end
  subgraph agents["namespace dev-agents, worker nodes only"]
    s1["session pod<br/>agentd + claude"]
    s2["session pod<br/>agentd + codex"]
    s3["session pod<br/>agentd + claude --remote-control"]
    s4["session pod<br/>agentd + opencode"]
  end
  subgraph tools["namespace dev-tools, any node"]
    t1["tool pod: blender"]
    t2["tool pod: llm-coder, GPU"]
  end
  cli1 & cli2 -->|HTTPS /v1| op
  phone -.->|claude.ai| s3
  phone -.->|approve| broker
  s3 -->|agent-run| op
  op -->|create / suspend / resume / exec| s1 & s2 & s3 & s4
  op -->|start / scale to zero| t1 & t2
  op -->|grant requests| broker
  broker -->|RoleBinding, CNP, TTL| agents
  keeper -->|Secrets: gh token, live creds| s1 & s2 & s3
  s1 -->|MCP| t1
  s4 -->|LLM lease| t2
  s1 & s2 & s3 & s4 -->|heartbeat| op
```

## 2. Facts this design rests on

All measured or read on 2026-10-05 unless a date says otherwise.

| Fact | Source |
|---|---|
| v1 pod: 1 replica, `Recreate`, control-plane nodes only (since 2026-09-23), requests 1 CPU / 4Gi, **no CPU limit**, memory limit 64Gi | haynes-ops `kubernetes/main/apps/dev/dev-env/app/helmrelease.yaml` |
| v1 CPU over 7 days (whole app container): median 0.09 cores, p99 14.2, max 18.6 (the 2026-10-05 incident); outside the incident, peaks of 1 to 6 cores | Prometheus, `container_cpu_usage_seconds_total` |
| The 2026-10-05 outage on talosm02 ran 23:42 to 00:12Z (a separate 3.6-core blip at 23:03Z). The kubelet was not starved: it peaked at 0.18 cores. Liveness probes failed because BestEffort pods, which have no CPU request and so CPU weight 1, got no CPU while the node was saturated | Prometheus, corrected 2026-10-06 |
| v1 memory over 7 days (whole app container): p50 7.4 GiB, p95 10.8 GiB, max 35.4 GiB | Prometheus, `container_memory_working_set_bytes` |
| 13 to 14 claude processes at about 400 MiB RSS each; 16 tmux sessions; 137 worktree dirs; 41G of 252G used | `ps`, `tmux`, `df` in the pod |
| Earlier OOMs: an 8Gi limit killed haynesnetwork's `pnpm test`; a 24Gi limit was hit at 21.9 GiB with concurrent sessions (2026-08-16) | helmrelease comments |
| Nodes: talosm01-05 (20 cores, 96 GiB, zone `m`, control plane, untainted); talosw01 (40 cores, 3090 GPU host), talosw02 (16 cores, 123 GiB), talosw03 (16 cores, 39 GiB) in zone `w`; talosw04 tainted `haynesops.com/gpu-test`. On 2026-10-06 talosm04 was out of service (its A2000 does not enumerate). Kubernetes 1.35.5 | `kubectl get nodes`, `kubectl version` |
| talosm02 hosts dev-env, `emqx-core-0`, the CNPG operator, a traefik-internal and a traefik-external replica, and authentik pods | `kubectl get pods -o wide` |
| Storage classes: `ceph-block` (RBD, RWO, default, expandable), `ceph-filesystem` (CephFS, RWX, one active MDS, also used by zigbee2mqtt, zwave, outline, immich ML), `gasha01-rbd`, `openebs-hostpath` | `kubectl get sc`, `get pvc -A` |
| In-cluster Rook Ceph: 10 NVMe OSDs on talosm01-05. `gasha01-rbd`: ceph-csi-rbd against the Proxmox Ceph (30 HDD OSDs on three hosts, 2 SSD on pve04), RBD only, tenants Prometheus and Loki. Detail in 6.6 | `kubectl get cephcluster`, Proxmox API (2026-10-06) |
| GPUs: one 3090 (talosw01), A2000s (talosm01, talosm05, talosw04), an RTX 2000 Ada (talosm03). Household GPU pods pin cards by UUID without requesting `nvidia.com/gpu`; the device plugin advertises one unit per card with no sharing. Detail in 8.2 | `nvidia-smi` via the GPU exporter, pod specs |
| blender-authoring and audio-authoring: MCP services in `dev`, reachable only from the v1 pod. Detail in 8.1 | haynes-ops `apps/dev/{blender,audio}-authoring`, runbooks |
| v1 runs agents with no approval prompts (`--dangerously-skip-permissions`; Codex approval `never`) | `agent-run.sh` |
| Cilium has Hubble and its relay enabled, and its L7 proxy on | `cilium-config` |
| haynes-ops #3392 (open): v1's OPERATOR tier lets an agent act as another namespace's ServiceAccount (Jobs, template patches, Flux spec patches) | the issue |
| Tom's machines outside the cluster: an M5 MacBook with 128 GB unified memory, a PC with an RTX 5090, a PC with an RTX 4090. They sleep, travel and play games | Tom, 2026-10-06 |
| Repo sizes (`.git`): haynes-ops 30M, haynesnetwork 124M, hass-sandbox 47M, cigar-journal 17M, haynes-quest 934M | `du` in the pod |
| v1 RBAC: ClusterRole `dev-env-operator` (the "OPERATOR tier"): read everything except Secrets, plus pod delete, pod exec, service/pod proxy, rollout restart, Flux reconcile/suspend, ExternalSecret refresh, Job create/delete, CronJob suspend; PVC delete in `database` only | `rbac.yaml`, `cloudnative-pg/app/dev-env-rbac.yaml` |
| v1 egress: default-deny CiliumNetworkPolicy with about 115 enumerated DNS names plus in-cluster services, selected by `app.kubernetes.io/name: dev-env` | `networkpolicy.yaml` |
| GHCR image `ghcr.io/thaynes43/dev-env` is about 1.07 GB; a cold pull took 6m15s | helmrelease comment |
| Kyverno `verify-thaynes43-images` trusts `dev-env*` images signed by `thaynes43/haynes-ops` workflows only (Audit mode) | `verify-thaynes43-images.yaml` |

Facts about the agent CLIs, read from the pinned binaries (claude-code 2.1.284,
codex 0.160.0), are given where they are used: [6.2](#62-claude-max-login-and-its-monthly-renewal),
[6.3](#63-codex) and [6.8](#68-messaging-between-agents).

## 3. Architecture

### 3.1 Components

| Component | What it is | Runs as |
|---|---|---|
| **dev-env-operator** | Control plane. Serves the `/v1` API, reconciles `AgentSession`, `ToolSession` and `LLMLease` resources into pods and volumes, detects idle sessions, runs rescue, drains outdated sessions, expires activities. Owns no running work and holds no grant privileges. | Deployment, 2 replicas with leader election, namespace `dev-env-system` |
| **dev-env-broker** | Access broker (6.12) and Tom's console (3.8). Checks grant requests against the standing policies in git, sends Tom the rest, creates and revokes the time-boxed RoleBindings and network policies, and serves the console: sessions with their links and an archive button, approvals, and the login renewal page. The same binary as the operator, run in a second mode. | Deployment, 2 replicas with leader election, own ServiceAccount, namespace `dev-env-system` |
| **dev-env-keeper** | The only holder of rotating credentials (the one Claude Max login, the Codex login) and of the GitHub App keys (haynes-dev-bot, haynes-ops-bot). Mints and refreshes; writes short-lived results into Secrets that agent pods read. Runs the login ceremony for the console, archives Remote Control entries on reap, tracks the static token's age. Pages Tom when a credential nears expiry. | Deployment, 1 replica, `Recreate`, namespace `dev-env-system`; its own binary in the operator image (D-38) |
| **session pod** | One agent session: `tini` as PID 1, `agentd`, tmux, the agent CLI (Claude Code, Codex or opencode), its MCP children, the build tools. | Pod in namespace `dev-agents`, owned by its `AgentSession` |
| **agentd** | Small supervisor inside each session pod. Renders config at boot, clones the repo, starts or resumes the agent, sends heartbeats, runs rescue and drain hooks on request, and serves the loopback tool gateway (8.1). Replaces v1's `dev-init.sh` and `post-ready.sh` per pod. | Child of `tini` in the session pod |
| **tool pod** | One instance of a specialised tool (Blender, audio, image, transcription, 3D printing, video, a local LLM server), started for agents on demand and stopped when idle (8.1). | Pod in namespace `dev-tools`, any node that fits, owned by its `ToolSession` or pool |
| **agent-run** | CLI client of the API. Same verbs as v1. One static Go binary. | Wherever it is called |
| **dev-env-satellite** | Small agent on Tom's own machines: runs a model server, reports availability, steps aside when Tom uses the machine (8.4). | LaunchAgent on the Mac, Windows service on the PCs |
| **workbench** | Tom's browser IDE (code-server) plus `agent-run` and `kubectl`. Runs no agents by default. *(2026-10-20, decision log row 78: no code-server and no Deployment. The workbench is the `workbench` session profile; Tom uses a terminal in a session pod until a front end exists.)* | Small Deployment, namespace `dev-agents` (phase 5) |
| **codex hub** | The one long-lived session that runs the Codex remote-control daemon and keeps the phone's enrolment. | A session pod of kind `codex-hub` (phase 4) |

The operator, broker, agentd and `agent-run` are written in Go (Q-02, Tom
2026-10-06). The operator owns pods and volumes itself (Q-01, Tom 2026-10-06).

**D-01. The operator is control plane only.** It never runs agent work, and its
Deployment owns nothing that runs agent work. Its outage stops new sessions and
lifecycle actions; running sessions do not notice. Rationale: requirement 4 of the
vision, and it keeps the operator's upgrade path trivial.

**D-02 (revised 2026-10-06). Three namespaces.** `dev-env-system` holds the operator,
broker and keeper. `dev-agents` holds session pods, their volumes, the workbench and
the Secrets agents mount. `dev-tools` holds tool pods, their volumes and the Secrets
only tools use (for example a video vendor's API key). The operator's write access is
limited to `dev-agents` and `dev-tools`. Rationale: least privilege, and a Kyverno limit policy
(D-47) and network policies that apply to agent and tool pods only. The v1 namespace `dev`
is left alone until cutover.

**D-38 (2026-10-06, KICKOFF B1). The keeper is its own binary, `dev-env-keeper`,
shipped in the operator image.** The broker is a mode of the operator binary because
it shares the operator's shape: a controller-runtime manager, two replicas with
leader election, CRDs to reconcile and HTTP to serve. The keeper's shape differs.
It is one replica by rule (one owner per rotating refresh token), it owns no CRD
(for credential grants it only reads `AccessGrant`, 6.11), and its main work is a
timer loop that mints and refreshes credentials. It is also
the one process that holds the GitHub App keys and the Max login. As a separate
binary it links only what that job needs. The keeper binary has no `/v1` API server
and no controllers, so they can never run in the pod that mounts those keys. The
operator binary has no refresh loop, so its two replicas can never become two
owners of one refresh token, whatever mode they are started in.
It costs one more `main` package and nothing else: both binaries ship in
`ghcr.io/thaynes43/dev-env-operator` with one version, so the build, signing and
haynes-ops pin stay single. B1 created `cmd/dev-env-keeper/` on this basis.

### 3.2 Ownership, so an operator upgrade cannot cascade

```mermaid
flowchart TB
  dep[Deployment dev-env-operator] -.->|no owner reference| sess
  crd["CRD agentsessions.dev-env.haynesops.com<br/>Flux ks with prune disabled"] --> sess["AgentSession haynes-ops-1005-202504"]
  sess -->|ownerReference| pod[Pod haynes-ops-1005-202504]
  sess -->|ownerReference| pvc[PVC home-haynes-ops-1005-202504]
```

**D-03. Session pods and volumes are owned by their `AgentSession`, never by the
operator Deployment.** The CRDs ship in their own Flux Kustomization with
`prune: disabled`, and the operator adds no finalizer that deletes pods. Deleting or
rolling the operator therefore cannot delete a session. Only an explicit reap, or a
human deleting the `AgentSession`, removes a pod. See [5.1](#51-operator-broker-and-keeper-upgrades-never-touch-sessions).
The one finalizer the operator does add (D-45) only holds: it keeps a deleted
session, and its volume, until the reap has rescued them, and it deletes nothing.

### 3.3 The AgentSession resource

Group `dev-env.haynesops.com`, version `v1alpha1`. The shape follows
kubernetes-sigs/agent-sandbox's `Sandbox` (`operatingMode`, `shutdownTime`-style
lifecycle) so a later move to that project stays mechanical (see [section 9](#9-build-vs-adopt)).

```yaml
apiVersion: dev-env.haynesops.com/v1alpha1
kind: AgentSession
metadata:
  name: haynes-ops-1005-202504        # = pod name = hostname = Remote Control name
  namespace: dev-agents
spec:
  repo: haynes-ops
  base: origin/main
  agent: claude                       # claude | codex | opencode (6.13)
  mode: remote                        # task | local | remote (v1's task | local | both); summoned: task | remote (3.7)
  model: claude-opus-5-5              # full id, never an alias; opencode: the LLM pool's model id
  effort: xhigh
  prompt: "…"                         # task mode only
  size: M                             # S | M | L: presets for requests and limits (section 7.2)
  profile: full                       # which Secrets and standing grants (D-18)
  tools: [blender, audio]             # tool pools registered at boot (8.1); default from the profile
  llm: { pool: llm-coder }            # opencode only: the LLM pool it leases (8.3)
  parent: haynes-ops-1005-195501      # the session or caller that created it, from the caller's token
  caller: ""                          # summoned only: the CallerPolicy, e.g. alert-responder (3.7)
  lane: ""                            # summoned only: remediation | upgrade | curation (single-flight) | escalation (a label, not single-flight)
  idempotencyKey: ""                  # summoned only: e.g. the alert signature
  limits: { timeout: "", maxTurns: 0 } # task kind: wall clock and turn cap from the policy
  operatingMode: Running              # Running | Suspended
  lifecycle:
    idleSuspendAfter: 72h
    archiveAfter: 168h                # after suspension
status:
  phase: Running                      # Pending | Running | Idle | Draining | Suspended | Archived | Failed
  pending: ""                         # while Pending: the scheduler's reason (7.3)
  revision: 2.0.3-7f3a9c              # template revision the pod runs (section 5.2)
  podName: haynes-ops-1005-202504
  nodeName: talosw02
  agent: { status: busy, lastActivity: "2026-10-05T23:41:07Z" }
  remoteControl: { name: haynes-ops-1005-202504, sessionId: "session_…", url: "https://claude.ai/code/…", state: registered }  # 6.7
  outcome: { state: running, note: "", at: "" }   # summoned: pending | running | done | failed | escalated
  usage: { costUSD: "0", inputTokens: 0, outputTokens: 0 }  # 3.7, V-16; cost is a decimal string
  rescue: { lastBundle: "rescue/haynes-ops-1005-202504/20261006-0130/manifest.json", result: Verified, podUID: "…", generation: 3, unpushedRefs: [] }  # D-51
  conditions: []
```

**D-04. Session templates are GitOps data.** Image digest, size classes, storage
classes and profiles live in a ConfigMap (`dev-env-templates`) in haynes-ops.
ToolPools, GrantPolicies and LLM pools are GitOps data in the same way. The template
**revision** is a hash of that content. Renovate bumps the image digest there, the
same way it bumps any HelmRelease. Rationale: every change that reaches agent pods
shows up as a haynes-ops PR diff, like v1's ConfigMaps do today.

The example above lists every field. A real object sets only the fields its mode,
agent and caller allow, as D-39 says.

**D-39 (2026-10-06, plan 01 step 1). The AgentSession schema enforces the rules
about one session, and spec is fixed at create.** The API server refuses a bad
session whoever writes it, so the `/v1` API, a future client and a human with
`kubectl` meet the same rules, and the envtest suite in `api/v1alpha1` proves each
one against a real API server.

- **Cross-field rules, as CEL** (`x-kubernetes-validations`): `prompt` is required
  in task mode and allowed only there; `limits` are task mode only; `llm` is
  required for opencode and allowed only there; a Claude `model` starts with
  `claude-`, because ids are full and never aliases; `caller` and `lane` go together
  and mark a summoned session, `idempotencyKey` needs them, and a summoned session
  runs in task or remote mode and names a profile other than `full` (3.7, D-36);
  `metadata.name` is a DNS label of at most 63 characters, because it is the pod's
  hostname and the Remote Control name.
- **Spec is immutable after create, except `operatingMode` (suspend and resume) and
  `lifecycle` (a session's timers may be lengthened or shortened).** Everything else
  is what the caller asked for and what its policy granted. Changing it under a
  running pod would make spec disagree with the pod, and a summoned session could
  raise its own limits. A different ask is a new session. The operator never writes
  spec either: what it resolves (the default profile and tools, the timers per mode)
  it reads from the templates, and what it decides at run time (for example the
  fallback model a summoned session moved to, V-04) goes into status. The one
  exception is the idle timer, which writes `operatingMode` as a client's suspend
  does (D-60). A changed
  value is refused at its field; an added or removed field by one rule on spec.
- **Formats:** `repo` is a name, not a path (no `/`, not `.` or `..`); `base` may
  not start with `-`, so git never reads it as an option; `profile`, `tools`,
  `llm.pool` and `caller` are object names; `idempotencyKey` is a label value (at
  most 63 characters), so the API can find a caller's earlier session with a label
  selector, and a caller with a longer signature sends a hash of it; `prompt` is at
  most 256 KiB; durations are positive Go durations (`40m`, `72h`).
- **Rules about a caller stay in CallerPolicy's schema** (plan 10): `urgent`
  priority for the remediation and escalation lanes (7.3), a fallback model that
  differs from the primary (V-04), and no profile `full` in a policy (D-36).
  AgentSession has no priority field; priority is set per session kind in the
  caller's policy.

Rationale: v1alpha1 starts strict because loosening a rule later is a compatible
change and tightening one is not. Every rule here is one the design already states
in prose; the schema only makes it impossible to break.

### 3.4 The API

HTTPS with a cert-manager certificate, JSON, versioned under `/v1`.

| Method and path | Purpose |
|---|---|
| `POST /v1/sessions` | Create a session: repo, agent, mode, model, effort, prompt, base, size, profile. Summoning callers also send `name`, `idempotencyKey`, `lane`, and get `timeout` and `maxTurns` from their policy (3.7). Returns the id and state; a repeated idempotency key returns the existing session. |
| `GET /v1/sessions`, `GET /v1/sessions/{id}` | List (filters: repo, state, mine, caller, lane, outcome) and detail: phase, node, revision, idle time, branch, Remote Control URL and state, outcome and note, usage. |
| `POST /v1/sessions/{id}/outcome` | A session reports on itself: `working`, `done`, `failed` or `escalate`, with a note (3.7). Only the session's own token may call it. |
| `POST /v1/sessions/{id}/heartbeat` | agentd's status every 60 s and on a task's end (D-41). Only the session's own pod token may call it. |
| `GET /v1/sessions/{id}/log?tail=N` | Task log tail. The log is also kept on the shared volume after the pod is gone. |
| `POST /v1/sessions/{id}/messages` | Relay a message into a session ([6.8](#68-messaging-between-agents)). |
| `POST /v1/sessions/{id}/suspend` | Rescue, then stop the pod and keep the volume. |
| `POST /v1/sessions/{id}/resume` | Start the pod again and resume the conversation. |
| `POST /v1/sessions/{id}/restart` | Move a session onto the current revision now (explicit drain). |
| `DELETE /v1/sessions/{id}` | Reap: rescue, suspend, archive. There is no "skip the rescue" flag. |
| `GET /v1/fleet` | Running and Pending sessions with the scheduler's reasons, current revision, outdated sessions, storage health, plan-quota state. It reports; it gates nothing (D-21). |
| `POST /v1/fleet/nodes/{node}/evacuate` | Move a node's sessions and tool instances off it before a drain ([6.12](#612-access-no-prompts-in-the-pod-control-at-the-platform)). |
| `GET/POST/DELETE /v1/activities` | `declare-activity` ([6.9](#69-declare-activity)). |
| `GET /v1/auth` | Status of each credential: present, expires, days left; for the static token, its mint date and days left (V-12). Never a value. |
| `POST /v1/auth/{claude,codex}/login` and `…/login/code` | The login ceremony. The console (3.8) is the normal way in; this is the laptop fallback, Tom only ([6.2](#62-claude-max-login-and-its-monthly-renewal)). |
| `GET /v1/rescues[?session=]` | List rescue bundles, read through the shelf pod (D-67). A restore is `POST /v1/sessions` with `restore` (D-67). |
| `GET /v1/tools`, `POST /v1/tools/sessions`, `DELETE /v1/tools/sessions/{id}` | List tool pools; attach (create a ToolSession for the caller); release ([8.1](#81-tool-pods)). |
| `POST /v1/grants`, `GET /v1/grants`, `GET/DELETE /v1/grants/{id}` | Request, list, inspect or release an access grant ([6.12](#612-access-no-prompts-in-the-pod-control-at-the-platform)). Approving is not in this API: it happens on the broker's page. |
| `POST /v1/leases`, `GET /v1/leases`, `DELETE /v1/leases/{id}` | LLM leases ([8.3](#83-llm-pools-and-leases)). |
| `GET /v1/gpus`, `POST /v1/gpus/{node}/hold` | Each card's reserve and agent budget; Tom's hold of a card for the house ([8.2](#82-gpus)). |
| `GET /v1/satellites`, `POST /v1/satellites/enroll`, `/v1/satellites/{name}/heartbeat` | Satellite workers: list, enrol (Tom only), heartbeat (satellite client certificate only, through the internal route) ([8.4](#84-satellite-inference-workers)). |

**D-05. Callers authenticate with a Kubernetes ServiceAccount token** for the
audience `dev-env-operator`, checked with a TokenReview.

- Agent pods use their projected token. Its bound-pod claims tell the operator which
  session is calling, so `parent` is recorded without trusting the caller.
- The workbench uses its own ServiceAccount.
- A laptop runs `kubectl create token dev-env-human -n dev-env-system --audience
  dev-env-operator` with Tom's admin kubeconfig and reaches the API through a
  port-forward. `agent-run` does both steps for him.
- An Authentik OIDC login for the laptop is a later step (phase 6).
- Summoning callers (alert-responder, upgrade-shepherd and the rest, 3.7) use their
  own ServiceAccount's projected token. The operator looks up their `CallerPolicy`.

All authenticated callers get the same API, with these exceptions: a summoning
caller gets only what its `CallerPolicy` allows (3.7, V-01); only Tom (on the
console) can approve a grant or renew a login; only Tom or the holder of an active nodes or
break-glass grant can evacuate a node (6.12); only Tom can hold a GPU or enrol a
satellite (8.2, 8.4); and satellite heartbeats accept only satellite client
certificates. Destroying unrescued work is not in the API at all: it needs a human with `kubectl` (agents cannot delete PVCs in
`dev-agents`). Each session may create at most 4 unfinished child sessions per canonical agent at a time, two
levels deep, so a confused agent cannot fork-bomb the fleet.

**2026-10-29 source policy addendum (Tom):** The session caller's limit is four
unfinished children per canonical AgentKind (`claude`, `codex`, `opencode`),
per parent, in the configured session namespace. All modes share the bucket.
An unfinished legacy record with an empty or unknown agent is charged to every
requested bucket; no provider is inferred. Existing admission restrictions still
apply. This is a policy bound, not measured usage. Each API replica serializes
its own creates; two replicas can each observe three and admit another, yielding
five. A distributed reservation is not implemented. Portal and trusted caller
limits are unchanged. Source changes do not establish installed behavior.

**D-46 (2026-10-06, plan 01 step 3). The `/v1` API as plan 01 builds it: who may
call, what a create checks, and how a reap and a heartbeat reach the objects.**

- **Served.** `internal/apiserver` is a runnable in the operator's manager on every
  replica (only the leader reconciles). HTTPS on `:8443`, TLS 1.3 only, with the
  cert-manager certificate's `tls.crt` and `tls.key` from `--api-tls-dir`, reloaded on
  renewal; if the watcher fails, the API stops with its error, so the pod restarts
  rather than serve a certificate that no longer renews. Routes: `POST` and `GET
  /v1/sessions`, `GET` and `DELETE /v1/sessions/{name}`, `POST
  /v1/sessions/{name}/heartbeat`, `GET /v1/fleet`. The wire types are in
  `internal/apiserver/apiv1`, which uses the standard library only, so `agent-run`
  imports it and stays small. Every refusal is
  `{"error": {"code", "message", "fields"}}` with a stable code: 400 `bad_request`, 401
  `unauthenticated`, 403 `forbidden`, 404 `not_found`, 405, 409 `conflict`, 413, 415,
  422 `invalid`, 429 `limit_exceeded`, 500 `internal`, 503 `unavailable`.
- **Authentication** (D-05). One TokenReview per request for the audience
  `dev-env-operator`, with no cache. A token for the API server's own audience is a
  401: callers send a token only the operator accepts, so the operator never holds
  one it could replay against the cluster. The
  operator never logs a token, a body or a prompt: each request logs its method,
  path, status and caller.
- **Caller classes.** The token decides, never the body:
  - `human`: `--human-service-account`, default `dev-env-system/dev-env-human`, the
    token Tom's laptop mints (D-05);
  - `client`: `--client-service-accounts`, trusted callers that are not sessions: the
    workbench (`dev-agents/dev-env-workbench`, the default) and, until cutover, the
    v1 pod (`dev/dev-env`), which haynes-ops adds. Plan 01's goal is `agent-run -p`
    from the v1 pod, and D-05 named no identity for it;
  - `session`: the agent ServiceAccount in `dev-agents`, with a token bound to a pod
    (the projected token). The API server has checked that the pod exists with that
    UID; the API also checks that the pod's controller is an `AgentSession` of the
    same UID. That session is the caller;
    *(2026-10-31, DESIGN-042 S4, source only: a named coordinator identity,
    `dev-agents/dev-env-coordinator-<name>`, is another account a session pod may
    run as. Its token is this class only when it is bound to a pod that runs as it
    and that its session controls; otherwise it is refused. See "D-19, named
    coordinator identity".)*
  - anyone else: 403. Summoning callers get theirs with `CallerPolicy` (plan 10).

  In plan 01 the three classes have the same verbs, as D-05 says ("all
  authenticated callers get the same API"), except that only a session's own pod
  posts its heartbeat and a session's children are bounded (below). `human` is kept
  apart from `client` for the Tom-only verbs of later plans.
- **Create.** `spec.parent` is the caller: a session's name, else
  `<namespace>/<name>`; the `mine` filter matches it. The API checks what only it
  knows: what plan 01 serves (agent `claude`, mode `task`, no `tools`, no `name` or
  `lane`; each later plan lifts its own line, and plan 02 lifts `local`, D-58); the effort level per model (v1
  `agent-run`'s table: Haiku 4.5 and older take none (Haiku 5.5 takes the full set), the 4.6 tier has no `xhigh`,
  `ultracode` goes wherever `xhigh` does, every newer model takes the full set); the
  prompt at most 64 KiB (D-40); the idempotency key a label value; the profile in the
  templates. Then agentd's own check runs (`controller.CheckAgentdSession`, the code
  that builds the pod), and the schema's CEL rules (D-39) run at create: the API
  server's Invalid causes come back as 422 fields under the request's names (`size`,
  `limits.timeout`). The API restates neither set of rules, so they cannot drift.
- **Names.** v1's `<repo>-<mmdd>-<HHMMSS>`, in UTC, with the repo lowercased, each
  run of other characters one `-`, and cut to 49 characters; `-2` to `-9` when
  another create took the second.
- **Idempotency** (V-03). The key is a label on the session for every caller
  (`dev-env.haynesops.com/idempotency-key`), and `spec.idempotencyKey` for a summoned
  session only, because D-39 allows it in spec only there. A repeat of the key by the
  same parent returns the newest unfinished session with 200. A repeat with a
  different request is a 409: the annotation `dev-env.haynesops.com/request-hash`
  holds the SHA-256 of the decoded request. The key is looked up before the child
  limits below, so a retry of a create whose answer was lost gets its session back
  even when that session reached a limit. A finished session frees its key.
  Unfinished means not reaped, suspended, archived or failed, with its agent not
  `exited`, `failed` or `interrupted`.
- **Children** (3.4). A session's child: at most 4 unfinished per canonical agent at a time (429); at
  most two levels deep, by the label `dev-env.haynesops.com/depth` (0 for a session
  Tom or a client starts; 403 beyond 2); and on its parent's profile, the profile
  label on the parent's pod. A request for another profile is a 403, and one with
  none gets the parent's: a session cannot widen what it may read or reach by
  starting another. *(2026-11-09, OP502: a workbench session's child runs on the
  profile it names, or on the default profile when it names none. See "D-19 and
  D-46, workbench workers on the default profile".)* A replica serialises its creates and reads keys and children from
  the API server, not its cache, so these checks see each other's writes. Two
  replicas can still race between their list and create, so the bound can be
  exceeded; plan 10's summoned sessions carry their own name,
  and a create of a taken name is atomic.
- **Reap** (D-45). `DELETE` deletes the `AgentSession` with background propagation
  and a UID precondition: that is the reap, and the rescue finalizer holds the
  session, its pod and its volume until rescue. The API reads the session from the
  API server first and refuses (409) one the operator has seen that lacks the
  finalizer, because deleting it would let the garbage collector take its pod and
  volume unrescued. Any caller may reap any session, as in v1, because the rescue
  comes first. The answer is 202 with the session, marked `reaping`.
- **Heartbeat** (D-41). The caller must be the session in the path. The body is
  decoded leniently, because a newer agentd may report more, and its `session` must
  match the path (422). It is merge-patched into `status.agent` (state, boot phase,
  problems, branch, head, conversation id, last activity, the task's end, agentd's
  version, and `lastHeartbeat`, the operator's receive time) and `status.usage`
  (the cost as a decimal string). The patch's base is read from the API server, so a
  field the last beat set and this one lacks is cleared. The patch touches no field
  the reconciler writes, and the reconciler's status update carries a
  resourceVersion, so neither overwrites the other. The answer is 204.
- **Fleet.** Phase counts for every session; each session that holds or waits for a
  pod (every phase but Suspended and Archived) with the scheduler's reason; sessions
  per node; the current template revision; and the sessions on an older one (the
  reconciler's `Outdated` condition). Storage health arrives with plan 04 and the
  plan-quota state with the keeper (S-16).
- **Deploying it** (plan 01 step 8). A Service `dev-env-operator` in
  `dev-env-system` on 8443. A Certificate whose names include
  `dev-env-operator.dev-env-system.svc.cluster.local`: session pods use `ndots:1` and
  the DNS allowlist refuses search-expanded names, so `--api-url` is that full name.
  The CA reaches session pods through a templates mount and `AGENTD_API_CA_FILE`.
  The RBAC is 6.11's operator row as written (`tokenreviews` create, its CRD group,
  pods read in `dev-agents`); as built, the CRD group is in the `dev-agents` Role
  (D-19's 2026-10-07 note). The v1 pod mints its token with `kubectl create token
  dev-env -n dev --audience dev-env-operator`, which needs `create` on
  `serviceaccounts/token` for its own ServiceAccount (`resourceNames: [dev-env]`) in
  v1's `rbac.yaml`. A token for the pod's own identity, for an audience only the
  operator accepts, adds no right in the cluster.
  *As built (2026-10-07, KICKOFF 8.4):* a Role `dev-env-v2-api-token` in `dev`, from
  the v2 RBAC app, not v1's `rbac.yaml`. Nothing in v1's app changes, so the v1 pod
  cannot restart. RBAC cannot limit a TokenRequest's audience or lifetime. Without
  more, this right could mint an unbound, long-lived API-server token of v1's tier. So
  the ValidatingAdmissionPolicy `dev-env-v1-token-guard` admits the v1 pod's
  TokenRequests only for the audience `dev-env-operator` and at most 3600 s
  (`agent-run` asks for 600 s). That is what makes "adds no right" true.
  *As built (2026-10-07, KICKOFF 8.9, haynes-ops #3494 and #3497):* the certificate comes
  from a private dev-env CA in `dev-env-system` (a self-signed Issuer, CA Certificate
  `dev-env-ca` for ten years, and a CA Issuer, all namespaced so no other namespace can
  get the API's name signed). The serving certificate `dev-env-operator-api` (90 days,
  renewed at 60) names the service's full, `.svc` and `.dev-env-system` forms. The
  operator runs two replicas spread over zones `m` and `w` (7.1) with `--api-url` the
  full name and `--client-service-accounts dev-agents/dev-env-workbench,dev/dev-env`.
  The CA reaches clients as D-50 says. The v1 pod's CiliumNetworkPolicy gained egress
  to the operator on 8443 and the API's DNS name, and the operator's policy admits that
  pod; a policy change restarts nothing.
- **Not in plan 01:** the other routes of the table above, `CallerPolicy`, and a
  rate limit on TokenReviews. Only the platform tier and the v1 pod reach the API.

Rationale: the API is the one door agents have to `dev-agents` (6.11), so the token,
not the body, sets a session's parent, depth and profile. Leaving the schema's and
agentd's rules to their own code keeps one copy of each, and v1alpha1 starts strict
because loosening a rule later is compatible and tightening one is not (D-39).

### 3.5 agent-run v2

The verbs stay, so muscle memory and every CLAUDE.md instruction carry over.

| v1 verb | v2 behaviour |
|---|---|
| `agent-run [--repo r] [--agent a] [-p "…"\|--local\|--interactive] [--model] [--effort]` | `POST /v1/sessions`, prints the id. New: `--agent opencode`, `--size S\|M\|L`, `--profile`, `--tools a,b`. `--interactive` still means "TUI + Remote Control" for claude. |
| `list` | `GET /v1/sessions` |
| new: `show <id>` | `GET /v1/sessions/{id}`: the task, the last heartbeat and how the task ended (D-50). |
| `attach [<id>]` | For Tom: `kubectl exec -it <pod> -- tmux attach` from the workbench or a laptop. Not offered to agents, which have no exec in `dev-agents` (D-19); they use `msg`. The one exception is a session in the `workbench` profile, which runs as `dev-env-workbench` (D-19, workbench amendment). |
| `detach` | For Tom: exec `tmux detach-client` in the pod. |
| `reap [<id>]` | `DELETE /v1/sessions/{id}` |
| `prune`, `sweep` | Gone as commands. The operator's reaper does this continuously ([4.3](#43-timers)). `agent-run fleet` shows what it will do. |
| `codex-remote [up\|stop]` | Manages the codex hub session ([6.3](#63-codex)). |
| new: `suspend`, `resume`, `restart`, `msg`, `fleet`, `fleet evacuate <node>`, `auth status\|login\|code`, `rescue list\|restore` | Map one to one onto the API. |
| new: `report working\|done\|failed\|escalate [--note]`, `wait <name> --registered` | Summoned sessions report their outcome; callers wait for a verified Remote Control link (3.7). `report` replaces v1's `order-status.sh`. |
| new: `tools list\|attach\|release\|get\|put` | Tool pods and their artifacts ([8.1](#81-tool-pods)). |
| new: `grant request\|list\|use\|release`, `breakglass` | Access grants ([6.12](#612-access-no-prompts-in-the-pod-control-at-the-platform)). `grant request` prints the approval link and waits for the answer; `--no-wait` returns the id. |
| new: `lease <pool> [--minutes N]` | LLM leases ([8.3](#83-llm-pools-and-leases)). |
| new: `gpu`, `gpu hold <node> --for <d>`, `satellite list\|enroll` | GPU budgets and satellites ([8.2](#82-gpus), [8.4](#84-satellite-inference-workers)). `gpu hold` and `satellite enroll` are Tom only. |
| `declare-activity …` | Same command and flags, now a thin client of `/v1/activities`. |

**D-06. `agent-run` is one static binary** with no runtime dependency. It needs only
the API URL and a token, which it finds automatically in a pod (projected token,
in-cluster Service DNS) or gets from the kubeconfig on a laptop.

**D-50 (2026-10-06, plan 01 step 7). `agent-run` v2 as plan 01 builds it: the
commands, how a create is checked and retried, how the CLI finds the API from
each place, and what it prints.**

- **Commands.** `-p "<task>"` creates a task session; `list`, `show <name>`, `reap
  <name>...`, `fleet`, `version` and `help`. `show` is new: it is `GET
  /v1/sessions/{name}`, the one view with the task, the last heartbeat and how the
  task ended. v1's forms still work: `run` as the verb, the repository as the first
  word anywhere, and v1's typo check (a first word within two edits of a command is
  refused; a repository with such a name takes `--repo`). There are no pickers: a
  missing repository or task is a usage error, and pickers can come back with plan
  02's interactive sessions. v1's other verbs answer with the plan that builds
  them; `prune` and `sweep` say they are gone. The code is `internal/agentrun`,
  which imports the standard library, `apiv1` and agentd's `protocol` only, and
  `make build` fails if the binary links a Kubernetes library.
- **A create is checked before it is sent**, as v1 checked, and a refusal sends
  nothing (exit 2). The defaults are v1's: agent `claude`, model
  `$DEV_ENV_CLAUDE_MODEL` or else `claude-opus-5-5`, effort `xhigh` or else the
  highest level below it the model takes, and none for a model without effort
  control. An alias (`opus`, `fable`, `sonnet[1m]`, anything ending `-latest`) and
  anything that is not a `claude-` id with a version number in it are refused, in
  `--model` and in `DEV_ENV_CLAUDE_MODEL` alike. A level the model would not honour
  is refused from the same table the API checks: it moved from `internal/apiserver`
  to `apiv1.ClaudeEffortLevels`, so the CLI and the API cannot drift. `--safe` is
  refused (D-23), and so are `--interactive` and `--local` until plans 02 and 03
  (`--local` since plan 02, D-58).
  `codex` and `opencode` need `--model` and are left to the API, which names the
  plan that serves them. `--base`, `--size`, `--profile`, `--timeout` and
  `--max-turns` pass through to the schema's rules (D-39). `--prompt-file` (`-` for
  stdin) carries a long work order.
- **Idempotency and retries.** Each run makes a new key, `agent-run-` and 16 hex
  digits, and sends it with the create; `--idempotency-key` names one, so that a
  repeat of the whole command returns the first session (V-03). A request that
  could not be sent, or that got 502, 503 or 504, is sent twice more, after 1 s and
  2 s, with the same key, so a create whose answer was lost returns its session
  rather than a second one. A 429 is not retried, because the limit frees only when
  a session finishes, and neither is a certificate agent-run does not trust.
- **Waiting for the pod.** After a create, agent-run polls the session every 2 s
  for up to `--wait` (default 30 s; `0` returns at once). It stops when the pod is
  Ready, the session fails, or two polls in a row carry the scheduler's
  `Unschedulable` reason, and prints that reason then (plan 01's acceptance: "prints
  the scheduler's reason at once"). One such poll alone, such as a volume still
  binding, is not reported. A session that failed exits 1. A poll that fails after
  the create prints a warning and exits 0, because the session exists.
- **Reap.** One `DELETE` per name, with no confirmation, as v1's reap of a named
  task: the rescue comes first, so nothing is lost (D-45). `--force` is accepted for
  v1's sake, changes nothing, and says so. With several names each one is tried,
  and the exit code is the first failure's.
- **Finding the API** (D-05, D-06). The first match wins for each part.
  - Address: `--api-url`, `DEV_ENV_API_URL`, `AGENTD_API_URL` (a session pod's),
    then, in any pod of the cluster, `https://dev-env-operator.dev-env-system.svc.cluster.local:8443`.
    HTTPS only, TLS 1.3, as the API serves.
  - Token: `--token-file`, `DEV_ENV_API_TOKEN_FILE`, a session pod's projected token
    (`AGENTD_API_TOKEN_FILE`, else `/var/run/secrets/dev-env/token`), then, in any
    other pod, a TokenRequest for the pod's own ServiceAccount, named by the `sub`
    of its mounted token: audience `dev-env-operator`, 600 s, reused for five
    minutes, never written to disk. That is D-46's `kubectl create token dev-env -n
    dev --audience dev-env-operator` without kubectl. In the v1 pod on 2026-10-06 it
    reached the Kubernetes API and was refused 403, as expected until step 8 adds
    the `serviceaccounts/token` grant; agent-run says which grant is missing.
  - CA: `--ca-file`, `DEV_ENV_API_CA_FILE`, `AGENTD_API_CA_FILE`, on top of the
    system roots.
  - Tom's laptop: until plan 02 builds D-05's mint and port-forward, he passes
    `--api-url` and `--token-file` (from `kubectl create token dev-env-human -n
    dev-env-system --audience dev-env-operator`). Plan 02 also decides how the
    laptop verifies the API's certificate through a port-forward, where the address
    is not the certificate's name.
  - **Open for step 8:** the v1 pod has no CA for the API's certificate yet. Step 8
    picks the issuer and how its CA reaches the v1 pod as a file that
    `DEV_ENV_API_CA_FILE` names. A new mount on the v1 pod restarts it, so step 8
    prefers a way that does not, or holds that PR for Tom like any v1 bounce.
    *Closed (2026-10-07, KICKOFF 8.9):* the CA certificate is pinned in haynes-ops as
    ConfigMap `dev-agents/dev-env-api-ca` (`apps/dev-env-system/pki/app/ca.crt`).
    Session pods mount it at `/opt/dev-env/api-ca` with `AGENTD_API_CA_FILE` in the
    templates. In the v1 pod, which can read ConfigMaps, `kubectl get configmap
    dev-env-api-ca -n dev-agents -o jsonpath='{.data.ca\.crt}'` writes the file that
    `DEV_ENV_API_CA_FILE` names, so the v1 pod needs no mount and did not restart. A
    pin needs no controller and no new right (nothing reads the CA Secret to copy it),
    and the trust anchor changes only by a reviewed commit; a client that meets another
    CA refuses it (exit 3). Its cost is a re-pin when the CA changes: cert-manager
    renews it in 2035, or makes a new one if its Secret is lost in a rebuild. The
    ConfigMap's comment has the command, which reads the CA's CertificateRequest.
    If a second consumer of the CA arrives (the keeper's 8443, plan 03), revisit a
    controller that copies it, such as trust-manager.
- **Two `agent-run`s until cutover.** In the v1 pod, `agent-run` on the PATH stays
  v1's script until plan 05. The v2 binary runs from a build of this repo (`make
  build` puts it at `bin/agent-run`; the darwin build is
  `bin/agent-run-darwin-arm64`), and session pods get it in the agent image (B5).
- **Output.** Short aligned text by default, with no trailing spaces. `-o json`
  prints the API's own document: the session as last polled for a create, a
  `SessionList` for `list` and `reap`, the `Fleet` for `fleet`. `-o name` prints
  names only, for `-p` and `list`. Messages go to stderr as `agent-run: <sentence>`,
  with the API's status and code, and a 422's fields named by the flag that sets
  each one (`--timeout`, not `limits.timeout`).
- **Exit codes.** `0` done; `1` failed: the API refused the request, answered
  something unexpected, or the session failed; `2` usage error, nothing sent; `3`
  not authenticated or not allowed: no credentials, a 401 or 403, a refused token
  mint, or an untrusted certificate; `4` no such session; `5` try again later: a
  429, or the API unavailable or unreachable after the retries. Added
  2026-10-12 (DESIGN-021 amendment, #174, D-86): `6` unconfirmed: a one-shot
  request (`msg`, `canary create`, a `--once` read) was sent, got no confirmed
  answer and was not repeated; a message or create may have taken effect. A
  one-shot request exits `5` only when nothing was sent: no token could be had,
  the port-forward never came up, or the connection was never made (a refused
  or timed-out dial, or a name that did not resolve). A 429 to one exits `1`.

Rationale: the verbs, flags and defaults stay v1's, so every CLAUDE.md instruction
carries over (3.5). The CLI refuses what the API would refuse only where it can
use the API's own table, so the two cannot disagree, and it leaves the schema's
rules to the schema. The exit codes let an agent tell a command to fix (2) from a
wait (5) from a question for Tom (3).

**D-68 (2026-10-08, plan 02 step 12). Laptop access uses the existing kubeconfig,
with a token and port-forward owned by each `agent-run` invocation.**

- Outside a pod, with no explicit API URL, `agent-run` reads the pinned CA from
  `dev-agents/dev-env-api-ca`, mints a 600-second token for
  `dev-env-system/dev-env-human` with audience `dev-env-operator`, and opens a
  loopback-only port-forward to `dev-env-system/svc/dev-env-operator:8443`.
  Tokens stay in memory and refresh after five minutes when a command needs one.
- The connection goes to the forwarded loopback port, but TLS verifies
  `dev-env-operator.dev-env-system.svc.cluster.local` against the pinned CA.
  It never skips certificate verification. The tunnel does not use an HTTP proxy.
- `--kubeconfig` and `--context` select the cluster. The invocation captures its
  context once; CA reads, token requests, the port-forward and attach/detach exec
  use that same context. Existing API URL, token-file and CA-file settings keep
  their precedence, and in-pod discovery keeps its current path.
  A pod connection that discovers its API or identity automatically refuses
  kubeconfig/context selectors, so attach cannot look up a session in one
  cluster and exec into another. A fully explicit API URL and token may use a
  selected kubeconfig context; the caller must make those targets agree, and
  the pod's automatic CA is not used for that external endpoint.
- The forward ends and its process is reaped on success, failure or cancellation,
  including when an attached TUI ends. Startup and cleanup are bounded.
  Diagnostics never include minted tokens.
- An external CLI caller needs `kubectl`, a reachable admin kubeconfig and the binary. The
  kubeconfig supplies the Kubernetes identity for port-forward and exec;
  the short-lived human token supplies the operator API identity. No Claude or
  Codex login is copied to the laptop.

**Scope correction (Tom, 2026-10-08; Q-17).** This is an optional external CLI
path. Tom manages sessions through `agent-run` or asks agents to start them; a
web UI is another possible session-management client. A laptop kubeconfig and
an actual laptop test are not prerequisites for his current workflow or plan 02
acceptance. The external path has build and focused test coverage; an actual
external-machine run remains unverified. The current acceptance check uses
the existing in-cluster CLI identity. This changes neither Q-16's Claude Code
approval surface nor its capability-parity requirement.

### 3.6 agentd and the session pod

Boot sequence (each step idempotent, none fatal, all after `tini` starts):

1. Render config, as v1's `dev-init.sh` does today: link `CLAUDE.md`, register the
   MCP servers from `mcp.json`, assert the default model, install the subagent
   definitions, render Codex `config.toml` and `AGENTS.md`, set git identity and the
   credential helper, write the hw-ssh key. Codex standalone and `kubectl-cnpg` are
   baked into the image instead of downloaded at boot.
2. First boot: partial clone of the repo and `git worktree add` (D-15). Resume:
   reuse what is on the volume.
3. Start the agent in tmux session `agent`: `claude -p …` (task), `claude` (local),
   `claude --remote-control <id>` (remote), or the Codex equivalents. On a resume,
   add `--resume <session-id>` (Codex: `codex resume <id>`).
4. Every 60 s, report a heartbeat to the operator ([4.2](#42-idle-detection)).
5. Answer `agentd ctl status | rescue | prepare-restart | deliver`, which the
   operator runs with `pods/exec` in `dev-agents`.

**D-07. `tini` is PID 1 in every session pod.** v1's PID 1 is code-server, which
never reaps: on 2026-09-28 the pod held 2,970 zombie processes, and an un-reaped
Codex updater is why its self-updater had to be switched off.

**D-08. Commands go operator to pod by `kubectl exec`; status goes pod to operator
by heartbeat.** No session pod opens a listening port on the pod network, so no
in-pod auth scheme is needed and agent pods keep zero ingress. agentd's tool gateway
(8.1) listens on loopback only.

**D-40 (2026-10-06, plan 01 step 4). agentd reads its session from one environment
variable, and its config port keeps v1's layout.**

- **The session.** The operator sets `AGENTD_SESSION` on the pod's container: one JSON
  document with the session's `name` and the spec fields agentd needs (`repo`, `base`,
  `agent`, `mode`, `model`, `effort`, `prompt`, `limits`), under the spec's own field
  names. `AGENTD_SESSION_FILE`, when set, names a file with the same document instead.
  The types are in `internal/agentd/protocol`, which the operator imports; agentd
  ignores fields it does not know, so a newer operator can add some. Rationale: one
  variable needs no extra object per session and no API read from the pod, and
  `kubectl exec` (D-08) inherits it, so `agentd ctl` sees the same session. An
  environment string holds at most 128 KiB, so the API refuses a prompt over 64 KiB
  (`protocol.MaxPromptBytes`). agentd refuses a Claude model that is not a full id.
- **Pod settings** are environment variables whose defaults are v1's paths: the GitOps
  config at `/opt/dev-env/config` in v1's layout (`claude/CLAUDE.md`, `claude/mcp.json`,
  `claude/agent-*.md`, `codex/config.toml`, `codex/AGENTS.header.md`), so haynes-ops
  mounts the same ConfigMap content (D-14); the image's browsers at
  `/opt/dev-env/ms-playwright`; the shell profile at `/opt/dev-env/scripts/bashrc.sh`;
  the gh token at `/creds/gh_token` (D-13); `dev-env-shared` at `~/.shared` (D-22).
  `agentd.Settings` lists every one.
- **What the port of `dev-init.sh` changes.** The Codex standalone and `kubectl-cnpg`
  downloads and the helper links (`agent-run`, `declare-activity`, `pve`, `hw-ssh`,
  `claude-login-check`) are gone: the image bakes them in. The workspace README is gone
  with code-server. Playwright's browser revisions are linked from the image instead of
  copied, because every session has a new volume and the browsers are about 670 MB;
  the small `.links` registry files are copied. `${VAR}` is expanded inside decoded
  JSON strings, not over the JSON text, so a value cannot break a spec. The MCP loop
  removes a server only when it is registered, and removes a server that has left
  `mcp.json`, from the list agentd keeps in `~/.agentd/mcp-managed.json`. The default
  model in `settings.json` is `DEV_ENV_CLAUDE_MODEL`, else the session's own model, so
  agentd's code names no model. agentd also links the repo's Claude memory to
  `~/.shared/memory/<key>`, keyed by the clone's path as the CLI does. The commit
  email is the bot's with its App user id (`304655321+haynes-dev-bot[bot]@…`), the form
  GitHub links to the account; v1 leaves the id out. `safe.directory` covers `~/work/*`
  as well as `~/repos/*`, because git checks a linked worktree by its own path. Each
  `claude` and `git` call of the config steps has a 30-second limit that kills the
  call's whole process group, so a stalled CLI is a warning, not a stuck boot.
- **Seeding** (6.2): `hasCompletedOnboarding`, and `hasTrustDialogAccepted` and
  `hasCompletedProjectOnboarding` for the worktree and the clone. Checked on
  2026-10-06 with CLI 2.1.292: a cold TUI with those keys opens at its prompt, with no
  theme, security or trust prompt. `oauthAccount` (the account and organization uuids)
  comes from the file `AGENTD_OAUTH_ACCOUNT_FILE` names; plan 03 points that at the
  keeper's Secret. Task mode on the static token needs no `oauthAccount`.

**D-41 (2026-10-06, plan 01 step 4). agentd's heartbeat is
`POST /v1/sessions/{name}/heartbeat`.**

- Every 60 s, once right after boot, and as soon as a task's result appears, agentd
  posts its status as JSON (`protocol.Status`): the boot phase and the steps that
  warned or failed, the worktree's branch and head, the agent's state, the task's
  result and V-16's cost record. It authenticates with the pod's projected
  ServiceAccount token for the audience `dev-env-operator`, read from
  `AGENTD_API_TOKEN_FILE` at every beat because the kubelet rotates it. The operator
  checks that the token's bound pod is the session's, as for `/outcome` (3.4), and
  copies the status into `status.agent` and `status.usage`.
- `agentd ctl status` prints the same document, built by the same code, so the exec
  path (D-08) and the heartbeat never disagree.
- Slow-boot status (#277, 2026-10-30): during admission, rendering, private
  catalog bootstrap and repo preparation, every session sends a boot heartbeat
  at most once every 10 s. The existing `boot=booting`, `agent.state=pending`
  and `agent.error` text carry the current step, including repository/project
  counts; the operator maps that text to `status.agent.message`. The private
  boot record retains that step for `ctl status`. Login and previous-launch
  state are evaluated only after the agent step completes;
  remote entry status stays `starting` during boot. The first launch's known
  conversation ID and the saved task result remain in boot heartbeats: the
  operator replaces `status.agent`, and private history reads its conversation
  ID even if the executor ends during boot. A first boot invents neither field.
  No API schema change.
- The base URL is `AGENTD_API_URL`; `AGENTD_API_CA_FILE` adds the CA that signed the
  API's certificate. With no URL, heartbeats are off and agentd says so once. A failed
  heartbeat never touches the agent (D-01). agentd logs the first failure, every tenth
  after it, and the recovery.
- Rationale: D-08 asks for a heartbeat, but the API had no route for it. A route per
  session keeps the same TokenReview check as `/outcome`, and agents still need no
  RBAC in `dev-agents` (6.11). Plan 01 step 3 builds the operator's side.

**D-42 (2026-10-06, plan 01 step 4). A task runs once, under `agentd run-agent` in
tmux session `agent`.**

- agentd writes `~/.agentd/launch.json` (mode 0600: the command, the prompt, the
  worktree, the limits and a new conversation id) and starts
  `tmux new-session -d -s agent -c <worktree> agentd run-agent --launch <file>`. The
  pane runs `claude --model <id> [--effort <level>] --dangerously-skip-permissions
  --session-id <uuid> [--max-turns <n>] --append-system-prompt <v1's guard>
  --output-format stream-json --verbose -p`, with the prompt on stdin, so no prompt
  passes through a shell or a command line. Checked on 2026-10-06 with CLI 2.1.292: a
  one-turn Haiku task read its prompt from stdin, used the given session id, and its
  result event carried the cost and token counts.
- run-agent writes a readable log to the pane and to `~/work/<name>.log` (v1's path),
  keeps the raw events in `~/.agentd/task-events.jsonl` (a line over 16 MiB ends the
  parsing, and the rest is kept unparsed, so the CLI never blocks on a full pipe), and
  when the CLI exits writes
  `~/.agentd/task-result.json`: the exit code, whether `limits.timeout` stopped it,
  the result's subtype and turn count, and the cost record. At `limits.timeout` it
  sends SIGTERM, then SIGKILL to the CLI's process group 30 s later.
  `limits.maxTurns` becomes `--max-turns`.
- **A task starts once per volume.** If `launch.json` exists and no result does (a
  container restart mid-task), agentd reports the agent `interrupted` and does not
  start it again: a second run of the same prompt could open a second PR. Resuming
  the conversation (`--resume <conversation id>`) is plan 02's. *Built (plan 02 step
  4, D-58):* every later boot resumes the conversation in the TUI instead, and the
  prompt still never runs again.
- **The pod's SIGTERM reaches the CLI** (6.7, S-6). run-agent records the CLI's pid
  and its start time in `~/.agentd/agent.pid`. On its own SIGTERM, agentd sends
  SIGTERM to that pid and waits up to 30 s for it to exit. The pid comes from agentd's
  own record rather than `sessions/<pid>.json`, because agentd started the CLI; the
  start time keeps a reused pid from being signalled. The pod's termination grace
  period must be longer than 30 s (plan 01 step 2).
- **Plan credentials only** (V-05). agentd refuses to start a task without
  `CLAUDE_CODE_OAUTH_TOKEN`, and removes `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`
  and the four variables of 6.2 from the agent's environment.
- **A fresh GitHub token on every call.** A minted token lasts 60 minutes and the
  keeper re-mints it every 40 (D-13), so a `GH_TOKEN` copied when the CLI starts can
  die mid-task and, because gh prefers it, break the task's last `gh pr create`.
  agentd removes `GH_TOKEN` from the agent's environment and writes `~/.local/bin/gh`,
  a wrapper that reads `/creds/gh_token` on every call and runs the image's gh
  (`~/.local/bin` leads the image's PATH). git's credential helper already reads the
  file each time (D-40). v1 exported the token once per shell.
- Not in plan 01: `local` and `remote` modes (plans 02 and 03), Codex task pods
  (plan 04, which S-3 unblocked on 2026-10-06), opencode (plan 09), and V-04's
  one-turn pre-flight with a fallback model (plan 10). For a task, the CLI's own
  `--fallback-model` may do that job; plan 10 decides.

**D-43 (2026-10-06, plan 01 step 4). `agentd ctl rescue` commits through a copy of
the index and prints the refs origin lacks.**

The operator calls the image's `/usr/local/bin/agentd` by absolute path when it
asks for a rescue report to decide whether the volume can be deleted. The new
agentd calls the image's `/usr/bin/git` by absolute path and disables fsmonitor
and hooks. Older hold pods and running sessions keep using their own agentd,
which finds Git through `PATH` until the pod uses an image with the new agentd.

Full Git isolation for ordinary rescue needs a follow-up design. Git still reads
system, user and repository configuration and can start programs from the
session volume through filters, credential helpers and transport. The bound
Codex stop rescue is the precedent for a restricted environment. Clearing that
configuration and narrowing `PATH` for ordinary rescue can lose commit identity,
fetch credentials, `insteadOf` rewrites, `safe.directory`, and LFS filters. Losing
a global excludes file can put a repository over the 50 MiB untracked limit.

- It keeps v1's rules (D-10 step 1). In every clone under `~/repos`, each worktree's
  tracked edits and untracked files go to `rescue/<worktree>-<stamp>` (UTC
  `YYYYMMDD-HHMM`; a second rescue in the same minute adds `-2`), gitignored files
  excluded. A detached HEAD whose commit is on no ref is anchored on such a branch.
  A worktree with a merge or rebase in progress, an untracked nested repo, or more
  than 50 MiB untracked is refused. So is one with a submodule that holds work of its
  own: drifted from its recorded commit, with uncommitted changes or a stash, or with
  a branch, tag or HEAD commit its origin lacks. That work lives in the submodule's
  own repo, which neither the rescue commit (it records only the gitlink) nor the
  ref list reaches. A clean submodule passes. A refusal keeps the volume and blocks
  archive (D-10), so a human decides.
- One change from v1. v1 switched the worktree onto the rescue branch, because the
  worktree was about to be removed. A v2 session can be resumed after its rescue
  (4.5), so agentd copies the worktree's index, runs `git add -A` against the copy,
  and makes the commit with `commit-tree` and `update-ref`. The worktree, its index
  and its branch stay as they were, and no hook runs (v1's `--no-verify`). `git
  status` runs with `--no-optional-locks`, so a rescue never takes a running agent's
  index lock.
- Then agentd fetches origin (60 s limit; it moves or prunes no local branch or tag,
  whatever the clone's configured refspecs, DESIGN-006) and lists every local branch, tag and stash
  entry whose commits origin's refs lack (`unpushedRefs`). Stash entries are named
  `stash@{n}`: only the newest has a ref, so step 5 gives each a ref of its own before
  it bundles. That is D-10 step 4's
  list: step 5's bundle must cover it, and the operator records it in status.
  `cleanAndPushed` is D-10's proof that no bundle is needed: every repo fetched,
  every worktree clean, no such ref. A failed fetch keeps the list (stale remote refs
  only make it longer) but voids the proof.
- The report is JSON on stdout (`protocol.RescueReport`). The exit code is 0 when
  every worktree is clean or rescued and 1 otherwise; either way the operator can
  mark `rescueFailed` from the report. One rescue runs at a time in a pod.
- Step 5 extends the same command: it writes `rescue/<id>/<stamp>.bundle` and its
  manifest on the shared volume from `unpushedRefs`, with the report's stamp. In a
  partial clone, objects that origin already has stay out of the bundle; step 5
  checks `git bundle create` on a `blob:none` clone. D-48 records what it writes.

**D-48 (2026-10-06, plan 01 step 5). `agentd ctl rescue` writes D-10's bundle, one
per clone, into a directory per rescue on the shared volume, and checks it there.**

- **Where.** `~/.shared/rescue/<session>/<stamp>/` holds `<clone>.bundle` for each
  clone under `~/repos` that has unpushed refs, then `manifest.json`, written last.
  A second rescue in the same minute gets `<stamp>-2`. This refines D-10 step 2's
  `rescue/<id>/<stamp>.bundle`: a session can hold more than one clone, and git
  bundles one repository each. Paths in the report and the manifest are relative to
  the shared volume's root (`rescue/<session>/<stamp>/manifest.json`), so they mean
  the same in every pod. Directories are mode 0700 and files 0600; the bundles hold
  untracked files, which can hold secrets, and they never leave the cluster (D-10).
- **What.** Exactly the clone's `unpushedRefs` (D-43), under their own names. A
  stash entry becomes `refs/agentd-rescue/stash/<n>`: agentd creates those refs for
  the bundle and deletes them after. The bundle is thin against
  `refs/remotes/origin/HEAD`, origin's default branch, rather than every origin ref:
  a pushed feature branch is often deleted after its merge, and a bundle that needed
  its commits could no longer be restored. A clone without `origin/HEAD` is bundled
  against every origin ref. In a partial clone, git fetches any blob the bundle needs
  that the clone never downloaded (a ref built on a fetched branch, say) while it
  writes the bundle; with origin unreachable that bundle fails, and so does the
  rescue. A ref that moves between the list and the bundle fails the check below,
  so a bundle never claims a commit it does not hold.
- **Checks, before the report says `ok`.** git writes the bundle on the session
  volume first. `git bundle verify` passes in the clone (the format, and the
  prerequisites the clone has), and `git bundle list-heads` names exactly the refs
  it should, at the listed commits. agentd copies it to the shared volume through a
  temporary file, syncs the file and its directory, reads it back and compares the
  size and SHA-256, and runs both checks again on the shared copy. The manifest
  (`protocol.RescueManifest`: the session, the stamp, each clone's path, origin's URL
  without credentials, and its bundle's file, SHA-256, size, base and refs) is
  written the same way and read back byte for byte. It is written even when a bundle
  failed, with `complete: false`; a directory without one is a rescue that did not
  finish. Any failure makes the report not `ok`, which D-10 turns into
  `rescueFailed`.
- **The shared volume must be mounted.** `~/.shared` must be a filesystem of its own
  (its device differs from `$HOME`'s). A plain directory there would put the bundle
  on the session volume, which archive deletes, so the rescue fails instead.
- **A clean rescue writes nothing to the shared volume.** When every clone is clean
  and pushed there is nothing to bundle, so `cleanAndPushed` is the proof, and a
  CephFS outage does not fail it.
- **`--stop-agent`**, which the operator passes before it deletes a pod (D-51).
  Before the rescue, agentd
  sends SIGTERM to the CLI that run-agent recorded, waits the 30 s grace, then
  SIGKILLs whatever is left of the CLI's process group: the CLI, or a background
  command it started. run-agent is outside that group and still writes the task's
  result. The report's `agent` says whether the CLI was running, was killed, or
  still runs. Then nothing writes to the worktree between the rescue and the end of
  the pod. A background process the CLI left behind after it had already exited is
  out of reach: run-agent removes `agent.pid` when the CLI exits.
- **Restore** (`agent-run rescue restore`, plan 02): clone origin, `git bundle
  verify`, then `git fetch <bundle> 'refs/*:refs/rescued/*'`. The tests restore an
  uncommitted file this way, after origin has moved on, and a ref whose branch origin
  deleted, from a `blob:none` clone with origin gone.
- Listing, pruning and restoring the bundles: D-67, with plan 02's
  `rescue list|restore`.

The agent runs with no approval prompts (D-23). Pod spec, inherited from v1 where
the lesson still applies: non-root uid 1000,
read-only root filesystem, all capabilities dropped, `RuntimeDefault` seccomp,
`ndots:1` (the DNS allowlist refuses search-expanded names),
`XDG_RUNTIME_DIR=/dev/shm/run-1000` (Claude refuses a group-writable socket dir),
and the `not-ready`/`unreachable` tolerations at 3600 s (an RWO volume cannot
re-attach until the old node lets go, so early eviction never helps).

**D-44 (2026-10-06, plan 01 step 2). The operator builds one bare pod and one volume
per session from `dev-env-templates`, and never changes either after create.**

- **The templates.** The ConfigMap `dev-env-templates` lives in `dev-env-system` under
  the key `templates.yaml`. It holds `image` (pinned by digest, or refused); `sizes`
  (S, M and L, each with CPU and memory requests and limits, a CPU limit required; a
  class may name its own `storageClassName`, which is how the S-8 rule moves L);
  `home` (`storageClassName`, `size`); `sharedClaim`; `env` and `mounts` for every
  pod (ConfigMaps or Secrets, mounted read-only); `claude.staticToken`, the Secret key
  of 6.1; `defaultProfile`; and `profiles`, each with `env`, `envFrom`, `mounts` and
  `labels`. The parse is strict. An unknown or repeated field, a missing class, a
  mount over a path the operator mounts, or an `env` entry that names a variable the
  operator sets or 6.2 forbids leaves new sessions Pending with the reason. Running
  pods are not affected. An `envFrom` source cannot be checked, because the operator
  reads no Secrets, so the rule for it is written here: a Secret or ConfigMap in a
  profile's `envFrom` holds no `CLAUDE_CODE_OAUTH_TOKEN`, none of 6.2's four
  variables, and none of the operator's own (`HOME`, `XDG_RUNTIME_DIR`,
  `DEV_ENV_CPU_LIMIT`, `AGENTD_*`). What backs the rule up: the operator sets each of
  its own variables in the container's `env` in every pod, empty when unused, and
  Kubernetes ranks `env` above `envFrom`; agentd removes 6.2's four before it starts
  the CLI (D-42). The static token outside task and local mode is the gap: the
  operator leaves it out there rather than set it empty, because an empty variable is
  not an unset one to every program. Until plan 03's agentd unsets it in remote mode
  (6.2), only the written rule keeps it out of a remote pod.
  `internal/templates/testdata/templates.yaml` is the shape haynes-ops ships. The
  revision is a hash of the parsed content, prefixed with the image tag
  (`2.0.3-1a2b3c4d5e`), so a comment or a reordered key is not a new revision.
- **Design, not data.** Placement (D-20), the PriorityClass and ServiceAccount
  (`dev-env-agent`), the security settings above, the operator's own volumes and the
  grace period are code. No template can put a session on a control-plane node or
  run it as root.
- **The pod** is named after the session and has one container, `agent`.
  `restartPolicy: Always`: a crashed agentd restarts in place, in the same pod with the
  same UID. **No probes**: a liveness probe would restart the agent under load, which
  5.1 forbids, and readiness gates nothing on a pod with no Service.
  `terminationGracePeriodSeconds: 60`: agentd forwards SIGTERM to the CLI and waits
  up to 30 s for it (D-42), while the CLI flushes its transcript and archives its
  Remote Control entry (S-6). Rescue runs by exec before a pod is deleted, so the
  grace covers the shutdown only. Volumes: the session's claim at `/home/dev`,
  `dev-env-shared` at `/home/dev/.shared`, `/tmp` (emptyDir, 8Gi), the grants tmpfs
  at `/run/dev-env/grants` (emptyDir, Memory, 16Mi; D-63), a projected token
  for the audience `dev-env-operator` at `/var/run/secrets/dev-env/token` (D-05,
  agentd's default for `AGENTD_API_TOKEN_FILE`, D-41), then the templates' mounts. The
  environment: `HOME`, `XDG_RUNTIME_DIR`, `DEV_ENV_CPU_LIMIT` (7.2, the limit rounded
  up to whole CPUs), `AGENTD_SESSION` (D-40) with `AGENTD_SESSION_FILE` set empty,
  `AGENTD_API_URL` from the operator's `--api-url` flag (empty until plan 01 step 3
  serves the API, which keeps heartbeats off), `AGENTD_API_TOKEN_FILE`,
  `DEV_ENV_GRANTS_DIR`, `KUBECONFIG`, and downward-API `DEV_ENV_POD_UID` and
  `POD_NAMESPACE` for grant installation and the baseline context (D-63),
  `CLAUDE_CODE_OAUTH_TOKEN` from the static token's Secret for Claude task
  and local sessions only, then the templates' env (`AGENTD_API_CA_FILE` among it,
  with the CA's mount). The operator checks the session document with agentd's own rules first, so a
  session agentd would refuse (a prompt over 64 KiB, say) is `Failed` and gets no pod.
- **Labels.** `app.kubernetes.io/name: dev-env-session`, and under
  `dev-env.haynesops.com/`: `session`, `agent`, `mode`, `size`, `profile` (the resolved
  one), `lane` for a summoned session, and `revision` on the pod only. `repo` and
  `caller` are annotations, because either can be longer than a label value. A profile
  may add labels for the egress tiers and standing grants, but never these keys.
  `api/v1alpha1/labels.go` names them for every client.
- **The volume** is `home-<session>`: RWO, `home.size`, on the class's storage class.
- **Ownership and writes.** Pod and volume each carry one owner reference, to the
  session as controller (D-03). The operator creates them when they are missing and
  otherwise only reads them: it never updates or deletes a pod or a volume. A
  template change marks a running session `Outdated` (a condition) and changes
  nothing else; plan 04's drain acts on it (5.2: only at an idle moment, and an
  agent reporting `waiting` is not a drain moment, 2026-11-04 note). A pod that is gone is replaced on the same
  volume, so a preempted session resumes (D-20). A pod that ended, for example by
  eviction, is kept and the session is `Failed`. A pod or volume with the session's
  name that the session does not control is left alone and reported.
- **Status.** `phase` (Pending, Running, Suspended or Failed so far), `pending` (the
  scheduler's reason, else the container's waiting reason), `podName`, `nodeName`,
  `revision` (the pod's, not the templates'), and the conditions `PodReady` and
  `Outdated`.
  *2026-11-05 note (haynes-ops#4663):* a reconcile that finds nothing changed
  writes no status. A condition keeps its `lastTransitionTime` while its status
  stays the same, whichever rule sets it. On 2026-11-04 protected private
  Sessions (254 of them) that wanted their pod gone lost `RemovalBlocked` and
  got it back with a new time on every reconcile. So every reconcile wrote the
  status, and each write queued the next reconcile. What made the loop sustain
  itself is not identified. The leading inference is that once a reconcile took
  more than a second to come round, each write changed the stored object. The
  operator sent about 155 status writes a second for 13 hours, and that storm
  ended when etcd hit its quota; earlier storms ended when the operator
  restarted. `TestReconcileOfAnUnchangedSessionWritesNoStatus`
  holds the retained private states (retention pending, task compute
  reclaimed, preservation unknown, HOME expired) and the legacy rescue path to
  no write once steady. The operator's client-side API limit
  (`--kube-api-qps`, `--kube-api-burst`) is off by default, as in
  controller-runtime. The measured normal rate is about 1 to 1.7 requests a
  second, but startup resync and rescue bursts were not measured, so an
  install opts in, for example with `--kube-api-qps=20 --kube-api-burst=40`
  (per resource kind).
- **Reach.** The operator's cache holds `dev-agents` and the one templates ConfigMap.
  Its RBAC (6.11) gains `get`, `list` and `watch` on that ConfigMap by `resourceNames`
  in `dev-env-system` (the cache lists and watches it with a `metadata.name` field
  selector, which RBAC authorizes by name), and `update` on `agentsessions/finalizers`
  for clusters that enforce owner-reference permissions.

Rationale: a bare pod is what D-03 and Q-01 chose, and a pod that is never written
after create cannot be restarted by an operator release or a template change. Every
input is in the cluster, so a fresh operator computes the same status (5.1).

**D-49 (2026-10-06, plan 01 step 8.8a). The session config is four ConfigMaps in
`dev-agents`: v2 copies of v1's files, a new `CLAUDE.md`, and Codex's requirements in
a ConfigMap of their own.**

- **Where.** haynes-ops `kubernetes/main/apps/dev-env-system/session-config/`, the
  Flux Kustomization `dev-env-session-config`. It builds the four ConfigMaps in
  `dev-agents` with fixed names, because `dev-env-templates` names them, and has no
  `postBuild.substitute`, so `mcp.json`'s `${VAR}` placeholders reach agentd as
  written (D-40). The files are copies of v1's `apps/dev/dev-env/app/resources/**`,
  never references to them: an edit there restarts the v1 pod.
- **What each key holds.**

  | ConfigMap | Mounted at | Key | Content |
  |---|---|---|---|
  | `dev-env-config-claude` | `/opt/dev-env/config/claude` | `CLAUDE.md` | New: the session pod's rules, below. |
  | | | `mcp.json` | v1's, byte for byte: the same ten servers and placeholders. |
  | | | `agent-opus-worker.md`, `agent-sonnet-worker.md` | v1's name, description, model and effort. The body says "a dev-env v2 session pod", and the `# dev-env-managed` comment (agentd's marker) names agentd and the v2 path. |
  | `dev-env-config-codex` | `/opt/dev-env/config/codex` | `config.toml` | v1's settings unchanged: `gpt-6-astra` at `max`, approval `never`, sandbox `danger-full-access`, the `CLAUDE.md` fallback, a 128 KiB doc cap, `save-all` history. The comments name agentd. |
  | | | `AGENTS.header.md` | v1's preamble for a session pod: other sessions are other pods (`agent-run msg`), the phone is the codex hub's (plan 04), the sandbox is pinned, no `codex login` in a session pod, and the v2 path of `mcp.json`. |
  | `dev-env-codex-requirements` (new) | `/etc/codex` | `requirements.toml` | v1's, unchanged: approval `never` only; sandbox `read-only` or `danger-full-access`. |
  | `dev-env-scripts` | `/opt/dev-env/scripts`, mode 0555 | `bashrc.sh` | `PATH` with `~/.local/bin` first, and no `GH_TOKEN` export (below). |

- **`requirements.toml` still applies.** bubblewrap cannot run in a session pod. The
  pod's settings are v1's (`internal/controller/pod.go`: RuntimeDefault seccomp, all
  capabilities dropped, no privilege escalation, uid 1000), and in the v1 pod on
  2026-10-06 `codex sandbox linux -- true` failed with "No permissions to create a new
  namespace" while `user.max_user_namespaces` was 11255. So the seccomp profile
  refuses it, not the kernel, and Pod Security `restricted` on `dev-agents` loosens
  nothing. A workspace-write sandbox would fail every command and turn it into an
  approval, against D-23. The floor stays.
- **Its mount.** `dev-env-templates`' top-level `mounts` put
  `dev-env-codex-requirements` at `/etc/codex`, the system path Codex reads, in every
  pod: every image carries Codex, and any agent can start it. It has a ConfigMap of
  its own because a template mount takes a whole ConfigMap as a directory (D-44 has no
  `items` or `subPath`), and `dev-env-config-codex` at `/etc/codex` would make its
  `config.toml` Codex's system config layer. A directory mount also sees ConfigMap
  updates, which v1's `subPath` mount never does. The operator's code does not change.
  The other option was to bake the file into the agent image, which ties the floor to
  the image's `CODEX_VERSION` (codex 0.153.4 refused a set without `read-only`). It was
  not taken: it moves a GitOps policy into an image release, and the image pin and
  this ConfigMap both live in haynes-ops, so a Codex bump that needs a new floor
  changes both in one PR.
- **The v2 `CLAUDE.md`** is v1's global file rewritten for a pod that runs one session.
  Commands a later plan delivers are marked with that plan, and the haynes-ops PR that
  deploys each plan updates the file.
  - **Dropped, because only the v1 pod has them:** the Max login check and renewal from
    inside the pod (the keeper is the sole owner, D-11; renewal moves to the console,
    plan 03); the post-ready standby and its circuit breaker (the operator keeps the
    standby, 6.7); the worktree sweeper, `prune` and `sweep` (rescue and the reaper,
    D-10); the pod-level Codex daemon (the codex hub, D-12); the tool-auth rows for
    hw-ssh, PiKVM and the Proxmox operator token (grants only, Q-07, plan 07), for
    GCP (not mounted in a session pod) and for Codex's self-refreshing `auth.json`;
    v1's `agent-run` modes and their traps (`both` stripping the static token, the
    `tmux send-keys` hand-off, `capture-pane` checks, `attach`); the default-deny
    allowlist; the PVC notes (`~/.cache/dev-env`, one shared home, `/proc/1/environ`);
    and the held-draft rule for this config itself, which restarts nothing.
  - **Kept, adapted where v2 differs:** the ground rules (worktree per task, GitOps
    strictly with the Flux-suspend trap, never push to main but merge your own PRs,
    finish work in flight, the PR reviewer, questions one at a time with the held-draft
    exception now for PRs that restart the v1 pod), the secrets rule, the MCP servers
    and their usage rules, declare-activity, the CPU budget (now sized to
    `DEV_ENV_CPU_LIMIT`, 7.2), the model policy with ids, effort and the stale-id
    tripwire, the coordinator rule, the subagent dispatch rules, the quota wall, and
    the `codex exec` stdin trap.
  - **New:** one pod per session (agentd under `tini`, `AGENTD_SESSION`, workers only,
    the size class, the read-only root and the 8Gi `/tmp`, no ingress, no approval
    prompts, messages across pods); the session's own volume, partial clone and
    worktree, and `~/.shared`; suspend, rescue, resume, drain and archive (D-09, D-10,
    D-42, D-43, D-48); `agent-run` v2 with the plan each command ships in; Kubernetes access
    as `dev-env-agent` under the guard, nothing in the three dev-env namespaces, and
    more only by grant (D-19, D-25); the egress tiers (D-24); and the credentials a
    profile carries (D-18).
- **`bashrc.sh` drops v1's `GH_TOKEN` export.** agentd's gh wrapper and git's
  credential helper read `/creds/gh_token` at every call (D-42). An exported token is
  inherited by every process started from that shell and dies with its 60-minute
  mint. Checked in the v1 pod on 2026-10-06: a Claude Code Bash tool shell carries the
  `GH_TOKEN` the CLI started with, not bashrc's, and `gh api /rate_limit` with it
  answered "Bad credentials" while the file's token worked.
- **How an edit reaches sessions.** Nothing restarts. No Reloader watches these
  ConfigMaps, and the revision (D-04) hashes only `dev-env-templates`, so an edit marks
  no session `Outdated`. The kubelet refreshes the mounted files in a minute or two.
  Then `CLAUDE.md`, which agentd links, reaches the next Claude session started in the
  pod, `bashrc.sh` the next shell, and `requirements.toml` the next Codex session. The
  subagents, the MCP registration, `config.toml` and `AGENTS.md` change at the pod's
  next boot: a new session, a resume or a drain.
- **Two copies until cutover.** The v1 pod keeps reading v1's files. Until plan 05
  retires them, a change to a rule both pods share, or to the MCP list, goes into both:
  the v2 copy in an ordinary PR, v1's as a held draft.

**D-53 (2026-10-06, KICKOFF B5). The agent image `ghcr.io/thaynes43/dev-env:2.x.y` is
built from `images/agent/Dockerfile` and published from a release tag by its own
workflow, `publish-agent.yml`.**

- **The image** is a copy of v1's Dockerfile with `tini`, agentd, `agent-run`, the
  Codex standalone and `kubectl-cnpg` baked in (v1 installed the last two at boot),
  `pve` and `hw-ssh` (v1's scripts, byte for byte, in `images/agent/tools/`), and no
  code-server and no `github-app-token.sh`. It is multi-stage: a Go stage runs `make
  build` on the repo's Go sources, and the Debian/Node final stage copies `agentd` and
  `agent-run` in last, so a Go change rebuilds two layers. Every version is an
  `ARG ..._VERSION` under a `# renovate:` annotation, the same shape as v1's, so
  B4's Dockerfile manager tracks them. No model id is written in the image: agentd
  takes the default from `DEV_ENV_CLAUDE_MODEL`, which the templates set (D-44).
- **PID 1 and the entrypoint.** `ENTRYPOINT [tini, --, agentd]`, `CMD [run]`. The
  operator's container sets no command (D-44), so the pod runs `agentd run`. No `-g`:
  agentd forwards SIGTERM to the CLI and waits for its own shutdown (D-42), and a
  group signal would reach the CLI first.
- **Where things are.** The user is `dev`, uid 1000, `HOME=/home/dev` (the session
  volume mounts over it). Binaries are in `/usr/local/bin` (`gh` there too, which
  agentd's wrapper in `~/.local/bin` shadows). Codex's install tree is
  `/opt/dev-env/codex`, outside `CODEX_HOME`, so the volume cannot hide it, and `codex`
  is a symlink on PATH. The browsers stay staged at `/opt/dev-env/ms-playwright`.
  `/opt/dev-env/config`, `/opt/dev-env/scripts` and `/etc/codex` are the ConfigMap
  mounts of D-49; the image ships nothing at them.
- **The build runs in CI only** (3.2 GB on disk, measured in CI). `ci.yml`'s `image-agent` job builds it
  on PRs that touch `images/agent/**`, loads it, runs `images/agent/smoke-test.sh`
  (v1's toolchain test run as uid 1000 on a read-only root with no network, plus the
  default entrypoint, agentd's and agent-run's stamped commit, Codex's location, the
  absence of code-server, and a zombie-reaping check under tini), and never pushes.
- **Publish trigger: a release tag, not main.** The image's tag is the repo's release
  version (section 10), and only release-please knows it. A push to main knows a
  commit; publishing there would need a `sha-` tag or `latest`, and B5 publishes
  `2.x.y` only. `publish-agent.yml` runs on a push of `v2.<n>.<n>` and on
  `workflow_dispatch` on a tag ref; the job is skipped on any branch, requires the
  tagged commit to be reachable from main, and refuses a tag that is not `v2.x.y`.
  It pushes `dev-env:<x.y.z>` (no `v`), never `latest`, and never an existing tag: a
  run for a tag whose image exists builds nothing and only signs it if unsigned. It
  builds and smoke-tests first and pushes the image that passed, then signs the
  digest keyless (cosign v3.1.3, as publish.yml and v1) and runs `cosign verify` with
  the identity `publish-agent.yml@refs/tags/v2.x.y`. `packages: write` and
  `id-token: write` are on that one job. The operator image stays on publish.yml
  from main, as `sha-<short>` (B3).
- **Kyverno.** The signature's subject ends `@refs/tags/v2.x.y`, which
  `verify-dev-env-v2` (`...workflows/*@refs/heads/main`) does not match. The paired
  haynes-ops change (#3478, merged 2026-10-07) splits the rule's `verifyImages` by image: the operator keeps the
  main subject, and `dev-env:2.*` gets `.../workflows/publish-agent.yml@refs/tags/v2.*`.
  Both rules are still Audit and still unverifying (haynes-ops #3092).
- **The first `2.0.0`.** release-please opens the release PR, and merging it tags
  `v2.0.0`. Until the repo setting "Allow GitHub Actions to create and approve pull
  requests" is on (laptop handoff part 1, step 5), release-please fails on main and
  there is no release PR and no tag, so no agent image. Until the release App secret
  exists, release-please creates the tag with `GITHUB_TOKEN`, and GitHub starts no
  workflow for it: run `gh workflow run publish-agent.yml --ref v2.0.0` by hand. The
  GHCR grant (Write for this repo on the `dev-env` package) must also exist, or the
  push fails with 403.
- **Not decided here.** Tagging the operator image `2.x.y` as well (section 10 says
  both images take the release version) is not part of B5: the operator is pinned by
  `sha-<short>`, and the operator HelmRelease (KICKOFF 8.9, haynes-ops #3497) runs
  `dev-env-operator:sha-8b388b2` as deployed. A retag needs no rebuild, so it can
  follow if that pin ever moves to the release version.

**D-58 (2026-10-07, plan 02 step 4). A local session runs Claude's TUI in tmux, and
every later boot of a volume resumes the session's conversation in the TUI. A
task's prompt still runs once.**

- **Local mode.** The API serves `mode: local` for Claude. On a volume's first boot,
  agentd runs `claude --model <id> [--effort <level>] --dangerously-skip-permissions
  --session-id <uuid> --append-system-prompt <guard>` in tmux session `agent`, with
  no prompt. The guard is v1's task guard without the task's ending: "open a PR when
  the work is ready". A local session runs on the static token, as a task does
  (6.1), so it has no Remote Control (plan 03).
- **Resume on boot.** `~/.agentd/launch.json` is the session's first launch and
  holds its conversation id. A later boot finds it: a resume after a suspend, a
  drain (plan 04), or a container restart. agentd then starts `claude --resume <id>`
  as a TUI, with the session's model and effort and the mode's guard. It writes
  that launch to `resume.json` and leaves `launch.json` as it was. So a task's `-p`
  never runs twice (D-42 holds), and a task session comes back as an interactive
  session on its own conversation: Tom attaches, or a message reaches it (D-16). A
  first launch without a conversation id cannot be resumed; the boot fails and says
  so.
- **The TUI under run-agent.** `agentd run-agent` runs a TUI launch on the pane's
  terminal: the CLI's stdin, stdout and stderr are the pane's, and its process
  group becomes the terminal's foreground group (a background group that reads the
  terminal is stopped by SIGTTIN). run-agent still records the CLI's pid in
  `agent.pid`, so the pod's SIGTERM (D-42) and the rescue's `--stop-agent` (D-48)
  reach it. It forwards the signals it gets, and records the exit in
  `tui-exit.json`. Nothing on a TUI's screen is logged; the task log gets one line
  when the TUI starts and one when it exits.
- **Status.** This boot's TUI is `busy` while its process runs and `exited` once it
  has recorded its exit. How the first launch's task ended stays in
  `status.agent.task`. Step 5's idle detection refines `busy` with Claude's own
  status. A resumed task session is therefore unfinished again (D-46): it counts
  against its parent's four children for that canonical agent, and a create that repeats its idempotency key
  finds it. That is meant: it is a live session again, holding a pod and a
  conversation someone resumed.
- **No dialog in a cold home.** A TUI started with `--dangerously-skip-permissions`
  opens on a "Bypass Permissions mode" warning whose default is "No, exit" (checked
  with CLI 2.1.292 on 2026-10-07). Nobody is attached to answer it, and a message
  pasted into the pane would answer it. So agentd's render sets
  `skipDangerousModePermissionPrompt: true` in `settings.json`, beside the model
  (D-40). With that key set, the same check opened at the prompt.
- **`agentd ctl prepare-restart`** prints what the next boot resumes
  (`protocol.RestartReport`: the conversation in `launch.json`), then stops the CLI
  as the pod's SIGTERM would. The record is already on the volume, so plan 04's
  drain needs nothing more from agentd.
- **attach and detach** (3.5). `agent-run attach <name>` asks the API whether the
  session is Running. If it is, agent-run runs `kubectl exec -it -n dev-agents <name> -c agent
  -- env TERM=<$TERM> tmux attach-session -t agent` with the caller's own Kubernetes
  rights. `agent-run detach <name>` runs `tmux detach-client -s agent` there. They
  are for Tom: from the v1 pod (its ServiceAccount has exec in `dev-agents`), the
  workbench, a laptop (step 12) or a `workbench`-profile session (the account has exec,
  and the operator sets `DEV_ENV_WORKBENCH=1`). Other agents have no exec there (D-19), so inside a
  session pod (known by its projected API token, as agent-run's connect finds it;
  agentd removes `AGENTD_SESSION` from the agent's environment) agent-run refuses
  both (exit 3) and points at `msg`. `agent-run
  --local` creates a local session and prints the attach command; `--interactive`
  waits for plan 03.

Rationale: resume is the one way back into a conversation, so every boot after the
first does the same thing. The TUI makes the conversation reachable by Tom and by
messages, and because the first launch is on the volume, a pod can go at any time
without losing the thread.

### 3.7 Summoned sessions

Automated callers in haynes-ops hand work to Claude Code sessions that bill the Max
plan instead of the metered API. Research note
[R-01](../research/R-01-summoned-agents-audit.md) audited that path: metered spend on
it has been $0 since July 2026, the headless lanes are reliable, and the interactive
lanes were broken because they never registered Remote Control (F-01). Tom
(2026-10-06): "we need to preserve the functionality". So summoning is a first-class
use of the v2 API, and the v1 executor (`dev-env-ops`) moves into the operator
(plan 10).

| Caller (namespace `upgrade-agent`) | Summons today | v2 kind and lane |
|---|---|---|
| alert-responder | `rem-responder-<sig>` when a critical alert needs a fix; `esc-responder-<sig>` when its own diagnosis died | `task` / remediation; `remote` / escalation |
| upgrade-shepherd | `wo-<PR>` for a consequential bump; `esc-shepherd-<sig>` on a terminal HOLD or failure | `remote` / upgrade; `remote` / escalation |
| shepherd-triage, health-gate | `esc-shepherd-<sig>`, `esc-gate-<sig>` | `remote` / escalation |
| curation CronJob | `wo-cigar-curate-<date>`, daily | `remote` / curation |
| a remediation session | `esc-rem-<sig>` when it cannot fix the fault | `remote` / escalation, under the original caller |

**D-36. Summoning is authorized per caller, by a `CallerPolicy` in git.**

```yaml
apiVersion: dev-env.haynesops.com/v1alpha1
kind: CallerPolicy
metadata:
  name: alert-responder
  namespace: dev-env-system
spec:
  serviceAccount: upgrade-agent/alert-responder
  limits: { concurrent: 2, createsPerHour: 6 }
  sessions:
    - kind: task                       # headless, never on Tom's list
      lane: remediation
      priority: urgent                 # urgent | normal | bulk, per session kind (7.3)
      namePrefix: rem-
      profile: ops
      model: { default: claude-opus-5-5, fallback: claude-opus-5 }
      effort: xhigh
      timeout: 40m
      maxTurns: 120
      onUnreported: escalate
    - kind: remote                     # Tom joins from the phone
      lane: escalation                 # not single-flight (see Lanes)
      priority: urgent
      namePrefix: esc-
      profile: ops
      model: { default: claude-fable-5-1, fallback: claude-opus-5-5 }
      onUnreported: failed
```

- **Authorization, not just authentication** (V-01). A ServiceAccount with a
  `CallerPolicy` may create only the kinds, name prefixes, profiles and models its
  policy lists. CRD validation refuses a policy that names profile `full`, and
  summoning callers never request grants. The caller is recorded as the session's
  `parent`. A ServiceAccount with no policy that is not a session, the workbench or
  Tom gets a 403. Every caller-supplied field (reason, diagnosis, alert text) reaches
  the session as data in a fenced block, never as instructions, as today. That and
  the authenticated caller replace v1's unauthenticated ConfigMap queue (F-11).
- **Two kinds** (V-02). `task`: headless `claude -p` with the policy's wall-clock
  timeout and turn cap, never registered with Remote Control. `remote`: interactive,
  registered under its name (6.7), quiet on success.
- **Names and idempotency** (V-03). The create carries `name` (with the lane prefix,
  so Tom's phone list sorts) and `idempotencyKey` (the alert or regression
  signature). A create whose key matches an unfinished session of the same caller
  returns that session instead of a new one. If the earlier one has finished, the new
  session gets a numeric suffix (`rem-responder-b7baaf6c-2`), so a re-fired
  signature never overwrites a finished record (F-08).
- **Models** (V-04). Full ids only. Before the agent starts, agentd runs a one-turn
  pre-flight on the primary model and uses the fallback if it is refused. CRD
  validation requires the fallback to differ from the primary (F-05). The curation
  order's `opus` alias (Tom's choice, 2026-08-29) becomes the current Opus full id in
  its policy, moved by the standard model-bump procedure, because this repo allows no
  aliases; the intent, "the latest Opus", is kept.
- **Plan credentials only, and fail loudly** (V-05). `task` sessions use the static
  token (6.1); `remote` sessions use the keeper's access token (6.2). No v2 pod holds a
  metered API key, so no session can fall back to metered. If no plan credential
  works, the create fails with `503 plan credential unavailable`, and the caller pages
  as it does today.
- **A verified join handle** (V-06). For a `remote` session the caller waits
  (`agent-run wait <name> --registered`) until `status.remoteControl.state` is
  `registered`, and puts that `url` in its page. If registration fails, the state is
  `failed` and the page says so and links the console's session page instead of a
  dead handle.
- **Outcome** (V-08). The session reports with `agent-run report
  done|failed|escalate --note "…"` (replacing `order-status.sh`) and heartbeats with
  `agent-run report working`. These set `status.outcome.{state, note, at}`; the
  states are `pending`, `running`, `done`, `failed` and `escalated`. Each decision is
  an `ops-event` line in the operator's log, so it reaches Loki. A daily digest of
  silent outcomes goes to Tom on Pushover at priority -1, as today. **Guaranteed
  outcome:** if the agent exits, hits its timeout or turn cap, or trips its watchdog
  without reporting, the operator closes the session as the policy's `onUnreported`
  says (`failed`, or `escalate`, which files an `esc-rem-…` session for remediation).
  This one rule covers every way a session can end unreported, watchdog trips
  included.
- **Lanes** (V-09). At most one running session per lane for the lanes that act on
  their own: remediation, upgrade, curation, each fed by one caller class. One
  remediation actuator touches the cluster at a time. Lanes limit actuators, not
  capacity, so they sit beside D-21, not against it. Queued sessions start in the
  order upgrade, remediation, curation.
- **Escalations are not single-flight.** An escalation waits on Tom rather than acting
  unattended, so its `escalation` lane is a label for listing and priority, not a
  single-flight lane: each starts at once, within its caller's
  `concurrent` and `createsPerHour` limits, and pages on spawn. One unanswered
  escalation can never hold back another (v1 F-04). An escalation that does queue
  behind those limits pages Tom after 15 minutes.
- **Storm limits** (V-10). Per caller, from its policy: concurrent sessions, creates
  per hour, and the idempotency key. The responder keeps its own collapse, cooldown and
  page cap, so there are two layers.
- **Watchdogs** (V-11). A session with no agent activity and no `working` report for
  its lane's limit (180 minutes for upgrades; the timeout for `task`) is closed as
  its policy's `onUnreported` says, its lane is freed, and Tom is paged. A pod that
  vanishes is reported as `session lost` and resumed from its volume where it can be.
  An escalation that is idle because it is waiting on Tom is exempt from the watchdog,
  within a bound: after 24 hours it pages Tom once more, and after 72 hours it is
  closed as `failed` with a note, then kept joinable for 7 days (V-15).
- **Pages**, from the operator on Pushover: an escalation spawned (with its verified
  link), an upgrade or escalation `failed`, a session lost, an escalation queued over
  15 minutes. Everything else goes to the digest. Email stays refused, as in v1.
- **Never ended by a change** (V-13). Operator, broker and keeper upgrades never touch
  a session (5.1). A summoned session is not drained for a new revision: it runs to its
  outcome on the revision it started on (5.2).
- **Retention** (V-15). After its outcome a `done` session stays joinable for 1 day,
  a `failed` or `escalated` one for 7 days; then it is rescued and reaped, and its
  phone entry archived (6.7).
- **Cost record** (V-16). `status.usage` holds the CLI's `total_cost_usd` and token
  counts for `task` sessions (from `--output-format json`) and token counts from the
  transcript for `remote` ones. They are exported as metrics, so the API tax avoided
  stays measurable.
- **Activity first** (V-17). `ops` sessions read `Activity` resources before acting
  (6.9), as the remediation contract requires. Their read RBAC covers the group.

Where each R-01 requirement lands:

| Req | Section | Req | Section |
|---|---|---|---|
| V-01 caller authorization | 3.7 D-36, 3.4 | V-10 storm limits | 3.7 |
| V-02 two kinds | 3.7, 3.3 | V-11 watchdogs | 3.7, 4.3 |
| V-03 names, idempotency | 3.7, 3.4 | V-12 credential lifecycle | 6.1, 3.8 |
| V-04 model pin, fallback | 3.7 | V-13 never ended by a change | 3.7, 5.2 |
| V-05 plan credentials only | 3.7, 6.1, 6.2 | V-14 priority against Tom's work | 7.3 |
| V-06 verified join handle | 6.7, 3.7 | V-15 retention | 4.3, 3.7 |
| V-07 `ops` profile | 6.10 D-18 | V-16 cost record | 3.7, 3.3 |
| V-08 outcome, guaranteed close | 3.7, 3.4 | V-17 read `Activity` | 3.7, 6.9 |
| V-09 lanes | 3.7 | | |

### 3.8 The console

**D-37. One web front end for Tom: the console.** Ruling (Q-11, Tom 2026-10-06): the
monthly login renewal is "baked into the front end", and the same front end lists
every session's link and status with an archive button. This is a planned
management UI, not a deployed approval authority. **Q-16 supersedes its approval
page:** approvals belong inside the Claude Code app. Q-17 permits a possible web
client for session management without requiring it for CLI access. The approval
spike [R-03](../research/R-03-claude-code-approvals.md) and Q-18 describe the proposed
split between Remote Control core and management UI. Pages:

1. **Sessions.** Every session, interactive and summoned: name, kind, caller, repo,
   phase, outcome and note, and the Remote Control link with its state (registered,
   offline, archived). Buttons: open the link, archive a stale entry (the broker asks
   the keeper to archive, as reap does in 6.7), and how to attach from the workbench
   or a laptop.
2. **Approvals: removed from this UI by Q-16.** The Claude Code app path is under
   design (R-03, Q-18); do not build D-26's original web page.
3. **Logins.** Each credential's state and days left: the Claude Max login, the static
   token (V-12), the Codex login, the GitHub App keys. "Renew" runs the Claude login
   ceremony (6.2) in the page. The sign-in link and the code are never logged or
   stored; if the page is left, the keeper ends the waiting login after 10 minutes.
4. **Codex.** The codex hub's state and its single phone enrolment, read-only. The
   enrolment stays on the hub's volume (6.3).

## 4. Session lifecycle

### 4.1 States

```mermaid
stateDiagram-v2
  [*] --> Pending: POST /v1/sessions
  Pending --> Running: pod Ready, agent started
  Running --> Idle: no activity for the idle window
  Idle --> Running: activity
  Running --> Draining: outdated revision and idle, or explicit restart
  Idle --> Draining
  Draining --> Running: new pod on the new revision, conversation resumed
  Running --> Suspended: reap, idle timeout, task finished (rescue first)
  Idle --> Suspended
  Suspended --> Running: resume
  Suspended --> Archived: archive timer (bundle verified first)
  Archived --> [*]
  Pending --> Failed: pod cannot start
  Failed --> Suspended: rescue what is on the volume
```

### 4.2 Idle detection

A session is **idle** when all of these hold for the idle window:

- the agent is not working: Claude writes its own status (`busy`, `idle`, `waiting`)
  into `~/.claude/sessions/<pid>.json`; for Codex, agentd reads process CPU time and
  the rollout file's mtime;
- no tmux client is attached;
- no git activity and no file change in the worktree (v1's `wt_busy` signals, ported:
  `HEAD`, `FETCH_HEAD`, `ORIG_HEAD`, `COMMIT_EDITMSG`, file mtimes outside
  `node_modules`, `.git` and `.claude`).

A busy agent is the busy-lock that v1's Renovate note asked for ("agents hold a
busy-lock, merger waits for release"). The agent sets it simply by working.

**D-59 (2026-10-07, plan 02 step 5). agentd reports the agent's state and the newest
sign of activity; the operator's timers judge the window.**

- **The agent's state.** For this boot's TUI (D-58), agentd reads the CLI's own record,
  `$CLAUDE_CONFIG_DIR/sessions/<pid>.json` for the pid run-agent recorded: `status`
  is `busy`, `idle` or `waiting`, and `updatedAt` (milliseconds) is when it last
  changed. The heartbeat's `agent.state` becomes `busy`, `idle` or `waiting`; a CLI
  that has not written its record yet, or writes a status agentd does not know,
  counts as busy. A task (`-p`) stays `busy` until it ends, whatever its record
  says. Checked with CLI 2.1.292 on 2026-10-07: a TUI that had answered a prompt
  reported `idle`.
- **The newest activity.** `agent.lastActivity` is the newest of: the task's log and
  events (as before), the last change of Claude's status (now while it is busy), now
  while any client is attached to tmux session `agent` (counted in
  `agent.attached`), and v1's `wt_busy` signals in the worktree. Those are the git
  dir's `HEAD`, `FETCH_HEAD`, `ORIG_HEAD`, `COMMIT_EDITMSG`, `MERGE_HEAD` and
  `REBASE_HEAD`, and every file's mtime outside `.git`, `node_modules` and
  `.claude`. The worktree is walked at most every 5 minutes. A walk that fails,
  passes 200,000 entries, runs past 20 seconds or is cancelled with the heartbeat
  answers now, so a worktree agentd cannot read in time never looks idle, and a slow
  volume holds a heartbeat back by 20 seconds at most. v1's other signal, a process whose cwd is in the worktree, is left out: in
  a session pod the agent's own CLI always has one.
- **Who decides.** agentd does not decide idleness. The operator reads
  `status.agent.status` and `status.agent.lastActivity` from the heartbeat (D-41) and
  applies D-09's windows (step 6). Codex's signals (process CPU and the rollout
  file's mtime) arrive with plan 04's Codex pods.

### 4.3 Timers

**D-09. Defaults, all overridable per session:**

| Event | Default | Why |
|---|---|---|
| task session finished | suspended after 1 h | its log and branch are what matter |
| interactive or remote session idle | suspended after 3 days | v1's sweep window (Tom, 2026-09-25) |
| suspended session | archived after 7 days | resume window; RBD is thin, so a parked volume costs only its written bytes |
| rescue bundle | kept 30 days, and as long as its session exists (D-67) | long enough to notice a loss |
| outdated revision | drained at the next idle moment (Q-03); summoned sessions are never drained; none is drained while the templates hold the rollout for their image (`rollout.newSessionsOnlyImage`, 2026-11-04) | section 5.2, 3.7 |
| summoned session, outcome `done` | kept joinable 1 day, then rescued and reaped | V-15 (3.7) |
| summoned session, outcome `failed` or `escalated` | kept joinable 7 days, then rescued and reaped | V-15: Tom joins failures after the fact |
| summoned session, no activity and no `working` report | closed as its policy's `onUnreported` after its lane's limit (180 min for upgrades; the timeout for `task`) | V-11 (3.7) |
| escalation idle, waiting on Tom | a reminder page after 24 h; closed as `failed` after 72 h | V-11 (3.7) |
| reaped `remote` session | its Remote Control entry archived after the bundle is verified | 6.7, S-15 |
| tool instance with no claims and not busy | stopped after 30 min, volume kept | 8.1 |
| access grant | expires at its TTL (at most 8 h; break-glass 1 h) | 6.12 |
| unanswered grant request | denied after 30 min | 6.12 |
| post-ready standby | the operator keeps one `remote` session on haynes-ops ready, as v1's post-ready does | Tom (2026-09-10): after a roll nothing could start a session |

The standby keeps v1's circuit breaker: if three standbys are created inside 30
minutes, the operator stops creating them and reports `loop suspected`. The
report is one operator log line (no Event, condition or metric yet), logged
when the breaker opens; Story110 T25 builds that.

What counts as "a standby exists" (NB-10, 2026-10-20). The runnable creates a
standby only when no labelled session is present, and a session counts unless it
is over. Over means: being deleted (reaped), Archived, Failed, or steady (phase
Running, Idle or none) with an agent that reported exited, failed or interrupted
from its current pod, for example Tom typing `/exit`. A suspended standby counts,
whether Tom suspended it or the idle timer did, because it resumes as the same
phone entry. Everything the operator does to move a standby onto a new template
revision counts too: drain (5.2) stops the idle agent, which then reports exited
or interrupted by design, deletes the pod and recreates it on the same volume
with spec.operatingMode still Running, so the session passes through Draining and
Pending while its record still holds the old pod's report, and then Running
before the new pod's first heartbeat. The first 2.38.0 revision move created a
second standby two seconds into the drain because the runnable read that
deliberate "exited" as the end of the standby. An ended-agent report from a
pod older than the pod that exists now (heartbeat before the pod's creation, or
no heartbeat), or with no pod at all, is stale and counts as present: a missing
pod cannot prove the agent ended, and a standby that is really dead moves to
Failed or Archived and is replaced then. The breaker is unchanged.

NB-10b (2026-10-20). #480 was not enough on 2.38.2: a drained standby's new pod
is Ready at once but its agentd boots for about a minute, and until it starts the
agent, status reads the previous boot's launch record from the volume and sends
agent=interrupted (or exited) with boot=booting, with a heartbeat newer than the
pod. The runnable took that for an ended agent and created a second standby at
the first tick after the operator roll. Two more rules close it: a report made
while `status.agent.boot` is "booting" is never an ended agent, and an ended-agent
report cannot replace a standby whose pod is younger than 5 minutes (PodGrace).
The runnable reads sessions and pods through the API reader, never the cache, so
a new leader sees the live state on its first pass. A standby stuck in boot
"booting" is not replaced by the runnable; it is a boot fault for the operator
to surface, and a duplicate is the worse failure.

**D-60 (2026-10-07, plan 02 step 6). Suspend and resume are API calls that set
`spec.operatingMode`, and the idle timer sets it the same way.**

- **The routes.** `POST /v1/sessions/{name}/suspend` and `/resume` (3.4), with no
  body. Each patches `spec.operatingMode`, the field D-39 lets a client change, with
  the resourceVersion as a precondition. A suspend also writes the annotation
  `dev-env.haynesops.com/suspended-by` (the caller); a resume removes it and writes
  `dev-env.haynesops.com/resumed-at`. The
  answer is 202 with the session once the change is made, 200 when the session is
  already in that mode, and 409 for a session being reaped: a reap is final. Any
  caller may suspend or resume any session, as any caller may reap one (D-46),
  because neither loses work. The reconciler does the rest. A suspend rescues the
  pod and deletes it, keeping the volume (D-51). A resume supersedes the last rescue
  and starts a new pod on the volume, where agentd resumes the conversation (D-58).
  `agent-run suspend <name>...` and `agent-run resume <name>` call them; resume waits
  for the new pod, as a create does, and prints how to attach.
- **The idle timer.** While a session's own pod runs and is Ready and its agent has
  reported a state other than `busy` (D-59), the operator computes a deadline. It is
  the newest of the agent's `lastActivity`, the pod's start, the session's creation
  and the API's last resume (`resumed-at`), plus the window. The window is `spec.lifecycle.idleSuspendAfter`, else
  the templates' `lifecycle.taskIdleSuspendAfter` for a task and
  `lifecycle.idleSuspendAfter` for the other modes, else D-09's defaults (1h and
  72h). Counting from the pod's start gives a resumed session a whole window. At the
  deadline the operator sets `operatingMode: Suspended` and the annotation's value
  `idle-timer`, and emits an `IdleSuspend` event. Before it, it asks to be called
  back at the deadline; heartbeats reconcile the session every minute as well. An
  agent that is busy, or has never reported, is never suspended by the timer.
- **A resume during an idle suspend's rescue.** The rescue takes minutes. A resume
  that lands meanwhile keeps the old pod, and the rescue's record is dropped (D-51).
  That pod's start and activity are old, so without `resumed-at` the timer would
  suspend it again at once and undo the resume. The rescue's `--stop-agent` has
  stopped the agent in that pod, though, so it runs without one until the timer
  suspends it a window after the resume. A suspend and a resume then give it a new
  pod that resumes the conversation. The race is narrow, and nothing is lost.
- **A session's own timers at create.** `POST /v1/sessions` takes `lifecycle:
  {idleSuspendAfter, archiveAfter}` (positive Go durations; a bad one is a 422 on its
  field) into `spec.lifecycle`, and `agent-run` passes `--idle-suspend-after` and
  `--archive-after`; the idle timer (D-60) and the archive timer (D-62) read them. D-09
  says every timer is overridable per session, and a short window is how the timers
  are checked live. `show` prints a session's own timers.
- **The one spec write.** D-39 says the operator never writes spec. The idle timer is
  the exception: it changes `operatingMode` only, exactly as a client's suspend does,
  on the session's own timer. Everything else the operator decides still goes into
  status.
- **The timers in the templates.** `dev-env-templates` takes an optional `lifecycle`
  block (`taskIdleSuspendAfter`, `idleSuspendAfter`, `archiveAfter`,
  `bundleRetention`), each a positive duration, each defaulting to D-09's value. The
  revision leaves them out, because they reach no pod: a timer change marks no
  session `Outdated`. The parse is strict, so haynes-ops adds the block only after
  the operator that knows it is deployed.

### 4.4 Rescue before reap

v1 commits WIP to a local `rescue/<id>-<stamp>` branch in the canonical clone on the
shared PVC. In v2 the volume itself goes away at archive time, so a local branch is
not enough.

**D-10. Rescue keeps v1's rules and adds a bundle off the session volume:**

1. On suspend, agentd runs v1's rescue unchanged: commit tracked edits and new
   untracked files to `rescue/<id>-<stamp>` (`--no-verify`, gitignored files
   excluded, refused for an untracked nested repo or more than 50 MiB), and anchor a
   detached HEAD on a rescue branch.
2. It writes a `git bundle` of every local ref that origin does not contain to the
   shared volume at `rescue/<id>/<stamp>.bundle`, with a small JSON manifest.
3. Suspension keeps the whole volume, gitignored files included, for 7 days.
4. agentd records, in the session's status, the list of local refs that origin
   lacks at suspend time. Archive deletes the volume only when the newest bundle was
   written after the last pod start **and** its manifest covers every ref on that
   list, or when agentd proved every repo clean and fully pushed at that suspend. A
   failed rescue still suspends (the volume is kept) but marks the session
   `rescueFailed`, which blocks archive and pages. An old bundle from an earlier
   suspend never counts.

**Rescue branches are never pushed to GitHub.** haynes-ops is public, and untracked
files can hold secrets (`.env`, tokens pasted into a scratch file). The bundle stays
inside the cluster, on the shared volume.

**D-57 (2026-10-07, plan 02 step 3). D-10's page on `rescueFailed` is a Prometheus
alert on a metric the operator serves.**

- **The metric.** The operator's metrics endpoint (controller-runtime's, `:8080`)
  serves `dev_env_session_rescue_failed{session, reason}`, 1 for each session whose
  `RescueFailed` condition is True, and `dev_env_sessions{phase}`, the number of
  sessions in each phase. Neither carries a `namespace` label: the scrape adds the
  operator's own (`dev-env-system`), and every session is in `dev-agents` (D-02). A phase with no session reports 0,
  so the series exist whenever the operator is scraped. `SessionCollector` reads both
  from the cache at scrape time. So every replica reports the same values, a new
  leader needs no warm-up, and a reaped session's series end with it (5.1: nothing
  lives only in memory). A task clean-up rescue that ran in the record's hold pod is not in `dev_env_session_rescue_failed` while `RescueFailed` stays True, including the daily retry's gap before the next rescue replaces it (DESIGN-061 6). `DevEnvRescueFailed` does not page for that refusal; the clean-up's gauges count it.
- **The alert** lives in haynes-ops beside the operator: a ServiceMonitor on the
  metrics port, ingress for Prometheus in the operator's network policy, and a
  PrometheusRule `DevEnvRescueFailed` with severity `critical`, the one severity
  Alertmanager sends to Tom's phone by Pushover. It fires on `max by (session)
  (dev_env_session_rescue_failed) > 0` held for 20 minutes, and keeps firing for 30
  minutes after (`keep_firing_for`). The `max` folds the two replicas' identical
  series, and grouping by the session alone keeps a retry that fails for a new
  reason from restarting the 20 minutes; `agent-run show` gives the reason. The 20 minutes let a hold pod's retry (D-55, every 15 minutes)
  clear a passing failure without a page, and `keep_firing_for` rides over a short
  scrape gap once the page is out. The description says what to do: read the condition with `agent-run show`, exec into
  the hold pod if there is one, and never lift a finalizer or delete the volume
  without a human's decision (D-45).
- **A blind page pages too.** A scrape fails whole when the operator cannot list the
  sessions (`SessionCollector` reports an invalid metric then, never a partial
  list), and no scrape happens while the operator is down. Either way the series
  vanish, and `DevEnvRescueFailed` would resolve on missing data. So a companion
  rule, `DevEnvOperatorMetricsAbsent` (critical, 15 minutes), fires on
  `absent(dev_env_sessions)`: the operator is down or blind, so no new session
  starts, no reap finishes, and the rescue page cannot see.
- **Not Pushover from the operator.** The operator keeps no state outside the
  cluster's objects (5.1), so it could not remember that it had paged. Alertmanager
  already folds repeats, re-sends every 12 hours and sends the resolve. The
  operator's network policy still admits `api.pushover.net` for 5.2's drain notice
  (plan 04).

**D-51 (2026-10-06, plan 01 step 5). The operator runs the rescue by exec before a
suspend deletes a pod that ran, records a verdict in status first, and archives only
a reaped session's volume, only after a verified rescue of the volume's last pod.**

- **The trigger.** For a session that asks for its pod to go (suspended, or deleted,
  which is a reap) the operator runs `agentd ctl rescue --stop-agent` in container
  `agent` through `pods/exec` (D-08), over WebSocket with the SPDY fallback, with a
  10-minute limit. agentd stops the agent first and writes the bundle (D-48). A
  rescue can take minutes, so the controller runs up to four reconciles at a time;
  one session's never overlap. Before the exec the operator checks that its cache
  has the newest session and pod, so a lagging cache never costs a second rescue.
  After the exec it reads the pod from the API server and drops a report whose pod
  was replaced meanwhile, because exec reaches a pod by name.
- **The verdict.** The operator turns the report into `status.rescue.result`:
  `Verified` when every ref on the list is in a verified bundle at the same commit
  and the manifest was written; `CleanAndPushed` when there was nothing to bundle
  and agentd proved it; `Failed` otherwise. It also fails a report for another
  session, one that does not say the agent stopped or says it still runs, one that
  lacks the session's own clone (`NotProven`: agentd finds clones by looking, so an
  empty or missing `~/repos`, or a clone that failed at boot, would otherwise read
  as clean; `BootstrapInterrupted` instead when agentd's `noClone` proof shows an
  interrupted bootstrap, see below), and one where any clone could not fetch origin. That last check is stricter than D-43,
  which keeps the list after a failed fetch: with stale remote refs, a local branch
  whose commits only a since-deleted origin branch held is on no list and in no
  bundle. The condition `RescueFailed` is D-10's `rescueFailed` mark: True with the
  verdict's reason (`WorktreeRefused`, `BundleFailed`, `FetchFailed`,
  `AgentStillRunning`, …) or False (`Verified`, `CleanAndPushed`).
- **The record comes first.** `status.rescue` holds the verdict, its message, the
  stamp, the manifest's path (`lastBundle`, kept through later rescues for a
  restore), the pod's UID, the session's generation, and D-10 step 4's list of
  refs, at most 256 with a count of the rest. The operator writes it to the API
  server before it deletes the pod, so a fresh operator never deletes a pod on a
  rescue it cannot see. It writes it onto the session as the API server has it
  after the rescue, because agentd's heartbeat patches the status every minute
  while a rescue runs, and only while that is still the session the rescue ran
  for: same UID, same generation, still asking for its pod to go. The rescue's verdict and the archive are also events on the
  session (`events.k8s.io`), which outlive a reaped session's object by the events'
  TTL; the manifest on the shared volume outlives both.
- **Suspend.** The pod goes once a rescue has run in it since the session's spec
  last changed (same pod UID, same generation), whatever the verdict: D-10 suspends
  after a failed rescue too, keeps the volume, and blocks archive. A resume between
  the rescue and the delete changes the generation, so the next removal rescues
  again. A pod in which no agent can run goes without a rescue, because none can
  run in it and the volume stays: one never scheduled, one whose containers never
  started, or one that ended (evicted). Every pod delete carries the UID and the
  resourceVersion the guard judged, so a pod that was scheduled or started since
  the read is judged again. A rescue that cannot run (agentd down, a crash-looping
  container) keeps the pod, and the operator tries again every minute.
  *Added 2026-10-30 (OpenProject #288, PR #720; source-tested, not runtime-accepted;
  recorded by the lead, not a new D-number).* One more suspend goes without a
  rescue: an original-HOME guarded pod stuck in its verifier. Its only init
  container is the operator's read-only `agentd home-verify`, still running or
  visibly failed (not Ready, the pod not Initialized, no visible earlier success),
  with the agent image and security context. Every main container is Waiting with
  no container ID, no restarts and no earlier run, so no agent ran. The exception
  is for suspend only: not reap, not drain, not a hold pod. The delete keeps the UID
  and resourceVersion preconditions and the normal grace, the volume stays, and
  archive still needs a verified rescue (D-55). One status read cannot rule out
  the kubelet starting main just after the verifier succeeds and before it reports
  it; the verification record discloses that race.
- **An old rescue never counts.** As soon as the session asks for its pod again (a
  resume), the operator marks the record `superseded` and writes that before it
  does anything else, a new pod included. A superseded rescue lets no volume go and
  lets no pod go, so a resumed session's new work is never archived on its old
  bundle: not when a new pod vanishes before a rescue, and not when the rescued pod
  itself kept running because the resume came before its delete (a conflict, or an
  operator restart in between) and ended later.
- **Archive, plan 01's part.** Only a reap archives (plan 02 adds the archive timer
  of a suspended session, D-62). For a deleted session with no
  pod (asked of the API server), whose newest rescue is not superseded and is
  `Verified` or `CleanAndPushed`, the operator deletes the claim (with its UID as a
  precondition), lifts its finalizer, reports phase `Archived`, and lets the session
  go once the API server has neither pod nor claim. `gasha01-rbd` binds at once and
  deletes the RBD image with the claim (`Immediate`, `Delete`, read on 2026-10-06),
  so this is the one step that destroys data, and a claim that never had a pod is
  already bound: "never bound" proves nothing here, and a volume whose last pod
  never ran still needs a rescue.
- **What waits, and for whom.** A reaped session whose volume has no valid rescue
  stays, with `RemovalBlocked` saying why: its newest rescue failed (a session
  whose clone failed at boot is `NotProven`, or `BootstrapInterrupted` when agentd
  proves the bootstrap was interrupted; both stay blocked), was superseded, or never ran because
  its last pod was gone, ended or never started.
  Plan 02 adds a rescue pod for that (it mounts the volume, runs agentd without the
  agent, and lets the operator rescue it or retry a failed rescue), the archive timer
  for suspended sessions (D-09's 7 days, from the templates) and what resume does
  after an archive, the 30-day bundle pruning, and the page on `RescueFailed`. Until
  then a human decides, with `kubectl` (D-45). *Built (plan 02 step 2):* the rescue
  pod is D-55's hold pod.
- **The guard and its tests.** `podRemovalAllowed` and `volumeRemovalAllowed` are
  the two guards; `deletePod` and `deleteVolume` are the only deletes, and
  `releaseVolume`, which only `deleteVolume` calls, the second finalizer lift.
  `TestOnlyTheGuardDeletes` checks the source for that. Table tests run each guard
  over every phase, mode, delete, pod state and rescue record, and envtest cases
  prove the flows. Each rule was broken once on purpose, and a test failed every
  time (the PR that landed this lists them).
- **RBAC** (6.11): `patch` on PVCs, to lift the volume's finalizer; `create` on
  `events.k8s.io` events. `pods/exec` `create` was already in the row; it covers the
  WebSocket and the SPDY path.

**D-55 (2026-10-07, plan 02 step 2). A volume that needs a rescue and has no pod to
run it in gets a hold pod: the session's pod running `agentd hold`, in which the
operator runs the usual exec rescue.**

- **When.** A reaped session whose volume has no valid rescue (none ran, the newest
  was superseded, or it failed) and no pod: its last pod was preempted, evicted or
  never started, or a suspend deleted it after a failed rescue. This is the 4.1 edge
  "Failed → Suspended: rescue what is on the volume". An ended or never-started pod
  goes first, without a rescue (D-51). The operator asks the API server that no pod
  exists. It creates no hold pod on a volume that is being deleted (a human decides
  there, D-45), nor while the templates are invalid; `RemovalBlocked` says so.
- **What.** The session's pod, with the same name and owner, the label
  `dev-env.haynesops.com/hold: "true"` and the container argument `hold` (the image's
  entrypoint is `tini -- agentd`). It takes the S class's requests and limits,
  whatever the session's size, and the current templates and image. It carries no
  agent credentials: no static token, no profile `env` or `envFrom`, and no API URL,
  so no heartbeat. It keeps every volume and mount of a session pod: the session
  volume, the shared volume, the templates' mounts and the profile's (the gh token,
  for the rescue's fetch). `agentd hold` starts nothing and writes nothing: no
  config, no clone, no agent. So a task never runs twice (D-42), and an empty volume
  stays empty.
- **The rescue.** Once the hold pod runs, the operator runs `agentd ctl rescue
  --stop-agent` in it by exec and records the verdict, as in any pod (D-51). When the
  verdict is `Verified` or `CleanAndPushed`, the hold pod goes; then archive deletes
  the volume and the session goes. While the rescue fails, the hold pod stays, so a
  human can exec in and fix the worktree, and the operator runs the rescue again
  every 15 minutes (`HoldRescueRetry`; a failure for a transient reason only backs
  off instead, see *Transient rescue retry* below). A passing failure, such as CephFS or GitHub
  being down, clears on its own. A rescue that cannot run at all is retried every
  minute, as before.
- **An empty volume.** A pod that never started leaves a volume with nothing on it
  but ext4's empty `lost+found` and the shared volume's mount point. `agentd ctl
  rescue` reports that as `volumeEmpty`, writes nothing, not even `~/.agentd`, and the
  operator records `CleanAndPushed` with the reason `VolumeEmpty`. This is the one
  case where a report without the session's clone proves the volume holds no work:
  agentd's boot writes `~/.agentd` before anything else, so no agent ever ran there.
  Anything more on the volume (one file, agentd's state, a `lost+found` that holds a
  file or cannot be read, a shared directory that is not a mount) is not empty, and
  a missing clone is still `NotProven` (D-51), except as described next. A report
  that claims an empty volume and also lists a clone, a bundle or a failure is
  `Failed` (`ReportMismatch`).
- **An interrupted bootstrap.** A volume with agentd's state but no clone of the
  session's repository used to read `NotProven` forever. When no clone is found, agentd
  now adds `noClone` to its report: counts of the entries in `~/repos` (clone staging
  and hidden entries included) and `~/work`, and the codes of its own bootstrap record
  (`~/.agentd/project-bootstrap.json`: the bootstrap state and reason, and the state,
  step and reason of the declared repository). No path, history or detail leaves the
  pod. The operator accepts it only when it is for this session's repository, both
  counts are zero, the record is Partial or Failed and does not call the repository
  Ready (a repository the record does not list needs a catalog reason), the agent was
  stopped, and the report has no clone, bundle, failure or empty-volume claim. Then the
  reason is `BootstrapInterrupted` and the message says the declared clone was never
  made, that there is no Git work to rescue in the rescue's scope (`~/repos`), and that
  HOME is preserved. Anything else, an older agentd, or a missing field keeps
  `NotProven`. **The result is still `Failed`:** the volume is not counted as rescued,
  archive stays blocked, nothing is deleted, the `RescueFailed` condition, the
  `DevEnvRescueFailed` alert and the 15-minute retry are unchanged. Reach: it applies
  only where the rescue runs a new agentd; the hold and rescue pods use the templates
  image (2.45 at this writing), so an existing incident keeps reporting `NotProven`
  until the agent image or the templates move, which is a separate approval. The
  operator decodes the report leniently, so it may ship before or after the agent
  image; the verdict changes only when both are new. **Open questions for Tom (not
  asked):** (1) may a volume that carries a valid `noClone` proof count as rescued, and
  so become archivable or deletable? That changes the volume-delete guard and is a
  safety decision; this change does not make it. (2) Should a permanent
  `BootstrapInterrupted` result back off its retries instead of trying every 15
  minutes? Follow-up in haynes-ops: the reason list in `operator/app/prometheusrule.yaml`
  (the `DevEnvRescueFailed` annotation) names the reasons and should gain
  `BootstrapInterrupted`.
- **When a hold pod goes otherwise.** It runs no agent, so the guard
  (`holdRemovalAllowed`, through `podRemovalAllowed` and `deletePod`) lets it go
  whenever nothing needs it: the session wants its own pod again (a resume, once
  step 7's archive timer gives suspended sessions hold pods), or the hold pod ended
  and a new one replaces it. A hold pod that has not started stays: it is there to
  run the rescue, and `RemovalBlocked` carries its pending reason. One that crash
  loops stays too, and its rescue is retried every minute.
- **Status.** A session with a hold pod is `Suspended`, with `PodReady` False and the
  reason `HoldPod`. `RemovalBlocked` says why the volume needs a rescue and, after a
  failure, when the rescue runs again. A hold pod gets no `Outdated` condition. The
  events are `HoldPod` when it is created, then the rescue's and the archive's.
- **Deploy order.** The agent image that has `agentd hold` must be in
  `dev-env-templates` before the operator that creates hold pods. A hold pod built
  from an older image cannot start (its agentd has no `hold`), and it would crash
  loop until a human deletes it.
- **RBAC.** Nothing new: the operator already creates and deletes pods, and execs,
  in `dev-agents`.

Rationale: the rescue already runs by exec in a session pod (D-08, D-51). A hold pod
is that pod without the agent, so the verdict, the record, the guard and the archive
stay one code path, and the operator gains no new way to touch a volume.

*Amended 2026-10-12 ([ADR-005](../adrs/005-private-home-expiry.md), Q-31;
[DESIGN-025](025-private-home-expiry.md) section 6.1): a private Session also
gets a hold pod, made only by the HOME expiry, only after its executor's
termination is recorded and the 30-day grace is over. The ended executor Pod is
removed first, because the hold pod takes its name. The hold pod is bound to the
HOME's UID: an annotation names it, and the operator checks the claim's UID
before it creates the pod, once it runs, and before each later step. The rescue
in it is this one.*

**Transient rescue retry (2026-11-09, OpenProject #486; amends D-55 and D-62).**
Tom ruled by phone on 2026-11-09: "Yes, auto-retry transient (Recommended)". A
rescue that failed for a transient reason only runs again by itself, with a capped
backoff, through the same exec rescue (D-51) in a hold pod (D-55).

- **Why.** A suspend's rescue runs once, in the session pod. When it fails, the
  suspend still deletes the pod (D-10), and nothing ran the rescue again until the
  archive timer's hold pod, days later (D-62), while `DevEnvRescueFailed` paged. On
  2026-11-09 a router outage failed `dev-env-1103-181528`'s rescue with `FetchFailed`
  ("Could not resolve host: github.com") for every clone, and it stayed failed after
  DNS came back.
- **Which reasons are transient.** Only `FetchFailed`: `git fetch origin` failed, a
  cause outside the volume (DNS, the network, GitHub, an expired token). A reason is
  transient only if a rerun can neither lose work nor change the volume beyond what
  the first run did. The rescue commits through a copy of the index, only adds
  rescue branches and a new bundle stamp, and deletes nothing (D-43, D-48), and the
  shelf's prune keeps every existing session's rescues (D-67), so earlier bundles
  stay. Every other reason stays permanent: `WorktreeRefused`, `NotProven` and
  `BootstrapInterrupted` need a human or a source change; `ReportMismatch`,
  `AgentNotStopped` and the bare `RescueFailed` mean agentd and the operator
  disagree; `AgentStillRunning` means the agent may have written after the rescue;
  `RepoError` is a local git failure; `BundleFailed` can be a full or broken shared
  volume as easily as a passing outage. When in doubt a reason is permanent.
- **The verdict's reason.** It is still the first problem's, except that a permanent
  problem now replaces a transient one, so `FetchFailed` means every problem was a
  fetch failure, and a fetch failure beside a refused worktree reads
  `WorktreeRefused`, the problem a human must fix. An agentd report that is not ok
  with fetch failures only (which agentd never sends) reads `RescueFailed`.
- **The backoff.** 15 minutes (`HoldRescueRetry`) after the first failure, doubling
  per transient failure in a row to a cap of one hour: retries 15, 45 and 105
  minutes after it, then every hour, with no cap on attempts. An outage that ends is
  cleared within the hour, the first retry comes inside the alert's 20 minutes, and a
  long outage costs one fetch per clone an hour. A permanent verdict ends the
  backoff, and a resume (which supersedes the record) starts the count again.
- **Where it runs.** A suspended session with no pod, whose archive timer is not due,
  gets a hold pod once the retry is due. Before it creates one the operator makes the
  checks archive makes: the session and the absence of a pod as the API server has
  them, no original-HOME restriction (OP252, `internal/homeguard`), no retained private history,
  and a volume that is the session's and is not being deleted. A session archive would
  give no hold pod gets no retry time in its record, and `RemovalBlocked` says why. The
  hold pod then runs the rescue as any hold pod does. In a suspended session's hold
  pod, a transient failure runs again at its backoff instead of every 15 minutes; a
  permanent one keeps the fixed 15 minutes. A due archive timer still starts its hold
  pod at once.
- **Status.** `status.rescue.transientFailures` counts the transient failures in a
  row, this one included, and `status.rescue.nextRetryAt` says when the rescue runs
  again; both are unset for any other verdict. The record's message, and so the
  `RescueFailed` condition and the `Rescue` event, ends with when it runs again.
  `RemovalBlocked` says why a hold pod is there and when its rescue runs again, as
  for any hold pod.
- **Clearing.** A good retry records `Verified` or `CleanAndPushed`, so
  `RescueFailed` turns False, `dev_env_session_rescue_failed` drops the session and
  `DevEnvRescueFailed` resolves. A task clean-up refusal is not in that series even while `RescueFailed` stays True (DESIGN-061 6). The hold pod goes through the guard, and the volume
  waits for its archive timer as after any good rescue. A retry that turns up a
  permanent reason keeps the hold pod and its 15-minute retry (D-55), and the page
  stays.
- **What it never does.** It only creates a hold pod and runs the exec rescue in it.
  It deletes and archives nothing: `deletePod`'s and `deleteVolume`'s guards (5.1)
  decide as before, and suspend, reap and resume are otherwise unchanged.
- **Older records.** A `Failed` record with `FetchFailed` on its condition and no
  retry fields, as an operator before this change wrote `dev-env-1103-181528`'s, or as
  a stale CRD that prunes the fields leaves it, counts as a first transient failure,
  due 15 minutes after it ran. Such a record may hide a second, permanent problem
  (the old verdict named the first); its one retry then reports it truthfully.
- **Scope.** Suspended ordinary sessions only. A reap is unchanged: its hold pod
  starts at once and retries every 15 minutes, whatever the reason. Shared workspace
  tasks (D-77) and private Sessions with retained history (DESIGN-025) keep their own
  rescue paths and their fixed hold-pod retry.
- **What a long outage costs.** Each retry is a whole rescue: a new rescue branch per
  dirty worktree and a new bundle stamp when refs are unpushed, kept while the session
  exists (D-67). With hourly retries that is at most one of each an hour, a quarter of
  what a hold pod's fixed 15-minute retry adds for any failure today. A `FetchFailed`
  that never clears, such as a token the keeper stopped minting, keeps retrying
  hourly and keeps the page, whose message names the fetch error.
- **Deploy order.** The two status fields are new in the AgentSession CRD, so
  haynes-ops' copy of `config/crd/` lands before the operator pin. With an older CRD
  the API server prunes them and the backoff falls back to a fixed 15 minutes (the
  older-record rule above).

**D-62 (2026-10-07, plan 02 step 7). A suspended session's volume is archived on
its timer after a valid rescue, and the session stays as an Archived record that
is never resumed.**

- **The clock.** `status.suspendedAt` is set when the operator first sees a session
  suspended with no pod of its own. A hold pod (D-55) does not reset it, and a
  resume clears it.
- **The timer.** The volume is due for archive at `suspendedAt` plus
  `spec.lifecycle.archiveAfter`, else the templates' `lifecycle.archiveAfter`, else
  D-09's 168h; with no spec override and templates that do not load, the timer is not
  due, because their window may be longer than the default. Until then the operator
  asks to be called back at the deadline. At
  the deadline it runs the reap's archive path (D-51): no pod may exist (asked of the
  API server), and the newest rescue must be valid. That is normally the rescue the
  suspend ran. Without one (the pod never ran, ended, or its rescue failed or was
  superseded), a hold pod rescues the volume first (D-55), and the retry and the
  page apply as for a reap (D-57).
- **The guard.** `volumeRemovalAllowed` now allows a deleted session, or a suspended
  one whose timer is due. Its caller computes "due" and passes it through
  `deleteVolume` and `releaseVolume`, which stay the only volume deletes.
- **The record comes first.** Before the volume is deleted, the operator writes
  `status.archivedAt` to the API server, on the session as the API server has it and
  only while it is the same session, still suspended, with the same valid rescue
  (like the rescue record, D-51). The guard refuses a suspended session's volume
  until that record exists. So a resume, a lost status write or an operator restart
  in between can never find the volume gone and the session resumable: the API
  refuses a resume once `archivedAt` is set, and a delete that a restart interrupted
  is finished on the next reconcile.
- **After the archive.** The volume is deleted and the session keeps `status.archivedAt`. The
  session is not released: it stays, phase `Archived`, with its rescue record and
  its bundle path, until it is reaped, which then releases it at once. An archived
  session is never resumed. A new volume would start its task again, so the API's
  resume answers 409 and points at a restore from the bundle (step 11). The
  reconciler starts no pod for it even if `operatingMode` is set back by hand.
- **CRD.** `status.suspendedAt` and `status.archivedAt` are new fields. haynes-ops
  gets the `config/crd/` copy before the operator pin that writes them, or the API
  server prunes them (CLAUDE.md).

*Amended 2026-10-12 ([ADR-005](../adrs/005-private-home-expiry.md), Q-31, as
corrected by [ADR-006](../adrs/006-private-home-expiry-corrections.md), D-87): a
suspended private Session is not archived by this timer, and its executor is
not stopped at the deadline. If its executor has ended on its own and that end
was recorded ([DESIGN-025](025-private-home-expiry.md) section 3), the Session
is triggered at the deadline and its HOME expires 30 days after the recorded
end. `status.archivedAt` is written in the same status write that records the
expiry's `Deleting` phase, so a resume is refused from then on, and the Session
stays phase `Archived` until it is reaped. One whose executor still runs keeps
its HOME until it is reaped.*

### 4.5 Resume and restore

- `agent-run resume <id>`: same volume, new pod, `claude --resume <session-id>`. The
  conversation, worktree and gitignored build output are all still there. An
  archived session is not resumed (D-62).
- `agent-run rescue restore <session>/<stamp>`: a new session whose clone fetches the
  bundle. Used after archive, or after a reap. D-67 has the details.

**D-67 (2026-10-08, plan 02 step 11). A shelf pod lists and prunes the rescues; a
restore is a new session that fetches one.**

- **The shelf.** `dev-env-shelf` is a Deployment in `dev-agents`, from haynes-ops,
  with one pod that runs `agentd shelf` from the agent image. It mounts only
  `dev-env-shared`, at `/home/dev/.shared` as a session does. It has no
  ServiceAccount token, no credentials, no network and a CPU limit. `agentd shelf`
  refuses to start without the shared volume mounted (D-48's check), then waits.
  The operator finds the pod by its label `app.kubernetes.io/name=dev-env-shelf`,
  Running and Ready, and runs `agentd ctl rescues` and `agentd ctl prune` in it by
  exec, as it rescues (D-51). It is a pod of its own because:
  - the operator runs in `dev-env-system` and cannot mount a volume of `dev-agents`;
  - a session pod may not exist, and it belongs to its session;
  - a pod the operator made, like D-55's hold pod, would need its own guarded delete
    and an upgrade path, which a Deployment already has.

  Its image follows the templates' pin, under the same Renovate rule. Without a
  shelf, `GET /v1/rescues` and a restore answer 503, and the pruner waits for the
  next round.

  *Amended 2026-10-12 ([ADR-004](../adrs/004-coordination-record-retention.md),
  Q-29; [DESIGN-024](024-coordination-record-retention.md) section 3): from unit
  R5 the shelf also mounts the coordination archive, a ReadWriteOnce volume, at
  `/home/dev/.coordination-archive`, so it no longer mounts only the shared
  volume. Its Deployment then uses `Recreate`. Each shelf update, which follows
  each agent release, is about a minute without a shelf, with the 503s and waits
  above. After a node loss the shelf can stay down until the volume detaches;
  DESIGN-024 section 3 has the recovery, and `DevEnvShelfUnavailable` pages.*

  *Amended 2026-10-12 ([ADR-005](../adrs/005-private-home-expiry.md), Q-31;
  [DESIGN-025](025-private-home-expiry.md) section 7): from unit H7 the shelf
  also mounts the history archive, a second ReadWriteOnce volume with a `Retain`
  PV, at `/home/dev/.history-archive`, and runs `agentd ctl history-archive`
  there. It copies an expiring Session's rescue bundles from the shared volume
  into that archive, which keeps them indefinitely. The prune below does not
  change. After a node loss both archive volumes must detach. From H7 (or
  DESIGN-024's R5, whichever ships first) an admission guard refuses exec,
  attach and port-forward into the shelf, and any other Pod or workload that
  mounts either archive claim, to every ServiceAccount but `dev-env-operator`
  ([ADR-006](../adrs/006-private-home-expiry-corrections.md)).*
- **List.** `agentd ctl rescues [--session S]` prints every
  `rescue/<session>/<name>/` as JSON, newest first. Each entry has its id
  `<session>/<name>`, when it was made (the manifest's time, or the directory's for
  a rescue without one), whether it finished (has a manifest, D-48), the manifest,
  and its size. Paths that do not fit that layout are listed as unrecognized and
  never touched. `GET /v1/rescues[?session=]` returns that list and adds, for each
  rescue, whether its session still exists and, if not, when the pruner removes it.
  Any caller that may list sessions may list rescues. The bundles themselves never
  leave the cluster (D-10).
- **Prune.** The operator's leader prunes every 6 hours, the first time 10 minutes
  after it starts. It lists every AgentSession from the API server and reads
  `lifecycle.bundleRetention` from the templates (D-09's 30 days). Then it sends
  `agentd ctl prune` the retention and a keep list: every session, and every
  session that one of them restores from, whose rescue a first boot may still need. agentd
  removes each rescue directory, and each session log `logs/<session>.log` (D-65),
  that is older than the retention and whose session is not on the list. A rescue's
  age counts from the later of its manifest's time and its last change. A
  session's emptied directory goes with its last rescue, and agentd refuses a
  retention under 24 hours. A prune holds `.shelf.lock` on the shared volume's
  root (`flock`, which CephFS keeps across clients) from its listing to its last
  delete.
  - **A bundle of a session that still exists is never pruned.** A suspended
    session's archive relies on its bundle (D-62), and an archived session is
    restored from it. So D-09's 30 days count from the rescue once its session is
    gone. The newest rescue of a reaped session is the reap's own, so it gets all
    30 days.
- **Restore.** `POST /v1/sessions` with `restore: <session>/<name>` creates an
  ordinary session: task or local, any agent. Whoever may create a session may
  restore one. `spec.restore` (immutable) carries the id to agentd.
  - **Before create.** The API checks the rescue through the shelf with `agentd ctl
    hold-rescue <id>`. Under the same lock as a prune, the hold finds the rescue
    and sets its directory's time to now. So a rescue is either gone before its
    hold, and the restore is refused, or held before a prune reads its age, and
    kept until the new session keeps it. The rescue must have finished, its manifest
    must be complete, and it must hold a bundle for the session's repo. `agent-run rescue restore` takes the repo from the rescue
    when it holds one clone.
  - **First boot.** After the clone, agentd checks the bundle's size and SHA-256
    against the manifest and runs `git bundle verify`. Then it fetches
    `refs/*:refs/rescued/*` (D-48's recipe). A failure fails the boot step before
    the worktree exists, so the next boot tries again.
  - **Why a field on create.** The design's `POST /v1/rescues/{id}/restore`
    became this field: a restore is a create, with the same checks, caller rules
    and idempotency.
- **The base.** The request may give a base. If it does not, and the bundle holds
  the old session's branch `refs/heads/agent/<session>`, the new worktree starts at
  `refs/rescued/heads/agent/<session>`. Otherwise it starts at origin's default
  branch.
  - A rescued snapshot is never the base, asked for or not: a rescue branch
    (`refs/rescued/heads/rescue/…`, D-10 step 1's uncommitted work and untracked
    files) or a stash entry (`refs/rescued/agentd-rescue/…`). It can hold secrets,
    and the session's branch may be pushed. The API refuses such a base, and so does
    agentd's check of the session document, which the operator runs before it builds
    a pod. A snapshot stays a ref to look at, and `agent-run rescue restore` says so.

## 5. Rolling updates

### 5.1 Operator, broker and keeper upgrades never touch sessions

Rules, each enforced by a test in the operator's CI:

- No owner reference from any session object to the operator Deployment (D-03).
- The operator never deletes a pod whose `AgentSession` exists and is `Running`,
  except in the `Draining` and `Suspended` transitions.
- Reconcile is level-based. A fresh operator reads `AgentSession` status and pod
  state and resumes. Nothing is kept only in operator memory.
- CRDs live in their own Flux Kustomization, `prune: disabled`. A CRD version change
  ships as a new served version with conversion, never a delete and re-create.
- The keeper writes Secrets on a schedule with a wide margin (gh token: minted every
  40 min, valid 60 min). A keeper outage shorter than 20 minutes is invisible.
- The broker keeps no state outside `AccessGrant` objects. A broker restart or
  outage stops new grants only; active kube grants keep working until their tokens
  expire, and the operator deletes expired egress grants as a backstop.
- The same rules hold for tool pods: they are owned by their `ToolSession` or pool,
  never by the operator Deployment.

Phase 1 proves this: run `kubectl rollout restart deploy/dev-env-operator` while a
task session is mid-turn. The task must finish untouched.

**D-45 (2026-10-06, plan 01 step 2). Deleting an `AgentSession` is a reap. A
finalizer holds the session and its volume until rescue, and one guarded function
deletes pods.**

- **The finalizer.** The operator puts `dev-env.haynesops.com/rescue` on every
  session before it creates anything for it, and creates the session's volume with
  the same finalizer. The API server keeps an object that has a finalizer, and the
  garbage collector deletes a pod or a volume only once its owner is gone, so it
  never reaches them. A direct delete of the volume, or a foreground cascade, leaves
  it terminating with its data until archive lifts the finalizer.
- **A deleted session is reaped, never cascaded:** rescue, then suspend (the pod
  goes), then archive (the volume goes once the bundle is verified, D-10), then the
  finalizer comes off. Rescue is plan 01 step 5 (D-48 and D-51 built it). Until it
  lands, a deleted or suspended session keeps its pod and volume, and the condition
  `RemovalBlocked` says why (`DeleteNeedsRescue` or `SuspendNeedsRescue`). A deleted session that never got
  a pod or a volume has nothing to rescue and goes at once. The operator checks that
  against the API server, not its cache, so a volume the cache has not seen yet
  cannot lose its owner.
- **One delete path.** `deletePod` is the only function that deletes, and only after
  `podRemovalAllowed` allows it: in the Draining transition (plan 04) or the
  Suspended one after a rescue. `releaseSession` is the only function that lifts the
  finalizer. `TestOnlyTheGuardDeletes` reads the package's source and fails on any
  other delete or finalizer removal, so a new path cannot land without a change to
  that test, where review sees it. *Scope (2026-10-12, #91 history-07):* the scan
  reads syntax, not types, so "any" means the forms it knows. It catches the
  deletes and finalizer or owner-reference releases that
  `TestGuardScanCatchesReleaseWrites` lists in
  `internal/controller/testdata/guardscan`: a patch naming finalizers or
  ownerReferences in a function or through a package-level constant, the
  setters, an assignment to the lists or to `.ObjectMeta`, an in-place slices
  edit, a patch of (or a `*x =` from) an object built in the function, and a
  whole-object Update. It does not follow values across functions or packages;
  that test names those gaps, and review still covers them.
- **What stays in a human's hands** (3.4: destroying unrescued work needs a human
  with `kubectl`): removing the finalizer from the session and from its volume, then
  deleting them. A foreground cascade (`kubectl delete --cascade=foreground`) still
  lets the garbage collector delete the pod, though not the volume: the running
  process is lost, the work on the volume is not. An orphan delete strips the owner
  references; the operator then treats the pod and the volume as not its own, leaves
  them alone and reports them. Agents cannot do any of this: they have no write on
  the `dev-env.haynesops.com` objects or in `dev-agents` (6.11).
- **RBAC.** The session finalizer needs nothing new (the operator's own CRD group).
  Archive must also lift the volume's finalizer, so plan 01 step 5 adds `patch` on
  PVCs in `dev-agents` to the operator's row in 6.11.

*Amended 2026-10-12 ([ADR-005](../adrs/005-private-home-expiry.md), Q-31;
[DESIGN-025](025-private-home-expiry.md) sections 6.5, 6.6 and 11): the one delete
path gains one exception for the HOME expiry of a private Session. The guards
admit the removal of its ended executor Pod (termination recorded), the delete of
its HOME (archive verified, `Deleting` recorded, UID and resourceVersion
preconditions) and the release of the Session (`Expired` recorded, no Pod, no
claim), each in one named function that `TestOnlyTheGuardDeletes` lists. Canary
originals are never admitted. The only Pod patch is the stop request,
`stopPrivateExecutor`, for a Reaping Session with no owner hold, after a
confirmed stop intent. Corrected the same day
([ADR-006](../adrs/006-private-home-expiry-corrections.md), D-87): a fifth
exception, `expiryHoldRemovalAllowed`, removes the expiry's own hold pod once
nothing needs it, because `podRemovalAllowed` refuses every Pod of a protected
private Session before it reaches `holdRemovalAllowed`. Every HOME delete
attempt, retries included, re-verifies the archive first.*

Rationale: 5.1 forbids deleting a Running session's pod outside drain and suspend,
and D-10 puts rescue before any loss. Owner references alone hand that decision to
the garbage collector the moment the session object goes; the finalizer keeps it
with the operator, and the guard keeps it in one place.

### 5.2 New image or config reaches running sessions

The revision is the hash of the template ConfigMap (D-04). New sessions always start
on the current revision. A running session on an older revision is **outdated**.

Policy (**Q-03**, Tom 2026-10-06): **drain on idle, then resume the conversation on
the new version.** Summoned sessions (3.7) are the exception: they are short, they
belong to an unattended caller, and an escalation that sits idle is waiting on Tom.
They are never drained; each runs to its outcome on the revision it started on
(V-13).

**New-sessions-only rollout, source mechanism 2026-11-04 (OpenProject #385, DR1
rounds 2 and 3; default off).** The templates may name one image in
`rollout.newSessionsOnlyImage`, and it must equal the templates' `image`. While
it is set, automatic revision drain is off for every session: no session is
marked `Draining`, no dry-run or stop runs, and a pending `Draining` mark
without a recorded stop is cancelled at the next reconcile. A matching
already-stopped proof still finishes its recovery. A reconcile that read the
templates before the hold landed can still finish its own stop in that one
pass. New sessions start on the current revision as always, and each outdated
session moves to the new revision only through its own suspend and resume
(D-09's idle suspend included) or a reap. The field is not part of the
revision, so adding or removing it marks no session `Outdated`.

It fails safe and is visible:

- A set value that differs from `image`, by even one character, makes the
  templates invalid. The parse error names both values. Every session with a
  pod then reports `Outdated` as `Unknown` / `TemplatesInvalid` with that
  error, and nothing drains. So a set field never silently stops holding: a
  later image bump must either set the field to the new image (hold again) or
  remove it (resume Q-03). The haynes-ops Renovate rule for the templates
  image matches only the `image:` line, so a Renovate bump never updates the
  field: every later bump PR must update or remove it by hand, or the
  templates are refused and the work below waits.
- While the templates are invalid, nothing is lost, but this is what happens:
  - waits until they are fixed: new sessions, resumes, replacement pods for
    preempted or evicted sessions, any rescue that needs a hold pod (a reap
    or archive of a session with no pod included), and private HOME expiry;
  - refused: coordinator task creates, portal launches and the managed-launch
    budget check;
  - paused: archive timers on the templates' default window and D-09's idle
    suspend timer;
  - not finished: a drain whose stop was already recorded; its pod, whose
    agent is already stopped, stays until the templates are fixed;
  - still working: an owner's suspend and reap of a session with a running
    pod, heartbeats, and API reads.
- While the hold is active, every outdated session reports `Outdated` `True`
  with reason `OlderRevisionHeld` and a message that names the field, and the
  operator logs once, when it loads templates whose hold state differs from
  the last it logged, whether the hold is active and for which image.

Deploy order and rollback:

1. The operator that knows the field runs on both replicas before any
   templates file carries it. An older operator refuses the file (strict
   parsing): new sessions wait `Pending`, running ones are left alone.
2. The field lands with the image bump it holds, or before it with the
   current image; never in the same change as the operator pin.
3. While the field is set, the operator is never rolled back below this
   change; the older one refuses the file.
4. Removing the field resumes Q-03 at once for every outdated session, the
   ones the hold kept included. So does a templates revert that removes it. A
   PR that removes it is a rollout and needs the same review.

This is **not** Q-03 as published. For the image it names it is option B ("new
sessions only"), which Tom did not choose; Q-03's default, option A, is
unchanged for every other image. It exists because, for agents up to 2.89.x,
the operator cannot prove the idle moment that A's "a busy turn is never cut"
assumes: the drain checks a heartbeat up to 60 s old, then the existing stop
runs unconditionally, and a coordinator that is idle can still have native
background subagents and shells that the drain kills. Setting the field is a
per-rollout deviation from Q-03 and is recorded in the templates PR that sets
it; this source change sets nothing.

Drain on idle (Q-03's default, whenever no hold is set) runs these steps:

1. The operator marks the session `Draining` only when it is idle (4.2).
2. agentd `prepare-restart` records the agent session id, mode, model, effort and
   Remote Control name on the volume.
3. The operator deletes the pod and starts a new one on the new revision with the
   same volume. agentd resumes the conversation (`claude --resume`,
   `codex resume`, opencode's session resume).
4. A session that stays busy for 72 h after going outdated gets a message asking it
   to reach a stopping point; nothing is forced. Tom gets one Pushover line if it is
   still outdated 24 h after that.

A busy turn is never cut. Background processes (a dev server, a watch) do not
survive the restart; they are rare in an idle session and the agent restarts them.
Active grants and leases survive a drain: they belong to the session, not the pod,
and the operator re-labels the new pod and agentd re-installs grant tokens.

**Source note, 2026-10-17 (superseded for `waiting` by the 2026-11-04 note below).** Q-03 is unchanged. This slice's idle moment is the
agent reporting idle or waiting, with no attached client. `status.agent.attached`
is the heartbeat's client count. `status.restart` stores the conversation id, the
pod UID, the session generation, and whether the stop was attempted, from a
no-side-effect read of the launch record (`agentd ctl prepare-restart --dry-run`). The existing stop runs only after
that proof is stored and a live in-pod attach count is zero. A dry-run that
cannot count clients leaves the count unset and does not stop the agent. A
stop exec that fails after that proof is stored still deletes the pod, so the
session is not left on the old revision with no agent. A later delete that
fails retries the delete while that proof matches this pod, including after
the agent has exited. The 72h session
message and the Pushover line are deferred: they are not sent. D-50 egress stays.

**Remote sessions, 2026-10-19 (story 110 T19; historical, superseded for automatic remote drain by the 2026-10-28 source ruling below).** A remote Claude session drains
like any idle interactive one. Its pod, even one a later boot started through the
resume path, keeps `launch.json` (the first launch) beside `resume.json`, and the
read takes the conversation from `launch.json`. For Claude that id is chosen at
launch, before the CLI has written anything, so the read counts it only once the
conversation's transcript exists. This holds for every Claude launch, not only
remote ones. A session that has never had a turn is
therefore not drained (`DrainNeedsRestart`, the pod stays): `claude --resume` of an
id the CLI never wrote would fail. A Codex remote host is never drained
automatically. Its agentd reports `busy` for as long as the daemon is live, and no
phone-turn signal exists to wait for, so it is never idle. Upgrade it by hand with
`agent-run suspend <name>` then `agent-run resume <name>`; the HOME, and with it the
phone enrolment, stays on the volume. If an eligible session sits `Draining` with
`status.restart` empty and operator logs say `unknown field "status.restart"`, the
installed AgentSession CRD is older than `config/crd/` and the API server prunes the
proof: sync the CRD copy in haynes-ops first (it was missing `status.restart` and
`status.agent.attached` on 2026-10-19).

**Remote upgrade source ruling, 2026-10-28.** An automatic CLI, image or template revision alone does not stop user remote-control sessions for being idle, waiting or disconnected. A pending drain without a recorded stop is cancelled; a matching already-stopped proof continues the existing recovery path. Explicit owner-authorized checkpoint and suspend/resume remain the existing manual adoption mechanism; this ruling adds no command or grant. Actual history and Remote Control pairing retention require separate acceptance and are not proven by this source change.

**Waiting is not idle, source note 2026-11-04 (OpenProject #385, DR1).** Q-03
is unchanged: drain waits for an idle moment, and a busy turn is never cut. An
agent that reports `waiting` has not ended its turn. Claude reports it while a
question or a permission prompt waits for a person, so stopping it then cuts
the turn and drops the pending question. The drain moment is therefore the
agent reporting `idle` with no attached client, for every session type that
drains. The fresh session read before the proof write and before the stop
checks it again. If the last heartbeat stored before the stop is recorded
(the `Stopped` write) shows the agent waiting or busy, or a client attached,
the agent is not stopped: the pending `Draining` mark is cancelled and the pod
stays. Two windows remain. A heartbeat stored after the `Stopped` write and
before the stop exec is not seen; that is milliseconds. And the check is only as fresh as
the stored heartbeat, which agentd posts every 60 s: the dry-run reads the
live attach count but not Claude's live status, so an agent that starts a turn
and asks a question after its last heartbeat and before the stop is still
stopped. Busy has had the same windows since the 2026-10-17 note. Closing it needs the dry-run to
report the live status; that is an agentd change and a follow-up. A matching
already-stopped proof still finishes its recovery, as for remote sessions.
Idle task and idle local sessions still drain.

**Proposed, not ruled (2026-11-04, OpenProject #385, DR1): no automatic drain
for running local sessions.** An idle local coordinator can still have native
background subagents or shells running, and a drain kills them. Excluding
running `local` sessions from automatic revision drain, as remote sessions are,
would move them to option C of Q-03 ("only on explicit restart"), which Tom
did not choose, and would change ADR-001's ratified rolling-update rule
("running sessions move on their next idle moment and resume"). That needs
Tom's ruling and a new ADR; the source does not do it. A narrower change that
keeps Q-03 is to count live native background work as busy, which needs an
agentd signal that does not exist yet. Until one of these lands, an outdated
idle local session drains at its next unattached idle moment, so a template
change still needs its owners ready (or a client attached) before it merges.

### 5.3 What this changes for Renovate

v1's image bumps are manual-only because a roll kills every session
(`.renovate/autoMerge.json5`, 2026-07-20). With drain-on-idle, the v2 image (tag line
`2.x`) can auto-merge like any other own image once phase 4 ships. The Dockerfile
tool group keeps its single grouped PR. User remote-control sessions are excluded from automatic revision drain under the 2026-10-28 source ruling.

## 6. Shared state, item by item

| State | v1 | v2 | Trade-off |
|---|---|---|---|
| Claude static token (`CLAUDE_CODE_OAUTH_TOKEN`, about 1 year, no refresh) | env from ExternalSecret `dev-env-claude` | Same Secret, env in every session pod | Safe in many pods: it never rotates. Cannot register Remote Control. |
| Claude Max login (`.credentials.json`, rotating refresh token, lapses about 30 days after each `/login`) | on the PVC, shared by the Remote Control sessions | Keeper owns it; Remote Control pods get an access token only (6.2) | Needs spike S-1. Fallback: one coordinator host pod. |
| Codex login (`auth.json`, rotating refresh token) | on the PVC | Codex hub owns it first; then the keeper, since S-3 passed (6.3) | Codex work runs in the hub until step 2. Pods then get an access-token-only `auth.json`. |
| GitHub App token | sidecar per pod, PEM in the sidecar | Keeper mints into one Secret; pods mount it (6.4) | PEM in one place; one mint for the fleet. |
| MCP server registration | dev-init, once per pod boot | agentd, once per session pod boot (6.5) | Same mechanism, same ConfigMap. |
| Repos and worktrees | 256Gi RWO volume, canonical clones + 137 worktrees | `gasha01-rbd` volume per session + small shared CephFS (6.6) | Q-05, decided 2026-10-06. |
| Claude memory (`~/.claude/projects/*/memory`) | on the PVC, shared by all sessions | Shared CephFS, linked into each pod (6.6) | Same visibility as today. |
| Remote Control, phone, standby | per session; post-ready keeps one standby | per session pod; operator keeps one standby (6.7) | Unchanged for Tom. |
| ListAgents and SendMessage | Unix sockets in `/dev/shm`, one pod | Native inside a pod, native between Remote Control sessions, relay otherwise (6.8) | No cross-pod inbox for headless tasks. |
| declare-activity | JSON files on the PVC, read by dev-env-ops over `kubectl exec` | `Activity` resource via the API (6.9) | Limits enforced server-side. |
| Summoned sessions | `dev-env-ops` executor polling the `upgrade-work-orders` ConfigMap; unauthenticated writers | The operator API, authorized per caller by `CallerPolicy`; lanes, watchdogs and the digest in the operator (3.7) | Callers change their scripts to call the API, one at a time (plan 10). |
| Egress | one CNP for the pod, about 115 names | Web and platform tiers for every pod; the controlled tier by grant (6.10) | Web fetch works; what a tricked agent can leak depends on what the pod holds (Q-07). |
| Existing Headlamp task scope | accepted Headlamp exec or ServiceAccount Job on Tom's live directive for the task or access scope | equivalent access with the same live-directive requirement before removing the route; direct broker grants are a proposed mechanism, with no human route selected (D-70) | Attribution and expiry improve the mechanism; the Kubernetes powers already exist. |
| Specialised tools | fixed Deployments in `dev` (Blender, audio) | `ToolPool` and `ToolSession` in `dev-tools` (8.1) | Start on demand, stop when idle. |

### 6.1 Claude static token

Unchanged in substance. `dev-env-claude-secret` is copied into `dev-agents` by an
ExternalSecret and injected as env into every session pod for `task` and `local`
modes, summoned `task` sessions included. Many pods may use it at once: it has no
refresh token, so there is nothing to race. It is inference-only, so it never
registers Remote Control (6.2). It counts against the same Max plan windows as
everything else; the plan's own wall is the limit, and `agent-run fleet` shows it
(section 7.3).

**Its age is tracked** (V-12, R-01 F-07). One setup token carries every automated
path today, it lives about a year (the current one to about 2027-07), and nothing
warns before it dies. Its 1Password item gets a `minted` field, synced with the token.
The keeper reports the mint date and days left in `GET /v1/auth` and on the console,
and pages Tom at 30 and at 7 days. When it dies, no v2 path falls back to metered:
creates fail with `503 plan credential unavailable` (3.7).

### 6.2 Claude Max login and its monthly renewal

This is the hard part. Research note
[R-02](../research/R-02-remote-control-identity.md) has the full evidence; this
section keeps what the design needs.

**What we know.**

- Remote Control needs a full-scope `/login` credential. The CLI checks that the
  stored token's scopes include `user:profile`, and refuses inference-only tokens
  (`token_scope_limited`). **S-2 is answered: the static token cannot register Remote
  Control.** The docs say so ("Remote Control requires a full-scope login token"), the
  2.1.284 binary has the same check (2.1.292 still refused, re-probed 2026-10-06), and
  the v1 executor proved it again: all 45 of its `wo-*` and `esc-*` sessions since
  2026-09-03 ran on a credentials file synthesized from the setup token and were
  rejected (R-01, F-01).
- Remote Control is bound to the claude.ai account and organization of the
  credential, not to an IP, a hostname or a machine (R-02 section 2). Many pods can
  each run Remote Control on one Max account: v1 runs 14 at once from one login.
- The `/login` credential holds a rotating refresh token; the access token lasts
  about 8 hours, and the login lapses about 30 days after each `/login`. On
  2026-08-29, five or more sessions sharing one `.credentials.json` raced the
  rotation: one rotated, a sibling replayed the old token, and the whole token family
  was revoked mid-task. Copying that file into many pods would make this certain.
- Sharing one file over CephFS is no better: the race happened on one kernel with
  one file, and the CLI's own locks refuse to break a lock held in another pid
  namespace ([6.8](#68-messaging-between-agents)).
- **The CLI can run on a credential someone else refreshes** (R-02 5.2). It re-reads
  `.credentials.json` when the file's mtime changes, and an "auth-revive watcher"
  re-enables Remote Control when a fresh same-account credential appears. With
  `CLAUDE_CODE_OAUTH_TOKEN` and `CLAUDE_CODE_OAUTH_SCOPES` set, it builds a
  credential with no refresh token at all (spike S-1b). `CLAUDE_CODE_OAUTH_401_WAIT_MS`
  makes it wait on a 401 for a rotated env or file-descriptor token; S-1 found it does
  nothing for a credentials file. The `CLAUDE_CODE_HOST_CREDS_FILE` hook does not
  help: Remote Control refuses the kind of auth it supplies.

**Ruling (Q-11, Tom 2026-10-06).** The link Tom saw survive pod restarts is the Claude
Code auth, the Max `/login` on the v1 PVC. **The keeper is its sole owner; session
pods get access tokens only. The monthly renewal moves into the console (3.8), behind
Authentik, and replaces the chat relay.**

**D-11 (revised 2026-10-06). The keeper is the only owner of every Max login.**

- The keeper holds the refresh token and refreshes well inside the access token's
  8-hour life. It writes Secret `dev-env-claude-live` with the current access token,
  its expiry, scopes, subscription type and rate-limit tier, the account and
  organization uuids for agentd's seeding (S-6), and **no refresh token**.
  Every refresh revokes the previous access token in every pod at once (S-1), so the
  keeper refreshes once per token life, not on a short cycle, and writes the Secret
  the moment the refresh returns.
- **agentd, not a mount, writes the pod's credentials file.** The CLI writes
  `.credentials.json` itself (connector `mcpOAuth` tokens, atomic temp-file renames),
  so a read-only Secret mount would break it. agentd reads the keeper's Secret and
  merges only `claudeAiOauth.{accessToken, expiresAt, scopes, subscriptionType,
  rateLimitTier}` into the pod's own `~/.claude/.credentials.json`: mode 0600, owned
  by the agent user, by atomic rename, keeping every key the CLI owns. It watches the
  Secret and re-merges the moment it changes: until it does, every request in that pod
  meets a revoked token (S-1), so agentd's merge latency is the 401 window.
- **agentd seeds a cold home** (R-02 P-3): `.claude.json` with the onboarding flags,
  trust for the worktree, and `oauthAccount` with the account and organization uuids
  only. Without the flags a cold TUI stops on the theme, security and trust prompts
  (S-1). **`oauthAccount` is required** (corrected 2026-10-06 by S-6; this bullet said
  it was optional). Once the flags are seeded, the TUI reaches the Remote Control
  eligibility check 0.3 s after start. The check reads only the cached
  `oauthAccount`, so without it Remote Control is refused (`no_organization`, "--rc
  flag ignored"). S-1's unseeded run registered only because its onboarding prompts
  gave the CLI's own profile fetch time to land. The keeper puts both uuids in
  `dev-env-claude-live`; it reads them from its login's profile. agentd never copies
  `machineID`, `replBridgePlaceholders` or `sessions/*.json` between pods.
- **Environment rules.** Remote pods unset `CLAUDE_CODE_OAUTH_TOKEN`, as v1 does. No
  pod sets `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, `DISABLE_GROWTHBOOK`,
  `DISABLE_TELEMETRY` or `DO_NOT_TRACK`: the first two turn Remote Control off, and the
  last two switch the CLI to a check that wants a refresh token.
- A pod can never rotate the token, because it never holds the refresh token; with
  none, the CLI never tries (S-1). The worst case is one failed turn ("OAuth token
  revoked · Please run /login") when a request lands between a keeper refresh and
  agentd's merge. The session and its Remote Control entry carry on, and the next
  turn works. An unattended session would wait for that next turn, so **agentd
  resumes it** (added 2026-10-06 after S-1): after each merge, if the session's last
  turn ended in that error since the previous token was revoked, agentd sends one
  `continue` turn. Plan 03 picks the signal (the transcript or the session record)
  and tests it.
- **Trusted Devices stays off** on Tom's account (R-02 5.3). With it on, every pod
  would enrol as its own device, email Tom, and need a sign-in from the last 18 hours.
  Turning it on would need its own design pass.
- **Two v1 logins to absorb.** v1 has the dev-env pod's login, and since Tom's ruling
  on haynes-ops #3414 (2026-10-06) `dev-env-ops` has a second monthly login of its own,
  so its `wo-*` and `esc-*` sessions can register Remote Control. In v2 the keeper
  holds **one** login of its own, made fresh with `/login` in phase 3, and serves every
  remote pod, interactive or summoned. A second login bought separation from the
  refresh race, which the keeper removes. Nothing is copied from v1: moving a live
  refresh token would give it two owners for a while. Each v1 login is retired with
  its pod (the dev-env pod at cutover, plan 05; `dev-env-ops` when its callers move,
  plan 10) and simply lapses. Until then Tom renews up to three logins a month; the
  console makes each one a page, not a chat relay.

**Spike S-1** decides whether the target works (backlog 00 has the steps): an
access-token-only credentials file on a cold home; a newer access token picked up
from disk without a restart; quiet, harmless behaviour when the CLI wants to refresh;
the 401 window after a keeper rotation; the env-token variant S-1b; and the request
bodies confirmed with `--debug-file`.

**S-1 result (2026-10-06): the target holds, with one caveat.** CLI 2.1.292, in the v1
pod; backlog 00 has each step.

- An access-token-only credentials file on a cold home registers Remote Control, with
  no `.claude.json` seeding. The CLI fetched the profile (`oauthAccount`) and its
  feature flags (`cachedGrowthBookFeatures`; the debug log names GrowthBook as the
  source) and wrote both into `.claude.json` itself. S-6 found that this needs the
  onboarding prompts' delay: with the onboarding flags seeded, the check comes first
  and refuses, so agentd seeds `oauthAccount` (the seeding bullet above).
- A merged token is used by the next request, with no restart. One presence pulse
  sent in the same instant got a 401; the next one succeeded.
- **The caveat: a refresh revokes the previous access token at once** (revoked on the
  first check, 22 s after a v1 refresh). A request that meets the revoked token fails
  its turn after two tries, in about 2 s. The binary shows that on a 401 the CLI
  re-reads the stored credential once, so a merge that lands before the 401 should
  rescue the request (not measured). `CLAUDE_CODE_OAUTH_401_WAIT_MS=60000` changed
  nothing for a credentials file: per the binary, its wait polls only for a rotated
  `CLAUDE_CODE_OAUTH_TOKEN` or file-descriptor token. agentd's merge
  latency is therefore the window, and the D-11 bullets above keep it short.
- With no refresh token the CLI never tries to refresh, whatever `expiresAt` says (an
  expiry inside its 5-minute margin, or already past, still sends the token). A
  revoked token ends in an error. Nothing wrote a credentials file.
- S-1b registers too, without `CLAUDE_CODE_SUBSCRIPTION_TYPE`. It stays the fallback:
  its 401 wait would poll for a new env token, which a running process cannot get.
- `--debug-file` confirms R-02 2.1's first path by endpoint (`POST /v1/code/sessions`,
  `/bridge`, the worker event stream, `/client/presence`, `/archive` on `/exit`) and
  shows no `/v1/environments/bridge` call. It does not log bodies, so the body keys
  stay as read from the binary.
- Side results. The bridge's worker JWT lasts 46800 s and is re-minted with the OAuth
  token 25 minutes before it lapses; the spike's run did not reach that point, so
  plan 03's acceptance covers a session older than 13 hours. `/exit` archived the
  entry (`archive=200`) on an access token alone, a data point for S-15. Without
  `XDG_RUNTIME_DIR` the CLI puts its messaging socket under `/tmp` and refuses one with
  no sticky bit, which 3.6 already handles.

**Fallback if S-1 fails: a coordinator host.** S-1 passed, so this stays the fallback
for a CLI release that breaks the target (section 14). One long-lived session pod of kind
`coordinator-host` (size L, workers only, CPU-limited) owns `.credentials.json` on its
own volume, exactly as v1 does, and runs every Remote Control session as a tmux
window. Coordinators dispatch heavy work to task pods with `agent-run`, as the
coordinator rules already ask. Summoned `remote` sessions (3.7) then also run as
windows there. Fewer processes share the rotating credential than in v1 today.
Identity does not force this fallback; only the refresh token does.

**Renewal ceremony.** Tom opens the console's **Claude login** page (3.8). It shows
days left. "Renew" asks the keeper to start `claude auth login` where the credential
lives (keeper, or the coordinator host in the fallback); the page shows the sign-in
link; Tom signs in on his phone and pastes the code the page asks for; the keeper
finishes and the page shows the new expiry. The link and code are secrets for the
life of the flow: the console and keeper never log or store them, and nothing writes
them to git. `agent-run auth login` and `auth code` stay as a laptop fallback for
when the console is down. `claude-login-check` becomes `agent-run auth status`, and
the daily page at 7 days or fewer moves from v1's auth-watch sidecar into the keeper,
with a link to the console page.

### 6.3 Codex

**Target update, 2026-10-09 (D-74):** Tom now requires multiple Codex remote pod
links with shared project/workspace files. The single-hub stages below record
the earlier plan; D-80 defines the first two-coordinator route. Current v2
Codex creation remains disabled. Private enrollments and one refresh owner are
still required; a shared provider home is not the requested workspace.

**D-78 (2026-10-09 America/New_York). Keeper-owned Codex auth delivery.**
Implement the S-3 access-only path for multiple private remote hosts, disabled
until reviewed deployment and actual acceptance. A bounded pinned native-login
helper shares only dedicated temporary staging with the keeper. Each fresh
attempt is privately bound to the current keeper; the main keeper adopts the
completed login and becomes its sole refresher. It never copies v1 auth.
Persist refresh intent before dispatch, prove sufficient remaining Lease budget,
cancel on loss, and persist replacement material before access publication.
Ambiguous dispatch/response/persistence requires fresh login without replay.
Only access tokens and generation metadata reach hosts; agentd replaces private
auth files atomically without restarting their daemons. The initial CLI ceremony
preserves the target console renewal ruling. Exact helper, journal, control and
acceptance boundaries are recorded in
[the authentication workflow](../../../../docs/keeper-codex-auth.md).

Immediate real-refresh acceptance uses a private authenticated `refresh-once`
action with the caller's expected positive generation. It bypasses only the
normal due-time check and uses the same serialized intent, Lease budget,
one-shot transport, confirmed replacement and publication transitions. A changed
generation, live login reservation, unresolved intent or halted worker refuses;
duplicate requests cannot rotate an already advanced generation. Expiry and the
automatic schedule stay unchanged. Source tests and actual running-client
propagation are required before calling refresh accepted.

**D-80 (2026-10-09 America/New_York). Two persistent Codex coordinators.**
The first owner test uses two independently enrolled, private-home Codex hosts
with read-only shared project/task mounts. Native app threads run on the chosen
host; they request managed writable Claude/Codex tasks through the operator API,
not assumed automatic tool forwarding. Two GitOps `OnDelete` StatefulSets keep
stable hostnames and retained RWO homes without automatic active-host rollouts.
Pinned native startup, version/updater checks, access-only reload, scoped
coordinator API identity, task native resume and actual phone-question acceptance
are defined in [the host workflow](../../../../docs/codex-coordinator-hosts.md).
The pilot keeps existing task OPERATOR rights and explicit dev-profile mounts;
it does not register hosts as broad trusted Clients or reduce effective parity.
No runtime host is enabled by this design.

**What we know** (pinned Codex 0.160.1; observed S-3 results):

- `auth.json` refreshes with a rotating token. The binary carries the error "Your
  access token could not be refreshed because your refresh token was already used",
  so the single-owner rule applies to Codex too.
- Phone control is one per-machine daemon (`codex remote-control`), not per session.
  The phone shows the name stored at first enrolment; the enrolment lives in the
  `~/.codex` state database.
- An `auth.json` that holds the access token and an empty refresh token runs `codex
  exec` and the remote-control app-server (S-3, codex 0.160.1). `codex login
  --with-access-token` and `CODEX_ACCESS_TOKEN` do not take that token: they take an
  Agent Identity JWT or an `at-` personal access token. (Corrected 2026-10-06 by S-3;
  this bullet said they ran on an access token alone.) The tested access token
  lived 10 days; future refresh timing must use the actual observed expiry.
  Codex refreshes it within 5 minutes of its `exp`, or after a 401, and reloads
  `auth.json` from disk before either.
- `codex queue` puts a message into an existing session. `codex exec-server`
  (experimental) registers a WebSocket exec-server as a remote environment for the
  daemon's threads.
- `/etc/codex/requirements.toml` pins approval `never` and sandbox
  `danger-full-access` for every thread, the phone's included.

**D-12. Codex in v2:**

- **Codex hub.** One long-lived session pod of kind `codex-hub` runs the
  remote-control daemon and keeps its single enrolment on its own volume, so the phone
  keeps one stable computer entry across upgrades (Q-11, Tom 2026-10-06). That is how
  Codex survives restarts, and it differs from Claude: the enrolment is a row in the
  hub's `~/.codex` state database, named after the host at first enrolment, while a
  Claude Remote Control session is bound to the account. The hub has the fixed
  hostname `codex-hub` (R-02 P-12), so a re-enrolment after a lost volume shows a
  readable name, not a pod hash. It is drained like any session: resume brings the
  daemon back on the same enrolment.
- **Auth, step 1:** the hub owns `auth.json`, as v1 does today. Codex work runs in
  the hub (CPU-limited, workers only) until step 2. The hub's login is made fresh
  with the codex login ceremony (`POST /v1/auth/codex/login`, normally from the
  console), never copied from v1. v1's `codex-remote` daemon keeps refreshing its own
  file until cutover, so a copy would give one token family two owners. (Added
  2026-10-06.)
- **Auth, step 2 (spike S-3):** the keeper owns the Codex refresh and distributes
  access tokens; Codex task and local sessions then run in their own pods.
  **S-3 passed on 2026-10-06** (backlog 00), so the build takes step 2. How it works,
  from S-3:
  - The keeper holds the Codex login and is the only process that refreshes it. It
    writes Secret `dev-env-codex-live` with `id_token`, `access_token`, `account_id`
    and the token's `exp`, and **no refresh token**.
  - **The keeper's login is its own**, made with the codex login ceremony and never
    copied from the hub's or v1's `auth.json`. As in 6.2, nothing with a live refresh
    token moves. The switch from step 1 happens on a hub drain: agentd writes the
    access-token-only file before the daemon starts. That overwrite drops the hub's
    step-1 refresh token, and that login lapses. v1's login is retired with the v1 pod
    at cutover (plan 05). (Added 2026-10-06 from the PR #26 review.)
  - **agentd writes the pod's `~/.codex/auth.json`** from that Secret: `auth_mode:
    chatgpt`, those three fields, `refresh_token: ""` (a required field), mode 0600, by
    atomic rename. It does not use `codex login --with-access-token`, which refuses
    this token. The codex hub runs on the same kind of file: S-3's unpaired
    remote-control app-server enrolled and connected on it in 1.4 s.
  - A running codex keeps its cached token until 5 minutes before that token's `exp`,
    or until a 401. Then it reloads `auth.json` and uses a changed file, with no
    restart: in S-3, remote control reconnected 4 s after the rename.
  - **The keeper refreshes early, not at codex's 5-minute mark:** about a day before
    `exp`, and it writes the Secret at once. Its lead time must exceed agentd's worst
    merge latency plus those 5 minutes. A pod whose file still holds the old token
    inside that window, or past `exp`, calls the refresh endpoint about three times a
    second with its empty refresh token (85 calls in 26 s in S-3) until the file
    changes. That cannot harm the login, but it is noise, and past `exp` every turn
    fails.
  - S-3 did not test whether a refresh revokes the previous access token. Either way,
    a 401 makes codex reload the file, so agentd's merge latency is the window, as for
    Claude (6.2).
  - Remote control enrols one server per `installation_id`, named by the hostname with
    no override. The CLI cannot remove an enrolment. Both facts are reasons for the
    hub's fixed hostname and its own volume.
  - `account/login/start` with `chatgptAuthTokens` (the client supplies tokens and
    answers refresh requests) exists in 0.160.1, but the source marks it OpenAI
    internal only, so the design does not use it.
- **Isolation, step 3 (spike S-4):** hub threads execute inside a per-session pod
  through `codex exec-server`. This fixes v1's "the phone picks the directory and
  bypasses per-worktree isolation".
- `requirements.toml` is mounted at `/etc/codex/` in every session pod, from its own
  ConfigMap `dev-env-codex-requirements` (D-49).
- agentd renders `[mcp_servers.*]` from `mcp.json` (v1's `mcp-json-to-codex-toml.sh`,
  ported), so both agents keep one MCP list.
- Updates stay pinned to the image's `CODEX_VERSION` (Tom, 2026-09-10). With `tini`
  reaping, the self-updater's zombie problem is gone, but the pin policy stands.

### 6.4 GitHub App token

**D-13.** The keeper mints a haynes-dev-bot installation token every 40 minutes
(valid 60) with the same down-scoped permission set as v1's refresher, and writes it
to Secret `dev-env-gh-token` in `dev-agents`. Session pods mount that Secret as a
directory at `/creds`, so `/creds/gh_token` and the git credential helper work
unchanged, and agentd's gh wrapper reads the file at each call (D-42). v1's per-shell
`GH_TOKEN` export is dropped (D-49). The PEM exists only in the keeper.

Trade-off: one token is shared by the fleet, and a kubelet sync takes up to about two
minutes. The 20-minute margin covers that. A per-pod sidecar would put the PEM in
every pod, which is worse.

**The ops bot.** Summoned sessions keep v1's narrower GitHub identity. The keeper also
holds the `haynes-ops-bot` App key and mints its token (haynes-ops only; contents,
pull requests, issues; no workflows) into `dev-env-ops-gh-token`, which only
`ops`-profile pods mount (D-18). They never get the 23-repo dev bot.

**D-52 (2026-10-06, plan 01 step 6). The minimal keeper: what it mints, where it
writes, when it refreshes and retries, how it stays the one owner, and what
haynes-ops gives it.**

- **Shape.** `dev-env-keeper` (D-38) runs a controller-runtime manager with no
  controllers, for its Lease, its probes and one Runnable, `internal/keeper`, that
  runs only on the leader. Its writes go through an uncached client, so it never
  lists or watches a Secret. Each credential is a Job with its
  own schedule. Plan 01 has one, the haynes-dev-bot installation token. The Max
  login (D-11), the Codex login (D-12) and the ops bot's token (above) come later as
  more Jobs, and so do the HTTPS endpoint for the operator (6.10, 6.11) and the
  expiry pages (6.1, 6.2).
- **The App.** The keeper reads the App from a directory, `--github-app-dir`
  (default `/etc/dev-env-keeper/github-dev-bot`): the mount of Secret
  `dev-env-keeper-github-dev-bot` in `dev-env-system`, which an ExternalSecret fills
  from v1's 1Password item `github-dev-bot`. Its files: `client-id` (property
  `GITHUB_BOT_APP_CLIENT_ID`; the JWT's issuer), `app-id` (`GITHUB_BOT_APP_ID`; the
  issuer only when there is no client ID), `installation-id`
  (`GITHUB_BOT_APP_INSTALLATION_ID`) and `private-key` (`GITHUB_BOT_APP_PRIVATE_KEY`,
  PEM, PKCS #1 or #8). It reads them at every mint, so a key rotated in 1Password
  arrives with the kubelet's next sync of the mount, without a restart. Only the
  keeper mounts that Secret. The App is haynes-dev-bot, App ID 4291021, installed on
  all of Tom's repositories.
- **The mint is v1's.** A JWT (RS256, dated 60 s back, 10 minutes of life) for
  `POST /app/installations/{id}/access_tokens`, with v1's down-scoped set as the
  default of `--gh-token-permissions`: contents, pull requests, workflows and issues
  write; checks and actions read. On 2026-10-06 the App also holds `secrets: write`,
  which the down-scope keeps out of every pod. A permission the App lacks makes
  GitHub refuse the mint with 422, so a new one is granted on the App and approved
  on the installation before it is added here.
- **The write.** One JSON merge patch on `dev-agents/dev-env-gh-token` sets
  `data.gh_token` (the token and a newline, as v1's file) and the annotations
  `dev-env.haynesops.com/expires-at` and `dev-env.haynesops.com/written-at`, with
  field manager `dev-env-keeper`. The API server applies a patch as one update and
  the kubelet swaps a mounted Secret's files in one step, so a reader never sees half
  a token. The keeper never creates, lists or reads the Secret: GitOps creates it
  empty and the Role names it. A missing Secret is an error that says so, retried.
- **The schedule.** A mint as soon as the keeper leads, then again after 40 minutes
  or two thirds of the token's life, whichever is sooner, and never sooner than
  30 s. After a failure it retries in 10 s, doubling to at most 5 minutes, each wait
  varied by up to a fifth either way: eight attempts inside the 20-minute margin.
  Its state is in memory only. A new keeper mints at once and never trusts what an
  earlier one wrote; a mint costs nothing, and old tokens stay valid until they
  expire.
- **One owner, almost always.** One replica with `Recreate`, and leader election on
  the Lease `dev-env-keeper.dev-env.haynesops.com` in `dev-env-system` (15 s,
  renewed within 10 s). A second keeper, such as a pod on a partitioned node that
  has not stopped, waits. A keeper that loses the Lease exits. One that stops
  releases it, so the next takes over at once. An envtest suite shows this as the
  keeper's ServiceAccount, with exactly the Roles below. Leader election does not
  fence writes, so this makes a second owner unlikely, not impossible: a keeper
  paused past its renew deadline with a refresh in flight can complete it after the
  next leader has started. The window is the 5 s between the renew deadline and the
  Lease's end, longer with clock skew. For the gh token that is harmless, since two
  mints are two valid tokens. For a rotating refresh token it is not, so plans 03
  and 04 fence each refresh: right before the call, the keeper re-reads its Lease
  and refreshes only if it still holds it with more than the call's timeout left.
- **Health.** `/healthz` and `/readyz` on 8081. Ready means every credential holds
  a value this process wrote and none has expired. A keeper that does not lead, or
  whose mints have failed for a token's whole life, is not ready, so the cluster's
  pod-not-ready alert covers a dark gh token until the keeper pages on its own. No
  metrics of its own: controller-runtime's serve on 8080, which no policy admits
  yet.
- **Nothing secret in a log.** Tokens and the JWT live in a type that prints,
  marshals and logs as `[redacted]`. A refusal from GitHub logs GitHub's `message`
  only, never the body. A write error is scrubbed of the token, raw and in base64.
  The tests search every log for the token, the JWT and each line of the key.
- **RBAC, the least plan 01 needs.** A Role in `dev-agents` with Secrets `patch` only,
  on the four names; a Role in `dev-env-system` with Leases get, create and update,
  and Events create and patch (leader election records one when it takes the
  Lease). No `create`, get, list or watch on Secrets. 6.11's row also names `get`
  and `update` for the Secrets: plan 03 adds them if its writes of the Max login
  need a read or a conditional update, and otherwise drops them from the row. Plan
  01's "In haynes-ops" list carries this, the ExternalSecret and the Deployment for
  8.8 and 8.9.

Rationale: the protocol, the permission set and the file are v1's, so nothing in a
session changes, and the PEM stays in one pod. The Lease backs "one replica" with
more than a convention before the keeper holds a refresh token, and the fence that
plans 03 and 04 add closes what is left. Readiness
tied to the token, not to the process, makes a broken key or a GitHub outage show
up where the cluster already alerts.

### 6.5 MCP servers

**D-14.** Registration stays per pod: agentd runs v1's loop (`claude mcp add-json -s
user` from `mcp.json` with env expanded). The servers themselves are shared in-cluster
services (Home Assistant, Grafana, UniFi, Blender, audio, vexa, the haynesnetwork
hop) or per-session stdio children (playwright, outline). Their Secrets
(`dev-env-mcp`, `dev-env-cigar`) are copied into `dev-agents` by ExternalSecrets. Two
side effects to handle in haynes-ops: the haynesnetwork hop's CiliumNetworkPolicy
admits the v1 pod today and must also admit `dev-agents` pods, and the authoring
services' policies likewise. Tool pools (8.1) are registered differently: agentd
points each at its loopback gateway, so a tool pod can move or sleep without
re-registration.

### 6.6 Repos, worktrees and storage

**Ruling (Q-05, Tom 2026-10-06): a block volume per session plus one small shared
CephFS volume, and agents may also use gasha01.** "gasha01" names two things: the
Proxmox-hosted Ceph cluster, which Kubernetes uses through ceph-csi-rbd as
StorageClass `gasha01-rbd`, and the NFS server VM of the same name (VM 104 on
twin-bottom), which exports that cluster's large CephFS `hdd-nfs-repl`.

The two Ceph clusters, read on 2026-10-06:

| | In-cluster Rook Ceph | gasha01 (Proxmox Ceph) |
|---|---|---|
| OSDs | 10 NVMe, two on each control-plane node talosm01-05 | 30 HDD (10 each on HaynesIntelligence, twin-top, twin-bottom) and 2 SSD on pve04 |
| Raw size, used | 17.2 TiB, 3.2 TiB used | about 155 TiB raw (2026-08-21); pool `k8s-rbd` 0.14 % used |
| Offered to Kubernetes | `ceph-block` (RBD, default), `ceph-filesystem` (CephFS, one active MDS), `ceph-bucket` | `gasha01-rbd` only: RBD, pool `k8s-rbd`, size 3, `min_size` 2, ext4, expandable, ceph-csi-rbd 3.18.0 in namespace `ceph-csi`. The cluster also has CephFS filesystems (`k8s-cephfs`, `hdd-nfs-repl`), but no CephFS CSI driver for it runs in Kubernetes; `hdd-nfs-repl` reaches pods only as NFS from the gasha01 VM. |
| Tenants today | every household app's volumes, EMQX, CNPG and Home Assistant included | Prometheus (2Ti), Loki (128Gi); model files for Ollama, llama-server and ComfyUI over NFS |

**D-22. Where each volume lives.**

| Volume | Where | Why |
|---|---|---|
| Session home: one RWO PVC per session, default 20Gi, mounted at `/home/dev`. It holds the clone, the worktree, `~/.claude`, `~/.codex`, opencode's state and package caches. | `gasha01-rbd` | Keeps agent disk load off the in-cluster OSDs. Those OSDs run on the control-plane nodes that v2 exists to protect, and they carry every household volume: an install storm on `ceph-block` costs OSD CPU on the masters and IO for EMQX and Home Assistant. The workers are VMs on the same Proxmox hosts as gasha01's OSDs, and its capacity is effectively unlimited. ext4 on RBD caches in the node's page cache, so most small-file work does not wait on HDD seeks; spike S-8 measures how much it does. |
| `dev-env-shared`: one RWX PVC, 20Gi, mounted at `/home/dev/.shared` with `memory/` (linked into each pod's `~/.claude/projects/<key>/memory`), `rescue/` (bundles), `logs/` (task logs) and `mirrors/` (D-15) | `ceph-filesystem` (Rook) | It needs RWX, and gasha01 offers only RBD to Kubernetes. It is small and written rarely, so the one MDS barely notices. It sits in a different storage cluster from the session volumes, so a rescue bundle survives a gasha01 failure. |
| Tool workspaces (8.1) | `gasha01-rbd` | Large, written once, read back by the agent: the same reasoning as session volumes. |
| Model files for tool and LLM pools | gasha01 NFS (`hdd-nfs-repl`), mounted read-only | Where Ollama, llama-server and ComfyUI keep models today; one copy serves every pod. |
| Codex hub and coordinator-host volumes | `gasha01-rbd` | They are session volumes. |
| `/tmp` | emptyDir on the node, `sizeLimit` 8Gi | Scratch. |
| Operator, broker, keeper | none | Their state lives in CRDs and Secrets. |

Storage class names are template data (D-04), so moving any of these later is a
haynes-ops data change, not code. One rule is set now: if S-8 shows a session's
clone, install and one test file more than twice as slow on `gasha01-rbd` as on
`ceph-block`, size L (heavy builds) defaults to `ceph-block` and S and M stay on
gasha01.
S-8 measured 1.55 to 1.81 times on 2026-10-07, so every size stays on
`gasha01-rbd`.

**Failure modes.**

| Failure | What sessions see | What the operator does |
|---|---|---|
| gasha01 Ceph unavailable: lost monitor quorum (3 of its 4 monitors are needed) or a placement group below `min_size` | New session volumes cannot be created or attached, so sessions cannot start or resume. Running sessions' file IO blocks, then continues when Ceph returns; nothing is lost. Prometheus and Loki stall at the same moment, so the outage is loud. | `POST /v1/sessions` fails within 2 minutes with "session storage unavailable", never a silent queue. Drains, suspends and archives wait. `GET /v1/fleet` shows storage `Degraded`. If the outage is long, a one-line template PR points new sessions at `ceph-block`. There is no automatic fallback: it would move agent IO onto the masters' OSDs exactly when the house is already degraded. |
| One Proxmox host down | It also takes one worker VM. The pool (size 3, `min_size` 2, host failure domain, OSDs on four hosts) stays writable after a short peering pause. Sessions on the lost worker resume elsewhere once their volume is released. | The out-of-service taint job releases the volume (section 14). |
| ceph-csi for gasha01 down (its provisioner or node plugin) | New volumes stay Pending and a resume cannot attach; mounted volumes keep working. | Same error path as the first row. |
| In-cluster CephFS down | Memory links and new bundles fail; sessions keep working on their own volumes. | Archive is blocked, because no verified bundle exists. That is the safe direction. |
| HDD latency under a heavy build | Slower installs and tests. | The S-8 rule above; L moves to `ceph-block` by template. |

Why not one shared CephFS home, as in v1? Three reasons:

1. Claude's session registry and locks are tied to the pid namespace
   ([6.8](#68-messaging-between-agents)). A shared `~/.claude` across pods gives
   foreign records and locks that no pod can prove dead.
2. It shares the Max credential file, which is the 2026-08-29 race.
3. `node_modules` installs are millions of small-file metadata operations. The
   cluster has one active CephFS MDS, and it also serves zigbee2mqtt and zwave. An
   agent's install storm would compete with the house's home automation.

**D-15. A fresh partial clone per session, with v1's paths.** agentd runs `git clone
--filter=blob:none` into `~/repos/<repo>` on the session volume, then
`git worktree add ~/work/<id> -b agent/<id>`. Keeping v1's paths keeps Claude's
memory key (`-home-dev-repos-<repo>`) and every CLAUDE.md instruction valid. Spike
S-7 measures clone time; haynes-quest (934M of history) is the one to watch. If a
repo takes more than two minutes, add a read-only bare mirror on the shared volume
for that repo, refreshed by the operator.

*S-7 result, 2026-10-06:* every repo cloned in under 25 seconds, one at a time with
`nice -n 19` and `pack.threads=2` from the v1 pod. haynes-quest was the slowest at
22.9 s plus 3.2 s for `git worktree add`, and is the largest on disk (1.9G with its
checkout, because the checkout fetches the large blobs it needs). No repo comes near
the two-minute limit, so the build adds no mirror now. The `mirrors/` directory on
`dev-env-shared` stays reserved for a repo that later crosses the limit. Run the
clone from a session pod on gasha01 once (S-8) before treating this as final for
that storage class: S-7 measured the v1 pod's disk.

For the current private-clone implementation, each clone belongs to one session.
D-74's shared references require explicit canonical health, ownership and
administrative mutation controls; the old private-clone assumption does not cover them.

**D-73 (2026-10-09 America/New_York). Fresh branch creation fails closed on a
failed clone refresh; verified workspace recovery preserves unfinished work.**

The workflow/session audit found that a clone surviving interrupted bootstrap
could fail its fetch and still create the first session branch from cached refs.
Private storage prevents cross-session sharing; it does not establish that a
cached remote ref is current. Agentd now distinguishes new source selection from
recovery:

- A new remote-based branch requires a successful clone or refresh. Resolve the
  selected base to a commit SHA before `worktree add`; a moving remote ref cannot
  change that start commit between resolution and creation.
- Existing worktrees are reused only after their Git common directory, valid
  commit HEAD and path match the intended session. A different current branch
  or detached HEAD is reported as a warning, not overwritten or rejected:
  deliberate checkouts, rebase and bisect are legitimate task state. Refuse a
  foreign clone/path or broken HEAD without changing files. Preserve in-progress
  Git operations and never reset/rebase WIP on resume.
- A surviving session branch can recreate its worktree at its existing tip.
  Failed refresh is a warning in these recovery paths; neither the configured
  old base nor a repeat rescue import overrides retained work.
- A saved launch whose worktree and session branch are both missing fails with
  restoration instructions. It must not resume an old conversation on a newly
  manufactured branch from today's source.
- An intentional rescue restore can use its freshly verified imported
  `refs/rescued/*` base while remote refresh is unavailable. This is historical
  recovery, not a claim of current remote source; unrelated cached refs do not
  qualify. Bundle checksum, verification and exact imported ref checks apply.

Task provenance, shared-reference locks, common project roots/rules and all
client launch integration remain in [plan 11](../backlog/11-project-workspaces.md).
The [workflow guide](../../../../docs/workflow-guide.md) draws their contract.
No v1/client/project rollout was performed by the agentd fix.

**D-74 (2026-10-09 America/New_York). One project concept for both agents;
multiple Codex remote pod links share project/workspace files.**

Tom supplied [R1–R6](../requirements/2026-10-09-project-roots.md) and explicitly
added R7: multiple Codex remote links across pods, with a shared workspace. R2
supersedes Q-20's premature app-selection question. Use the supplied v1
`~/codex/<project>` baseline, outside `~/work` task sweeping, rather than treating
the earlier `/work/codex` shorthand as a selected mount design.

These requirements require revision of D-12's single-hub target and D-15/D-22's
private Git/task workspace assumptions. Accepted ADR-001 also specifies per-session
block storage and fresh per-session cloning (Storage decision and C-09). It is
immutable. **Required before any new storage/workspace implementation: draft and
ratify ADR-002, shared project/workspace topology, explicitly superseding those
parts of ADR-001.** D-74 records requirements; it does not itself supersede that
ADR or authorize a backend. The old choices remain historical/current
implementation, not proof of the new topology. Preserve private agent runtime/enrollment state and
one rotating refresh owner while designing genuine common project/task storage,
consistent Git paths, cross-pod locks, task ownership, instruction propagation
and cleanup. R4's nested-task option conflicts with R5's explicit `~/work`-only
sweep rule; verify a flat-task project pointer or launch composition/injection
before changing that boundary.

The operator API/controller is the built orchestration service; `agent-run` or an
agent/client requests sessions. No separate requester-agent service exists.
Project/sync/add API/CLI support and Codex v2 sessions are unbuilt. D-37's console
remains planned; this requirement does not select it as the primary management
surface. Owner questions must arrive as native phone prompts, one at a time,
with a verified answer round-trip; commentary/document records are not delivery.

The guide is for workflow review before further architecture implementation.
No shared-workspace backend, auth migration, blanket grant, approval route or
v1 restart is selected here. Prove R1–R7 and revise plan 04 before calling the
Codex/project workflow complete.

**D-75 (2026-10-09 America/New_York, Q-21). ADR-002 accepted; bounded CephFS
trial first.** Tom answered the structured question: "Accept ADR-002 and the
bounded CephFS trial (Recommended)". [ADR-002](../adrs/002-shared-project-workspaces.md)
supersedes ADR-001's affected Storage/C-09 decisions, D-15/D-22's private Git/task
placement and D-12's single remote host as the sole topology. Share real project,
reference and task files at consistent paths; retain private provider homes and
one refresh owner, explicit writer ownership and no uncertainty-based takeover.
The existing CephFS trial is authorized first; normal rollout requires the
storage, actual client/rule loading, ownership, recovery and phone gates.
Current code still uses private session clones. No v1 restart, auth copying,
cutover, primary management app or privileged approval route is selected.

**D-77 (2026-10-09 America/New_York). Guarded shared-workspace source core.**
Deliver ADR-002 in opt-in units while storage and real-client acceptance remain
open. A template's `workspace:{enabled,claim,id}` and a new session's immutable
`workspace:{id}` must both opt in with the same ID. Existing private sessions
cannot become shared on a later template update or resume. The claim is
pre-provisioned and retained, outside AgentSession ownership and deletion.

The controller reserves the workspace volume and literal mounts at
`/home/dev/repos`, `/home/dev/codex`, `/home/dev/work` and `/home/dev/.workspace`,
using `repos`, `codex`, `work` and `metadata` subpaths. Provider homes stay private.
Before Git or launch, agentd verifies real shared mounts, a distinct private-home
filesystem and the provisioned metadata marker `{version:1,id}`. Missing,
foreign or symlinked paths fail closed; agentd does not silently initialize an
empty private replacement. The session document carries `workspace:{id,sessionUID}`;
the pod UID comes from the Downward API.

Metadata holds an administrative lock per validated common Git path and a
writer lock plus durable task owner record. The record binds workspace/task,
repo/clone/worktree, AgentSession UID, pod UID, ownership generation and state.
Durable updates sync the temporary file, rename and sync its parent. A free lock,
expired heartbeat, deleted pod or NodeNotReady never proves the previous writer
stopped. A different session UID cannot take even a stopped record without a
future explicit transfer operation. Same-session resume into a new pod also
requires a verified stopped receipt and a new ownership generation.

Shared preparation and rescue each cap their complete locked Git section at two
minutes; the common-Git wait is two minutes plus ten seconds of headroom, respecting
a shorter caller deadline. Before owner admission only, the daemon retries a typed
administrative-wait timeout up to three total attempts with cancellable sleeps of
one then two seconds, releasing the task lock and revalidating identity each time.
Task-writer contention, uncertain receipts, mount failures and caller cancellation
never retry. The cap does not guarantee FIFO service or cancellation of a stuck
kernel filesystem call; exhaustion remains observable and uncertain owners stay
protected. Shared boot and admission waits send observational pending heartbeats
and do not trigger the idle timer.

Shared rescue is restricted to the owned task branch and its WIP rescue refs;
it never scans or snapshots canonical, anchor, tag, stash or peer work. Shared
preparation does not globally prune worktree registrations. The supervisor holds
writer ownership through its execution and final rescue writes. The first core
refuses post-launch rescue until the following stop-proof unit is implemented;
source presence is not acceptance of real shared resume or cleanup.

**Shared stop and rescue source unit.** A private stop request is serialized with
final agent admission. The supervisor stops and exits while its exact executor
pod and volumes remain. Shared executors use RestartPolicyNever. The controller
uses uncached reads to verify the original pod UID and session owner, no pending
deletion, and genuine current termination with finished timestamps for every
admitted regular, init and ephemeral container. Containers that can restart are
refused. The original node must be Ready and its matching node-UID Lease must
have renewed within forty seconds, without a future timestamp. Deleted, missing,
partitioned or otherwise uncertain executors remain blocked.

A distinct UID-derived hold pod keeps the original executor present. Required
node affinity places the hold on the verified original node through the normal
scheduler, preserving existing constraints and allowing its retained RWO home
to mount there. The hold itself is idle; each bounded rescue invocation receives
new controller-verified proof on stdin, capped at 16KiB. Its initial environment
binds the old executor and cannot substitute for fresh proof on a later retry.
The receiving hold allows at most five seconds of future VerifiedAt clock skew
and forty seconds of observed receipt age; operator-local Node/Lease freshness
and future-timestamp rejection stay unchanged.
Writer and common-Git locks protect only this task's owned rescue. A stopped
receipt follows verified bundles and the final Git writes. SourcePodUID records
the original executor separately from the hold pod that performed rescue.

The controller rechecks the old pod, node and Lease after rescue before accepting
its result. Failed or uncertain rescue retains both pods and volumes; a later
retry receives fresh proof. A verified rescue is durable before deleting the
hold, and the hold must actually disappear before deleting the original pod.
Archive and finalizer guards cover both names. Deployment requires the generated
CRD before the new operator, cluster-scoped Node GET, and Lease GET in
kube-node-lease; no list, watch or node mutation is needed for this verifier.

A never-admitted task has a distinct NoWorkAdmitted result after proof of owner,
path and task-ref absence. An absent task worktree with owned refs requires a
verified bundle of every owned ref. Neither result claims a clean pushed worktree
or an empty private home. Partial, foreign or unreadable preparation is preserved
and refused. Private admission markers bracket owner writes; an ambiguous write
cannot become proof of non-admission.

Source and synthetic fixtures do not establish live shared lifecycle acceptance.
Catalog/rules, managed Codex execution, retained remote hosts, refresh and explicit
transfer remain subsequent units. Private-session behavior stays unchanged.

**D-79 (2026-10-09 America/New_York). Catalog and task-rule delivery contract.**
The [shared-project catalog contract](../../../../docs/shared-project-catalog.md)
defines one accepted GitOps document, stable project folders, bounded shared
sync, conservative reference repair and one-step add through PR/Flux. The v2
command is explicit and cannot replace v1's launcher during coexistence.
New tasks snapshot server-resolved project rules/map/revisions alongside their
fresh immutable source commit. Flat task worktrees receive that snapshot through
supported provider injection while retaining native repository instructions;
resume preserves its original snapshot. Actual Claude/Codex rule loading and
the management route must pass before these commands are advertised as usable.
This implements ADR-002/R1–R6 without selecting a management UI, changing the
accepted storage gate or authorizing a v1 restart. Catalog primitives (#145),
trusted catalog/CLI integration (#150) and scoped managed tasks (#152) are merged
source units; shared runtime and actual-provider acceptance remain pending.

**D-81 (2026-10-09 America/New_York). Retain shared tasks' private homes.**
A task-only shared rescue cannot establish that private provider files are
empty, exported or safe to destroy. Shared archive/reap therefore refuses the
legacy home-delete route. The next source unit uses an exact PVC/Session/source
UID and rescue-bound receipt, guarded owner-reference detach and independent
retention before finalization, as defined in
[the retained-home contract](../../../../docs/shared-private-home-retention.md).
Both executor and hold must remain absent; uncertainty preserves everything.
No automatic expiry, destruction, provider enrollment retirement or home reuse
is authorized. Source #147 implements this contract; runtime acceptance remains
pending.

**D-82 (2026-10-09 UTC). Fixed model-free project preparation actor.**
This implementation refinement of D-79/ADR-002 supplies the production caller
for shared sync without giving a coordinator a shared writer or Kubernetes
capability. The disabled `agentd project-sync` route requires an explicitly
configured one-attempt GitOps Job, its live Pod and owning Job UIDs, the fixed
command, read-only keeper GitHub access projection and literal shared mounts.
The original Job deadline is at most ten minutes and never renews. Boot, daily
and explicit maintenance use this same actor; their deployment and scheduling
remain pending storage acceptance.

Its dedicated `dev-env-project-sync` ServiceAccount has a narrow read tier:
GET Pods and Jobs in its configured workspace namespace, plus GET only the
named accepted catalog ConfigMap in its configured catalog namespace. Kubernetes
RBAC permits namespace GET for dynamic Pod/Job names; the runner issues only
named reads of its own live actor and owner. It has no list/watch, API writes,
Secret reads, exec, grants or model authority. Default token automount is off.
An explicit API-audience token/public CA projection supplies these reads; the
audience is omitted so Kubernetes selects its API audience. The token lasts at
most one hour. Coordinator hosts retain their separate operator-audience tokens
and child-scoped API class, with no Kubernetes RoleBinding.

A separate retained `dev-env-project-sync-home` claim stores private operation
receipts and Git configuration. A confirmed Started receipt precedes shared
writes, binding the actual actor, original deadline and exact accepted catalog
UID/resourceVersion/bytes. Actor checks run under each Git administration lock
and before every Git command. Confirmed terminal results can be read without
replay; Started, uncertain or replaced actors refuse replay. No provider home,
enrollment, native history, refresher or session launch belongs to this Job.

Only the trusted initial Job may request `--initialize-new-workspace`: verify
all four real shared mounts and exclusively create/confirm the marker on empty
unmarked storage. Wrong markers, nonempty/v1 layouts, symlinks and uncertain
writes preserve files and refuse. Tasks and hosts never initialize or repair
the marker. The runner guide records exact mount, security and command admission
and [runtime acceptance](../../../../docs/project-sync-runner.md).
This source ruling does not accept storage, deploy identities/Jobs, broaden
standing agent powers or change either accepted ADR.

### 6.7 Remote Control and phone sessions

- `remote` mode is opt-in per session, as `--interactive` is today. Tom's rule stands
  (2026-08-23): only sessions that want Tom appear in his session list.
- **Per session pod** (R-02 P-1). Each `remote` session pod runs
  `claude --remote-control <name>`, as v1's `both` mode does. The identity is the
  account, so pod IPs and hostnames need not be stable. Session pods never run server
  mode (`claude remote-control`), which would leave one environment per pod on the
  account (P-10).
- **Names** (P-4). The Remote Control name is the session's name: the session id, or a
  summoning caller's lane name such as `esc-responder-1a2b3c4d` (3.7). Every pod sets
  `CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX=dev-env`, so a session that turns on
  `/remote-control` without a name never shows a pod hostname. Tom can rename from the
  phone; the CLI syncs the title back.
- **The link comes from the CLI's registry, not the pane** (P-5). agentd reads
  `~/.claude/sessions/<pid>.json` (`bridgeSessionId`, `name`, `status`) and reports
  `status.remoteControl.{sessionId, url, state}`, with
  `url = https://claude.ai/code/<bridgeSessionId>` and `state` one of `registering`,
  `registered`, `offline`, `failed`, `archived`. The URL is set only after
  registration succeeds. This replaces post-ready's pane scraping, and it is the
  verified join handle summoned sessions need (V-06). The link opens only for Tom's
  account, but it still stays out of public git. The record's `name` is a local name
  derived from the cwd, not the Remote Control title (S-6), so agentd reports the name
  it passed, from the session's spec.
- **Drain keeps the entry** (P-6). On resume, agentd runs `claude --resume
  <conversation-id> --remote-control <name>` on the moved volume. The transcript's
  `bridge-session` pointer and the same account bring back the same phone entry, with
  its history. This is documented behaviour (the owner check is the account and
  organization, not the machine), and S-6 confirmed it.
  **S-6 result (2026-10-06): passed, and a drain archives.** The resumed process
  showed the same `bridgeSessionId`, and the server's event list held both turns. But
  a SIGTERM to the CLI makes it tear down and archive its entry, as `/exit` does,
  and the resume then unarchives it (`Unarchive … 200`) before it reattaches. So the
  entry leaves Tom's active list while the session is drained and comes back on
  resume. The design accepts that: drains take idle sessions only, and the CLI's own
  shutdown flushes its transcript and bridge events. The binary has no setting to
  skip the archive. (This bullet said "a drain never archives" until S-6.)
  **agentd forwards the pod's SIGTERM to the CLI.** `tini` (PID 1, D-07) signals only
  its own child, and the CLI runs under tmux, so the kubelet's SIGTERM never reaches
  it by itself. On SIGTERM, agentd sends SIGTERM to the CLI's pid (from its own
  record, D-42) and waits for it to exit inside the grace period. S-6 sent
  that signal to the CLI's pid directly. Without the forward, the CLI is SIGKILLed
  when the grace period ends, and its entry goes offline without an archive (S-15
  step 1). Ending the tmux session sends SIGHUP instead, which S-6 did not test.
- **Reap archives the entry** (P-7). After the rescue bundle is verified, the operator
  asks the keeper, which holds the access token, to archive
  `status.remoteControl.sessionId` with the CLI's archive call. It is best effort and
  recorded in status. Spike S-15 decides it: the archive call is undocumented. If S-15
  fails, reaped sessions stay offline in the list, Tom archives them from the console
  or the app, and `agent-run fleet` counts them. Without archiving, offline entries
  pile up (one per reaped session), and ListAgents, which pages through a bounded
  listing, can stop showing newer sessions.
  S-6 (2026-10-06) narrows the call's job: a reap deletes the pod, and the SIGTERM
  agentd forwards (P-6 above) already makes the CLI archive its own entry. The
  operator's call covers a CLI that could not: SIGKILL after the grace period, an OOM
  kill, node loss, or a teardown that met a revoked token.
  **S-15 result (2026-10-06): passed.** On an offline entry (the CLI SIGKILLed), `POST
  /v1/code/sessions/{id}/archive` with the access token returned 200, and the server
  showed it archived. A repeat call also returned 200, not 409, so the keeper treats
  either as done. Tom checked his Claude app's Code list, offline entries included,
  and the entry was gone. The way back works without `/remote-control`: `claude
  --resume <conversation-id>` alone reattached the same `bridgeSessionId` and
  unarchived it, and a new message landed in the same entry. So any later resume of
  an archived conversation reopens its entry. The fallback above stays for a CLI
  release that breaks the undocumented call.
- **Standby** (P-8). The operator keeps one standby `remote` session on haynes-ops,
  replacing post-ready's standby (4.3), with the circuit breaker.
- **The console** lists every session's link and state, with an archive button (Q-11;
  3.8).
- The coordinator role (Tom, 2026-09-28) is unchanged. A coordinator now dispatches
  work as separate pods with `agent-run -p`, in addition to in-process subagents.

### 6.8 Messaging between agents

**What the CLI does** (read from claude-code 2.1.284):

- Each session writes `~/.claude/sessions/<pid>.json` with a `messagingSocketPath`
  (a Unix socket under `$XDG_RUNTIME_DIR/cc-socks`) and a peer key file.
- Each record carries a `pidDomain` built from the hostname and the pid-namespace
  id. ListAgents skips records from another `pidDomain`, and the CLI refuses to break
  a lock held in a foreign pid space.
- SendMessage can also reach "a session on another machine via Remote Control",
  through Anthropic's servers, when both ends are connected to Remote Control.

So native discovery stops at the pod boundary, and sharing `~/.claude` between pods
would not move it.

**D-16. Three tiers:**

| Between | How |
|---|---|
| sessions or subagents in the same pod | native (unchanged) |
| two Remote Control sessions in different pods | native, through Remote Control (spike S-5 confirms between two pods) |
| anything else | `agent-run msg <id> "<text>"` → operator → `agentd ctl deliver` in the target pod. Claude TUI: pasted into the pane, as v1 hands a session its first instruction. Codex: `codex queue`. Headless `-p` tasks are not addressable; they report through their log and PR. (As built: D-65.) |

The reply goes back the same way (`agent-run msg <parent>`). This design does not
re-implement the CLI's internal socket protocol: it is undocumented and changes with
CLI releases.

**D-65 (2026-10-07, plan 02 steps 8 and 9). The log and message routes run agentd
in the session's running pod by exec; agentd keeps the log's copy on the shared
volume.**

- **Messages** (tier 3). `POST /v1/sessions/{name}/messages` takes `{"text"}` (at
  most 16 KiB). The API checks that the session's own pod runs and is Ready, and is
  not a hold pod. It then runs `agentd ctl deliver --from <caller>` in the pod, with
  the text on stdin. The caller comes from the token (`session/<name>`,
  `client/...`, `human/...`), never from the body. agentd delivers only to this
  boot's TUI while its CLI runs. For Claude it loads the text into a tmux buffer
  of its own, pastes it into the pane as one bracketed paste, and presses Enter, so
  a multi-line message is one prompt and no text passes through a shell. A lock in
  `~/.agentd` holds from the load to the Enter, so two messages sent at once are
  delivered one after the other, never as one prompt. The control characters a
  terminal acts on (C0 but newline and tab, DEL, C1) are refused by the API (422)
  and dropped again by agentd, so a message can never end the bracketed paste early
  (`ESC [201~`) or send keys of its own. For Codex it
  runs `codex queue --thread <id> --message <text>`. The agent reads a first line
  saying who sent it, that it is information and not its user's instruction, and,
  for a session sender, how to answer (`agent-run msg <sender>`). A headless task or
  an agent that is not running takes nothing: agentd exits 3, and the API answers
  409. Any caller may message any session, as D-16 has it. `agent-run msg <name>
  "<text>"` (or `-` for stdin) sends a message once and never retries it, so a lost
  answer cannot deliver it twice; the API answers a failed exec 500, not a 502
  agent-run would retry.
- **Logs.** `GET /v1/sessions/{name}/log?tail=N` (1 to 5000, default 200) runs
  `agentd ctl log --tail N` in the running pod, which prints the end of the session's
  log (`~/work/<name>.log`), else of its shared copy; a line over 64 KiB is cut and
  marked. The API sends at most 4 MiB, the newest whole lines, and sets `truncated`
  when it cut. A session with no log yet is a 404 (agentd exits 4). agentd copies that log to
  `~/.shared/logs/<name>.log` every 5 minutes, when the agent exits, and at
  shutdown (after any periodic copy still running, within 3 seconds), through a
  temporary file, in the background so a hung CephFS write never
  blocks the daemon. With no running pod the API answers 409 and names the shared
  path, which any session pod reads. `agent-run log <name> [--tail N]` prints it.
- **Exec.** `internal/podexec` is the one exec client (WebSocket with the SPDY
  fallback). The rescue uses it too. The operator's RBAC already has `pods/exec` in
  `dev-agents` (6.11).

**D-83 (2026-10-10 UTC). Private managed-child decisions and causal same-Pod continuation.**

Managed Codex children may record one bounded private question through an explicit,
default-off route. Existing Outcome metadata carries only a decision reference.
Only children of exact validated configured coordinator ServiceAccounts enable
this route. The live direct parent reads private context and records one answer through
Session/Pod UID-fenced routes. Operator-owned status reserves then confirms a digest
binding the exact question, context, options and answer to Session, Pod, native
thread and writer generation, without publishing their text. Confirmation follows
a matching durable child response; an uncertain reservation cannot replay exec.
The daemon checks live authority before reservation and final paste. Same-UID
private files establish no owner provenance, and local heartbeat claims cannot
write authority or clear escalation without matching confirmed answer authority.
The owning daemon delivers the coordinator-recorded answer to the exact confirmed
native UUID. This proves parent authorization, not a phone-answer attestation.
A new invocation requires the genuine owned
`cmd.Wait` result, observed exact process-group absence, an fsynced receipt and a
noninherited private lifetime flock. Admission and one-use consumption preserve
the same launched shared writer and its unchanged generation. Before reserving
an answer, a bounded wait requires the prior wrapper's flock release and exact
tmux absence; readiness never replaces the causal receipt. A readiness timeout
retains the unconsumed answer. Unknown identity,
stop, receipt or delivery acknowledgment fails closed and cannot automatically
replay the answer. This proves only local same-Pod continuation; native parent
relay, owner phone delivery and cross-Pod lifecycle acceptance remain separate.
Technical contract: [managed child decisions](../../../../docs/managed-child-decisions.md).
The no-progress/three-identical-blocker watchdog in issue #154 is separate work.

**D-84 (2026-10-09 America/New_York, Q-23). Stop stalled tasks and escalate once.**

The owner's accepted default is **60 minutes without progress or three failed
attempts at the same blocker**, whichever comes first. The logical task carries
its history across pods, child agents, reassignment and resume. Child effort
consumes the parent's explicit overall budget. Checkpoints and evidenced progress
must advance the success condition; heartbeats and another diagnostic script do
not grant unlimited investigation.

At the limit, deterministic API/controller/supervisor enforcement blocks further
model work, retries and dispatch, preserves WIP and ownership, and establishes
actual executor stop. Uncertain termination does not permit a replacement writer.
The direct parent presents ONE actionable native owner question with evidence,
effort, the recommended alternative and a bounded next step. Phone delivery and
the answer must be recorded. Missing delivery or response leaves work stopped,
without model polling or silent budget/provider extensions. Help requests confer
no additional privileged grants.

The [full contract and acceptance checks](../requirements/2026-10-09-task-budgets.md)
are required for the first owner test, tracked in #154. Existing optional
timeouts/max-turns and saved child-decision source do not implement this contract.
Runtime enforcement and phone acceptance remain unbuilt.

### 6.9 declare-activity

**D-17.** A declaration becomes an `Activity` resource in `dev-env-system`, created
only through the API. The API enforces what the v1 script enforced client-side:
`--scope` required, 45-minute default TTL, 8-hour cap, 2-hour cap for `cluster`.
The operator deletes expired ones. Each `Activity` records the declaring session, so
the remediation lane can message that session (Tom, 2026-08-23: remediation should
"even interact with agents working there").

dev-env-ops' `dev-activity-check.sh` switches from `kubectl exec` into the v1 pod to
`kubectl get activities`. Until cutover it reads both sources. The OPERATOR tier's
read list gains the `dev-env.haynesops.com` group.

**D-66 (2026-10-07, plan 02 step 10). `Activity` is a namespaced CRD in
`dev-env-system`, written only by the API, deleted by the operator at expiry, and
read by `declare-activity` v2 and by dev-env-ops.**

- **The resource.** `spec`: `description` (1 to 512 bytes), `scope` (1 to 32 tokens
  of at most 63 bytes), `declaredBy` (the caller, from its token: `session/<name>`,
  `client/...`, `human/...`), `session` (the declaring session's name, when a
  session declared it, so the remediation lane can message it) and `expiresAt`. The
  spec is immutable (CEL `self == oldSelf`); a different declaration is a new one.
  `kubectl get activities -n dev-env-system` prints scope, expiry, declarer and
  description. The name keeps v1's shape, `act-<HHMMSS>-<6 digits>`.
- **The routes.** `POST /v1/activities` declares: the API enforces v1's rules (a
  scope is required, `*` is refused in favour of `cluster`, the TTL is 45m by
  default, at least a minute, at most 8h, and at most 2h when the scope holds
  `cluster`) and answers 422 on the field that breaks one. `GET /v1/activities`
  lists the live ones, newest first, leaving out any that expired and have not been
  deleted yet. `DELETE /v1/activities/{id}` ends one; any caller may end any, because
  ending early is always the safe direction. The API reads activities from the API
  server (the operator's cache holds `dev-agents` only).
- **Expiry.** `internal/activity`'s reaper runs in the leader and deletes each expired
  `Activity` within a minute, so a stale declaration never waves off a real fault.
- **The client.** `declare-activity start "<what>" --scope a,b [--ttl 45m]`, `end
  <id>` and `list`: v1's command and flags, now `agent-run` under another name (the
  agent image links it) and `agent-run declare-activity`. `prune` says it is
  automatic.
- **In haynes-ops.** The CRD copy; the operator's Role in `dev-env-system` gains
  `activities` create, get, list, watch and delete; a ClusterRole gives `get`,
  `list` and `watch` on the `dev-env.haynesops.com` group to v1's pod and to
  dev-env-ops (6.11's read rule), without touching v1's app; and
  `dev-activity-check.sh` reads both v1's files and `kubectl get activities`.

### 6.10 Egress

Tom (2026-10-06): agents often cannot get out to the web, and today's limits feel
overly restrictive. v1's policy is a default-deny list of about 115 DNS names.
Fetching a page from the pod (Claude Code's WebFetch, `curl`, a docs site, a
package's homepage) fails unless its host is on that list.

**D-24. Three egress tiers, enforced by Cilium, audited by Hubble.**

| Tier | Who gets it | What it allows |
|---|---|---|
| **Web** (baseline) | every session pod except profile `ops` | DNS through CoreDNS, and TCP 80 and 443 to any public address: a `toCIDRSet` of `0.0.0.0/0` and `::/0` that excepts the private, CGNAT, link-local and loopback ranges, the cluster's pod and service ranges, and the LAN (`192.168.0.0/16`). Cilium's `world` entity is not used, because it includes the LAN. |
| **Platform** (baseline) | every session pod | The operator API, the Kubernetes API server, the shared in-cluster MCP services (Home Assistant, Grafana, UniFi, vexa, the haynesnetwork hop), and the tool pods the session has attached (8.1). This is v1's in-cluster list, moved as it is. |
| **Controlled** | by grant (6.12) or a standing policy | LAN hosts, every other in-cluster service, any other port, SSH anywhere. The broker adds a per-session CiliumNetworkPolicy (`toFQDNs`, `toCIDR` or `toEndpoints`) for the grant's lifetime. |
| **Ops** (instead of web) | profile `ops` only (summoned sessions, 3.7) | v1's shepherd-class list, enumerated by DNS name: GitHub, the Anthropic and Claude endpoints Remote Control needs (`bridge.claudeusercontent.com` included), Pushover, cigar-journal, and in-cluster Prometheus, Alertmanager and Loki. No open web. |

**The baseline tiers are `CiliumClusterwideNetworkPolicy` objects**, shipped from
haynes-ops and selecting pods by namespace label. No v2 identity can write them: the
operator and broker hold write on namespaced CiliumNetworkPolicies only, and RBAC
cannot narrow that write to "only the ones labelled as grants". So the namespaced
policies in `dev-agents` hold only grants and leases, and the ones in `dev-tools`
only tool ingress and declared tool egress. Deleting all of them, by bug or
compromise, removes extra allows and nothing else: every session and tool pod is
still selected by a clusterwide policy, so it stays default-deny outside its tiers
instead of falling back to Cilium's allow-all.

**D-18 (revised 2026-10-06). Profiles.** A profile names the Secrets a session pod
gets, its egress tier, and its standing controlled-tier grants (a pod label that the
broker's standing policies match). The platform tier is the same for every profile.

| Profile | For | Secrets | Egress |
|---|---|---|---|
| `full` | Tom's interactive sessions | v1's set, except the Proxmox operator token and the hw-ssh key, which come only as grants (Q-07, Tom 2026-10-06) | web + platform |
| `dev` | local-model agents (6.13), narrow tasks | the dev-bot gh token and the MCP tokens | web + platform |
| `ops` | summoned sessions (3.7, V-07) | the `haynes-ops-bot` token (one repo, no workflows; 6.4), the cigar-journal MCP token for curation, the Proxmox read token | **ops tier, no open web** + platform |

`ops` keeps the containment boundary the v1 executor has (saga-07): its sessions read
attacker-influenced text (release notes, alert annotations) and act unattended with
operator verbs, so the open web tier, an exfiltration path for a tricked session, is
not theirs. Its RBAC is the baseline agent identity under the guards (6.11), the
same verbs the executor has today. No GrantPolicy matches profile `ops`, so any grant
an `ops` session asks for goes to Tom. Tightening a profile later is a data change.

**Why Cilium and no forward proxy.** A proxy sees each request's host name, and the
full URL only if it intercepts TLS. It would be a new single point of failure for
every web call. Many tools ignore or mishandle `HTTPS_PROXY` (git, Node's built-in
`fetch`, gRPC, websockets), and TLS interception needs a CA in every pod and breaks
certificate pinning. Cilium enforces by pod label with no client configuration, and
it is already how v1 is fenced. Hubble (enabled, with its relay) records each pod's
DNS lookups and flows; agent pods' DNS names are shipped to Loki. That is the audit
trail a proxy would give, without interception. "Request to allow" still exists, for
the controlled tier, as an egress grant.

**Exfiltration, plainly.** With the web tier, an agent that a page tricks can send
anything it can read to any host. The v1 list never closed that: github.com (gists,
public repos) and both model vendors were always on it, and an agent can write to
them. What limits the damage is what a pod can read. So the web tier comes with a
smaller default credential set: the gh token (the down-scoped App token, as v1),
the agent's own vendor token and the MCP tokens. Ruling (Q-07, Tom 2026-10-06): the
root-equivalent credentials, the Proxmox operator token and the hw-ssh key, are not
mounted in any session pod. They come as short-lived credential grants (6.12). The
Proxmox read token stays in the default set.

Component policies:

- Session pods: the tiers above. **No ingress**: `kubectl exec` and attach go through
  the kubelet, not the pod network.
- Operator: ingress on 8443 from `dev-agents`, and from the summoning callers'
  pods in `upgrade-agent` (3.7); egress to the API server, the keeper on 8443, tool
  pods' health ports, and `api.pushover.net` (summoned-session pages and the digest).
- Broker: ingress only from traefik, on its console port (3.8, 6.12). It needs no
  other ingress: it acts on `AccessGrant` objects through the API server. Egress to
  the API server, the keeper on 8443 (login ceremony, archive) and `api.pushover.net`.
- Keeper: ingress only from operator and broker pods on 8443 (the login ceremony,
  status, archive); egress to the API server, `api.github.com`, the Claude and OpenAI
  token endpoints, `api.anthropic.com` (the profile fetch for seeding homes, and the
  Remote Control archive call), and `api.pushover.net`, and port 22 to the Proxmox nodes (the SSH mint of a
  Proxmox credential grant, Q-15; plan 07 H5). Nothing else. Credential grants reach
  it as `AccessGrant` objects, not calls.
- Tool pods: a clusterwide policy selects every `dev-tools` pod and allows only DNS
  and the operator's health checks, so each tool pod is default-deny before any
  namespaced policy exists; the rest is section 8.1.
- LLM leases open egress to a model server by pod label, through a clusterwide
  policy per pool, and per satellite for Tom's machines on the LAN (8.3, 8.4).

### 6.11 RBAC tiers

v1's OPERATOR tier (ClusterRole `dev-env-operator`) is bound cluster-wide. Its write
verbs reach every namespace: `pods/exec`, pod delete, Job create, `patch` on
Deployments, StatefulSets and DaemonSets, and the API-server proxy. In v1 that was an
accepted trade-off (Tom, 2026-08-06, for exec). haynes-ops issue #3392 (open, Tom's
decision) showed it is closer to cluster-admin than intended: RBAC verbs are not
field-scoped, so a Job can run under any ServiceAccount in its namespace, a pod
template patch can change the whole template, and a Flux spec patch makes Flux apply
the change with its own rights. Agents have used exactly that, on Tom's live
directive, to run a Job as `frontend/headlamp` (cluster-admin) or to exec into the
headlamp pod. v2 adds targets that v1 never had: the keeper holds the Max and Codex
refresh tokens and the GitHub App key, the broker can bind roles, the codex hub and
the coordinator-host fallback hold login files, tool pods hold vendor API keys, and
every sibling session pod holds someone's work.

**D-19 (revised 2026-10-06). The baseline keeps v1's verbs with a field-level guard;
anything more is a grant; nothing in the three dev-env namespaces.**

**Effective-parity correction, D-70 (2026-10-08):** the following records the
original guard and its deployed tests. Its claim to retain all v1 access is
superseded wherever it blocks accepted Headlamp identities, powerful-pod exec or
runtime maintenance. Those are parity gaps, not new powers awaiting human
approval. Passing S-12 proves that the guard denies its original cases; it does
not prove the guarded system can replace v1. R-04 P-01/P-03/P-04/P-05 govern
restoration. No change to v1 or new blanket direct admin grant follows from this
correction.

- **Reads stay cluster-wide**, exactly as v1 (everything except Secrets), plus the
  `dev-env.haynesops.com` group.
- **The baseline write and proxy verbs are v1's**, bound cluster-wide again, so no
  namespace list has to grow with the cluster. A ValidatingAdmissionPolicy
  (`dev-env-agent-guard`), matched to the agent ServiceAccount, lets through only
  what the runbooks use:
  - Job create: the pod runs as its namespace's `default` ServiceAccount or one on a
    short list (policy parameters in haynes-ops); it mounts no Secret outside that
    list; it is not privileged and uses no hostPath, host network or host PID;
  - Deployment, StatefulSet and DaemonSet patch: only the
    `kubectl.kubernetes.io/restartedAt` template annotation;
  - CronJob patch: only `spec.suspend`;
  - Flux object patch: only the reconcile annotations and `spec.suspend`;
  - ExternalSecret patch: only the `force-sync` annotation.

  Exec stays in the baseline, as v1, with one exception: a Kyverno rule on the
  `CONNECT` operation looks up the target pod and refuses exec into a pod whose
  ServiceAccount is on a privileged list in haynes-ops (headlamp, the Flux
  controllers, external-secrets, the CSI provisioners). That list is the one place a
  new privileged ServiceAccount must be added.

  This is #3392's option 1. It closes the escalation class without taking away
  anything the runbooks do. The first draft of this design used per-namespace
  RoleBindings (#3392's option 2) instead; that left the escalation open inside
  every listed namespace and needed the list to grow with the cluster.
- **Identity rules that bind grants too.** A second policy, `dev-env-identity-guard`,
  matches every identity in `dev-agents` except the workbench: the agent
  ServiceAccount and every `grant-<id>` ServiceAccount, break-glass included. It
  denies:
  - any write, delete, eviction or exec in `dev-env-system`, `dev-agents` or
    `dev-tools`;
  - for grant identities, any write or exec in the namespaces that enforce these
    rules: `flux-system`, `kyverno`, `external-secrets` and `kube-system` (Cilium).
    Evictions there are allowed, so a node drain still works. The baseline agent
    ServiceAccount keeps v1's guarded actions there (Flux reconcile and suspend,
    rollout restart, pod delete, as in the multus fix), so the runbooks still work;
  - any pod, Job, CronJob or workload whose pod runs as a ServiceAccount other than
    its namespace's `default` or one on the short list, or that is privileged or
    uses hostPath, host network or host PID;
  - any create or update that adds a Secret reference (volume, projected volume,
    `envFrom`, `valueFrom`) the object did not already have, unless the Secret is on
    the short list. Updating a workload that already mounts its Secret still works,
    because the controller, not the grant, creates its pods;
  - any PersistentVolume with a hostPath or local source;
  - writes to RBAC objects, admission policies and webhooks, Kyverno policies,
    CustomResourceDefinitions, APIServices, `CiliumClusterwideNetworkPolicy`
    objects, Flux objects (beyond the baseline's reconcile and suspend fields),
    `external-secrets.io` objects (beyond the baseline's force-sync annotation) and
    the `dev-env.haynesops.com` CRDs.

  These rules close the controller paths they name: no grant can have Flux apply
  something with Flux's rights, pull a 1Password item through an ExternalSecret,
  add a Secret to a pod spec, or remove a CRD or policy engine that enforces the
  rules. They do not close every controller path. An operator that mounts a Secret
  named in its own resource is another route: for example, patching a CNPG
  `Cluster`'s `projectedVolumeTemplate`, or a volsync source's repository Secret,
  makes the operator start pods with that Secret mounted, and exec then reads it.
  Only break-glass can write those resources, and D-27 states this as residual
  risk.

  The Kyverno exec rule (privileged-ServiceAccount pods) matches the same
  identities. Spike S-12 checks that the admission policy sees `CONNECT` for exec;
  if it does not, the Kyverno rule carries the exec part of both policies.
- **Inside `dev-agents`, agents act only through the API.** They cannot exec into,
  attach to or delete another session's pod. `agent-run attach` from an agent pod is
  not offered; agents use `agent-run msg`. Tom attaches from the workbench or his
  laptop (the workbench ServiceAccount has `pods/exec` in `dev-agents`).
- **Anything beyond the baseline is a grant** (6.12): a separate identity per grant,
  holding exactly the granted role for the grant's lifetime. The field-level patch
  rules of `dev-env-agent-guard` do not apply to it; the identity rules above do.
- **The keeper serves only the operator; the broker serves only Tom's browser.** The
  keeper's endpoint is HTTPS with TokenReview that accepts only the operator's
  ServiceAccount. The broker's approval page trusts Authentik's identity headers and
  is reachable only from traefik. Their CiliumNetworkPolicies admit only those
  callers, so API-server proxy traffic is dropped too.
- **Accepted, as in v1:** sessions inside the coordinator host or the codex hub can
  read that pod's login file, because they run where it lives.

**D-19, workbench amendment (2026-10-19, Story110 T24; Tom Q-110-07: "build it").** One
profile, `workbench`, may run its sessions as `dev-agents/dev-env-workbench` (the
`serviceAccount` field of a profile accepts that name and no other). The account has
the Role in the table below and nothing cluster-wide, and the identity guard and the
Kyverno exec guard exempt it, as before. What this accepts, plainly: such a session
can exec into **every** pod in `dev-agents`, so it can read any session's HOME, GitHub
token, the keeper's login projections and the grant tokens (break-glass included) in
that pod's grants tmpfs. It is as trusted as the v1 pod's exec today, and it is a
model-driven session; keep the profile to Tom's ceremony sessions. It does not step up
to a client: the API treats a workbench token bound to a session's pod as that
session (child, depth and profile limits apply), and the account cannot mint a token
(no `serviceaccounts/token`), so an unbound client token is unreachable from a pod. A
workbench session's children inherit the profile (up to the usual four).
*(Replaced 2026-11-09, OP502: see "D-19 and D-46, workbench workers on the
default profile" below.)* Open
hardening, not built: a Kyverno rule on the caller's pod-name claim to limit what a
workbench pod may exec into. Every other profile keeps `dev-env-agent` and D-19 as
written.

**D-19, workbench operator tier (2026-10-20, story CR-1020; decision log row 81).**
haynes-ops #4141 binds a ClusterRole with v1's ten OPERATOR write rules (pod
delete, `pods/exec` create, `services/proxy` and `pods/proxy`, the workload
restart patches, Flux and ExternalSecret patches, Job create and delete, CronJob
patches) and v1's `database` and `observability` PVC Roles to
`dev-agents/dev-env-workbench`. So "nothing cluster-wide" above no longer holds:
a workbench session can exec into pods in every namespace, the keeper's
included, as the v1 pod can. `dev-env-workbench-admin-guard` still limits its
workload patches to the restart annotation. The profile is also no longer kept
to ceremony sessions: the operator's standby runs on it, and children inherit
it (CR-1020 review F1). *(Children no longer inherit it since 2026-11-09, OP502:
see the next section.)* This is parity under Q-16, recorded by the coordinator,
not ruled by Tom. The earlier condition that exec into the keeper stay
impossible is not met. A fence around `dev-env-system` (review F2) would reduce
today's parity rights; it is held for Tom's decision and is not a cutover
prerequisite.

**D-19 and D-46, workbench workers on the default profile (2026-11-09, OP502;
source only).** This replaces the inheritance sentences in the two D-19 workbench
paragraphs above.

- **Old rule.** A session's child ran on its parent's profile (D-46). So every
  child of a workbench session ran on `workbench` too: as `dev-env-workbench`,
  outside the identity and exec guards, with the `hw-ssh` key mounted. An audit
  counted 110 of 306 recent sessions on `workbench`, 98 of them Codex tasks.
- **Owner's direction.** Tom, 2026-11-09: the coordinator gets "super user
  abilities so it can act as an unblocked coordinator and help build out the
  tool, with it's safeguards, without being encumbered by them." The coordinator
  is unguarded. Its workers are guarded unless it says otherwise.
- **New rule.** A workbench session's child that names no profile runs on the
  templates' default profile, as a trusted client's child does. One that names a
  profile runs on it if the templates have it. That includes `workbench`, so a
  workbench child is still possible: name the profile (`agent-run --profile
  workbench`). Workbench automation that relied on inheritance must now pass the
  profile.
- **Every profile, `ops` included.** Before this change a workbench session's
  child could run only on `workbench` or a named coordinator profile. Now it can
  name any profile in the templates, as a trusted client's create already can:
  `full`, `dev`, `ops` and the rule-canary profiles. Each holds less than
  `workbench`, and a workbench session can already exec into any session pod, so
  this is no escalation. `ops` stays the summoned route's profile: this rule only
  stops refusing it to the one caller that could reach it anyway.
- **Unchanged.** A Codex remote host a workbench session starts runs on the
  default profile, and naming any profile is a 403. A child of a session on a
  named coordinator profile runs on the default profile. The named coordinator
  launch rule still applies after the profile is chosen. An unknown profile is a
  422. Depth, the child cap and every later check are as before. An ordinary
  session's child runs on its parent's profile, and another profile is a 403.
  Scheduled work owned by a workbench session follows the same rule, as if the
  owner created the session.
- **Not affected.** Native in-pod subagents (Claude Code's Agent tool, Codex
  collaboration subagents) run in the coordinator's own pod, as its identity.
  This rule covers only sessions created through the API.
- **Nothing else changes.** No RBAC, admission, template, CRD or network change,
  and no flag. The rule takes effect with the operator pin in haynes-ops, a
  separate step.

**D-19, named coordinator identity (2026-10-31, DESIGN-042 6.4, S4; source only,
inert).** A profile's `serviceAccount` may also name `dev-env-coordinator-<name>`,
where `<name>` is a DNS-1123 label of at most 43 characters, so the account is one
too (`templates.IsCoordinatorServiceAccount`). No new profile field is needed. The
default profile may not name one. What the source does with such a profile:

- **Launch.** Only a Claude session may run on that profile, and only one of
  exactly three launch shapes. The shape is the recorded launcher, `spec.parent`
  and the depth label:
  1. launcher `human`: the parent is the human ServiceAccount, at depth 0;
  2. launcher `client`: the parent is a configured client ServiceAccount, the
     workbench's client token among them, at depth 0;
  3. launcher `workbench-session`: the parent is a depth-0 workbench session (Tom's
     terminal, or the standby his phone drives), so the launch sits at depth 1.

  The rule is one function, `apiserver.Policy.NamedCoordinatorLaunchAllowed`.
  Admission applies it to the caller. Its sibling,
  `Policy.NamedCoordinatorSessionEligible`, applies it to an existing session's
  record, and every create path and resume rechecks the session with it. The
  delegate decision route (S2) is to call the same sibling, so admission and
  decision cannot drift. The API records the launcher in the annotation
  `dev-env.haynesops.com/coordinator-launcher`. No ordinary session, named
  coordinator session, coordinator host or deeper workbench session launches its
  own delegate, and the portal and the operator's standby never launch one.
- **One holder.** At most one session holds each account. A session holds it from
  its create until it is Archived or Failed. A Suspended session releases it only
  when its operating mode is Suspended too and a live read finds no pod it
  controls that has not ended. That covers a resume the reconciler has not acted on
  yet, and a private-history session that reports Suspended while its pod still
  runs. A second create, or a resume, gets a 409 while another session holds it.
  An idempotent repeat of the holder's own create still gets the holder back.
- **Where the check runs.** Every create and every resume of such a session runs
  the check and its write under the replica's create lock, so on one replica they
  cannot interleave. Two racing through two API replicas can both pass; the
  delegate decision route (S2) must recheck that one session holds the account.
- **Admission record.** The API labels an admitted session
  `dev-env.haynesops.com/coordinator-identity: <account>`. The operator runs the pod
  as the account only when that label names the profile's account. Any other
  session on the profile (a kubectl create without the label, or a create while
  the templates could not be read) runs as `dev-env-agent`. Hold pods never use the
  account, and the workbench cue `DEV_ENV_WORKBENCH` stays empty.
- **No inheritance.** A child of a session on such a profile runs on the default
  profile and may not name a profile. With the templates as live on 2026-10-31,
  that is `full`, which is the `coordinator` profile P6 plans without the account.
- **API.** A token of the account is a `session` caller only when it is bound to a
  pod that runs as that account, that its `AgentSession` controls, and whose
  session carries the admission label for that account. This is the workbench
  session-pod rule plus those two checks, and it has no client fallback: a token
  bound to no pod, or to a pod no session controls, gets a 403. No phase is
  checked, as for every session, so heartbeats go on while it is Pending, Idle or
  Draining.
- **Not a coordinator.** The caller keeps every session route: heartbeat,
  coordination, grants and inbox. It is never a client or a coordinator host, and
  it gains no authority a `dev-env-agent` session lacks.
- **Disjoint configuration.** `--coordinator-hosts`, `--human-service-account` and
  `--client-service-accounts` refuse such an account in the session namespace.

The operator turns these rules on unconditionally, as it does for the workbench
account; there is no flag. They stay inert because nothing in the cluster uses the
account: none existed live on 2026-10-31, and no template names one. Activation is
haynes-ops P6, under the global template hold:

1. the ServiceAccount `dev-agents/dev-env-coordinator-lead`, with exactly
   `dev-env-agent`'s bindings;
2. `dev-env-agent-guard`'s match extended to that username;
3. a `coordinator` profile in `dev-env-templates`.

Delegate decisions are a separate story, DESIGN-042 S2.

**D-19 as built, and S-12 (2026-10-07, KICKOFF 8.4; haynes-ops #3477, #3479).**
haynes-ops `apps/dev-env-system/rbac/` holds the ServiceAccounts, the Roles of the
table below and three ValidatingAdmissionPolicies; `apps/kyverno/policies/app/` holds
the Kyverno exec rule.

- **Where each rule lives.** `dev-env-agent-guard` is #3392's option 1 in full for
  the agent: Job create, workload restart, CronJob suspend, Flux reconcile and
  suspend, ExternalSecret force-sync. It stands alone, so it can bind v1's identities
  too if #3392 is mitigated for v1. `dev-env-identity-guard` repeats the Job, Flux and
  ExternalSecret rules for grant identities. The Kyverno `ValidatingPolicy`
  `dev-env-exec-guard` keeps only the part of the exec rule that needs the target pod:
  a listed privileged ServiceAccount, or a privileged or host-PID pod.
- **The VAP sees `CONNECT`** (S-12). Exec, attach and API-server proxy reach a
  ValidatingAdmissionPolicy as `CONNECT` on `pods/exec`, `pods/attach` and
  `pods/proxy`. So the identity guard refuses them in the three dev-env namespaces
  itself. It also refuses exec and attach in the controller namespaces (`kube-system`,
  `kyverno`, `flux-system`, `external-secrets`, `cert-manager`, `ceph-csi`,
  `openebs-system`, `volsync-system`, `k8tz`). That part cannot live in Kyverno:
  Kyverno never sees `kube-system` or `kyverno`, because its `resourceFilters` and its
  webhook `namespaceSelector` skip them.
- **Added to the design.** (1) A Job, and any pod spec a dev-agents identity creates or
  changes, meets the Pod Security baseline: no added capability outside the baseline
  set, no Unconfined seccomp or AppArmor, no hostPort, unsafe sysctl, unmasked proc or
  custom SELinux label, besides "not privileged, no hostPath or host namespaces".
  Kyverno's `pod-security-baseline` fails open, and its exceptions match Job names an
  agent can choose (`volsync-src-*`). The PR review found this. (2) Exec into a
  privileged or host-PID pod is refused, because that is root on its node. (3) The
  privileged list was built from the cluster's ClusterRoleBindings. It holds v1's
  `dev/dev-env` and `upgrade-agent/dev-env-ops`, which carry v1's unguarded tier. (4)
  The identity guard also refuses TokenRequests, ephemeral containers, the node proxy
  and CSR approval. This backs up the break-glass role's RBAC.
- **What the guard cannot cover.** The API server never sends `admissionregistration.k8s.io`
  objects to admission policies or webhooks: the policies, their bindings and webhook
  configurations. So RBAC protects the guard, not the guard itself. No v2 role may
  write those objects, and break-glass excludes them (6.12).
- **Failure.** Every policy uses `failurePolicy: Fail` and has no `paramRef`. A
  username match condition runs first and cannot fail, so an error refuses only a
  `dev-agents` identity. A missing param object is checked *before* match conditions,
  so a `paramRef` could refuse a request cluster-wide. The short lists are therefore
  variables in the policy. Kyverno 1.19 copies a CEL policy's match conditions into
  its own webhook, so the exec guard also fails closed only for `dev-agents`
  identities.
- **The table's rows, as built.** The operator's rights on its own CRD group are in
  its `dev-agents` Role, not a ClusterRole. Its cache lists only `dev-agents`
  (`controller.CacheOptions`), so nothing needs the group cluster-wide, and only
  `tokenreviews` stays in a ClusterRole. Leases are get, create and update for the
  operator and the keeper, the verbs client-go's LeaseLock uses. The keeper has
  D-52's rights, with no TokenReview until plan 03. The RBAC app also creates the
  ServiceAccounts, so the HelmReleases do not.
- **The short lists.** A pod may run as `default` and as no other ServiceAccount. A
  Job may mount only the volsync restic repositories (`<app>-volsync-aws-secret`),
  which the unlock runbook needs.
- **S-12** ran as Job `s12-baseline-guard-2` in `dev-agents` under `dev-env-agent`
  (00 has every check). It refused 24 #3392 paths and 5 dev-env-namespace actions, and
  allowed 16 runbook actions. A first run passed 44 of 45 checks. The one miss was the
  test's: it picked a finished pod, and kubectl refused before sending anything.
  Before merge, the same script ran against kube-apiserver 1.35 on the Flux,
  ExternalSecret, volsync and `AgentSession` CRDs. The real `flux` 2.9.6 CLI passed
  for suspend, resume, reconcile, `--with-source`, `--force` and `--reset`. The
  Kyverno 1.19.1 CLI checked the exec rule.
- **Not yet in the cluster:** the break-glass half of S-12, which needs plan 07's
  `dev-env-grant-breakglass`. On the local API server, a cluster-admin-bound
  `grant-test` identity was refused each of these: a `kube-system` write, a pod as
  headlamp, a new Secret reference, a privileged patch, an RBAC write, a CRD delete, a
  Flux spec patch, an ExternalSecret delete, a hostPath PV and a TokenRequest. It was
  allowed a `kube-system` eviction and an image change that kept the pod's Secrets.

| Identity | Grants | Note |
|---|---|---|
| `dev-agents/dev-env-agent` (session pods) | Cluster-wide read (v1's read rules, no Secrets) + `dev-env.haynesops.com` read. v1's write and proxy verbs cluster-wide, under `dev-env-agent-guard`. The `database` PVC-delete binding, as v1. | **At most v1's tier, minus the #3392 escalations, and nothing in the three dev-env namespaces.** No write to its own CRDs: every v2 write goes through the API. |
| `dev-agents/grant-<id>` (one per kube grant) | Exactly the granted role, in the granted namespaces, until the grant expires, under `dev-env-identity-guard`. | Created and deleted by the broker. Its token lives in the session pod's tmpfs. Never valid in the three dev-env namespaces. |
| `dev-env-system/dev-env-operator` | Roles in `dev-agents` and `dev-tools`: pods (create, delete, get, list, watch, patch), `pods/exec` create, `pods/log` get, `pods/eviction` create, PVCs (create, delete, get, list, watch, patch: archive lifts the volume's finalizer, D-51) and Services (create, delete, get, list, watch), namespaced CiliumNetworkPolicies in `dev-tools` (tool ingress and declared egress) and get/delete on namespaced CiliumNetworkPolicies in `dev-agents` (the expiry backstop reads by name and deletes with verified ownership and UID; D-64), events (core, and `events.k8s.io` create and patch: the rescue and archive events, D-51). No write on `CiliumClusterwideNetworkPolicy`. Its own CRD group (with `agentsessions/finalizers` update) in the `dev-agents` Role, where the sessions live; ClusterRole: `tokenreviews` create. Leases (get, create, update) in its own namespace, and `get`, `list`, `watch` on the ConfigMap `dev-env-templates` there by `resourceNames` (D-44). | No cluster-wide pod or PVC rights, no Secrets, no `bind`. |
| `dev-env-system/dev-env-broker` | RoleBindings and ClusterRoleBindings (create, delete); `bind` only on the grant role catalog by `resourceNames`; ServiceAccounts and `serviceaccounts/token` in `dev-agents`; CiliumNetworkPolicies in `dev-agents`; `pods/exec` in `dev-agents` (installs grant tokens); status of `AccessGrant`; read on the `dev-env.haynesops.com` group for the console's session list. No write on `CiliumClusterwideNetworkPolicy`, admission policies or Secrets. | The most privileged v2 identity: it can hand out the break-glass role. It accepts approvals only from Tom's Authentik identity and runs where agents cannot write or exec. |
| `dev-env-system/dev-env-keeper` | Role in `dev-agents`: Secrets get, update and patch on `resourceNames` `dev-env-gh-token`, `dev-env-ops-gh-token`, `dev-env-claude-live`, `dev-env-codex-live` only; for credential grants (Q-07), also `pods/exec` in `dev-agents` and read on `AccessGrant`. ClusterRole: `tokenreviews` create. Leases (get, create, update) and Events (create, patch) in its own namespace (D-52). Plan 01 grants the Secrets `patch` only (D-52). | The four Secrets are created empty by GitOps, so no `create` is needed. |
| `dev-env-system/dev-env-gpu-guard` (DaemonSet on GPU nodes) | Role in `dev-tools`: pods get, list; `pods/eviction` create. Read on the budgeter's Lease in `dev-env-system`. | Evicts agent GPU pods only; works when the operator is down (8.2). |
| `upgrade-agent/<caller>` (alert-responder, upgrade-shepherd, triage, health-gate, the curation CronJob) | No new Kubernetes rights. Their projected token for the `dev-env-operator` audience lets them call the API, within their `CallerPolicy` (3.7). | They no longer need write on the `upgrade-work-orders` ConfigMap once plan 10 moves them. |
| `dev-agents/dev-env-workbench` | Role in `dev-agents`: pods get, list; `pods/exec` create. | Tom's IDE. Also the one account a profile may run sessions as (`serviceAccount: dev-env-workbench`, Story110 T24; since 2026-10-31 a named coordinator identity, the row below, may be named too): a session in it has the Role above and nothing cluster-wide, so it can run `agent-run login`, `pair` and `attach` (`DEV_ENV_WORKBENCH=1` lifts agent-run's own refusal; RBAC is the real gate). The operator treats a token bound to such a session's pod as that session, so it heartbeats; an unbound token is the client's. Hold pods never use it. *(Since 2026-10-20, haynes-ops #4141, it also holds v1's OPERATOR tier cluster-wide; see "D-19, workbench operator tier".)* |
| `dev-agents/dev-env-coordinator-<name>` (not provisioned) | Planned by DESIGN-042 P6: exactly `dev-env-agent`'s bindings, under `dev-env-agent-guard`. | A named coordinator identity (2026-10-31, S4, source only): a profile other than the default may run its sessions as it. Only Tom, a client or a top-level workbench session launches such a session, only a Claude one, one at a time per account, and its children run on the default profile. A token bound to such a session's pod is that session; any other token of it gets a 403. It is never a client or a coordinator host. See "D-19, named coordinator identity". |
| `dev-env-system/dev-env-human` | none (token audience only) | Exists so Tom's laptop can mint an API token (D-05). |
| tool pods (`dev-tools`) | none: no ServiceAccount token is mounted | As blender-authoring and audio-authoring today. |

The v1 pod keeps its cluster-wide binding until cutover; it runs no v2 session and
holds no v2 credential, but it can still reach the v2 namespaces. Phase 1 checks
`kubectl auth can-i` and the guard from a session pod for each denied path. S-12 ran
those checks from a Job as `dev-env-agent` (2026-10-07, passed). Plan 01's acceptance
repeats them from the first task pod.

Naming note: the ClusterRole `dev-env-operator` is v1's **OPERATOR tier** for agents.
The new **operator** component runs as ServiceAccount `dev-env-operator` in another
namespace with its own Roles. Same words, different things; the ClusterRole keeps
its name because a ClusterRoleBinding's `roleRef` cannot change.

### 6.12 Access: no prompts in the pod, control at the platform

#### Pod shell grants (OpenProject #945)

A session can ask to open a shell in one named container of an existing pod,
including a pod the Kyverno exec guard normally refuses. The operator reads the
pod once and stores its UID with the namespace, pod name and container name.
The same read records whether the pod has a privileged container, uses host
PID or runs as a ServiceAccount on the exec guard's privileged list. These
request-time facts are immutable and included in the approval's scope digest.
The card identifies them as a snapshot. An ephemeral container can be added
later without changing the pod UID.
The request uses the kube grant TTL range of 10 to 60 minutes. The dev-env
identity guard's protected namespaces and namespaces skipped by Kyverno are
outside this route.

The grant Ask shows the namespace, pod, container, security facts, reason and
time allowed for new connections. Any portal admin can answer. The broker
records the approver as `authentik/<preferred_username>` and binds approval to
that pod UID.
Standing policies, attestations and delegates cannot approve a pod shell grant.
The broker checks the target again and installs the usual short-lived kube
credential. Its per-grant Role can get that pod and create its exec
connection. Kyverno checks the exact container and live pod UID for each new
connection, and requires an active, unexpired grant.

A permanent pod read error denies a pending grant or revokes and fails an
active grant. The broker retries recognized temporary API or transport
failures, including temporary DNS errors. Unclassified errors fail closed.

Replacing the target pod does not trigger a broker reconcile. Its name-based
Role can remain until the next reconcile or expiry. Kyverno refuses new
connections to a replacement UID during that time.

The operator and broker each need cluster-wide named Pod reads for the UID
checks. The broker needs get, create and delete on Roles and holds
`create pods/exec` in RBAC so Kubernetes lets it delegate that permission.
The broker admission guard keeps direct exec in `dev-agents` and permits
only a one-pod Role and a same-name RoleBinding to its own grant
ServiceAccount. Install and verify that guard before widening the broker's
RBAC. Kyverno uses its existing named AccessGrant lookup in `dev-agents`.

Expiry, release or session end removes the ServiceAccount first, then the
RoleBinding and Role. The deadline stops new shells. A shell opened before
the deadline keeps running until it is closed.

**Q-945-01, 2026-11-21.** Tom approved that limit on his phone. His answer
was “Fine, home lab (Recommended)”.

Pod replacement between admission and stream setup is a known race. The UID
check runs at admission, and Kubernetes resolves the pod name again when it
opens the stream. Install the CRDs and check both admission guards and the
existing grant Ask prerequisites before activation.

**S6 source amendment, 2026-10-31 (ADR-014).** Attested maintenance requires the live requester's explicit depth label `0` and a creator in `--attested-maintenance-creators`; an unset list follows the configured maintenance human ServiceAccount, and an explicitly empty list admits none. Children, missing parents and missing or malformed depth fail closed. Approval, executor creation and active rechecks share this eligibility rule. Creator removal ends the approval and uses the termination-proof cleanup tail. This grants no runtime activation and does not require a human approval actor. See [ADR-014](../adrs/014-attested-maintenance-creators.md).

Tom (2026-10-06): agents should skip permission prompts for their own vendor's tools,
as `--dangerously-skip-permissions` does now, while he keeps control over cluster
and external access, which an agent would have to request. Today agents hit
limits, ask him in chat, and sometimes go through the headlamp pod.

**D-23. No approval prompts inside a session pod.** Claude Code runs with
`--dangerously-skip-permissions`, Codex with approval `never` and sandbox
`danger-full-access` (`requirements.toml`), and opencode with every permission set to
`allow`. v1 already does this for Claude and Codex (`agent-run.sh` defaults to it).
A prompt inside the pod protects nothing the platform cannot, and it stalls headless
work. The boundary is the platform: what the pod's identity may do (6.11), where it
may connect (6.10), what it holds (D-18; Q-07 decided), and grants that widen those for a
while.

**D-25. An access broker grants more, for a while, on request.**

```mermaid
sequenceDiagram
  participant A as agent (any harness)
  participant O as operator API
  participant B as broker
  participant T as Tom's phone
  A->>O: agent-run grant request (or MCP request_access)
  O->>B: AccessGrant created, Pending
  alt a GrantPolicy in git matches
    B->>B: Approved by policy
  else no policy matches
    B->>T: Pushover: summary + approval link
    T->>B: Approve on the page (Authentik login)
  end
  B->>B: create ServiceAccount + RoleBinding, or CNP
  B->>A: install grant token (agentd ctl grant-install)
  O->>A: message "grant approved", with its expiry time
  Note over B: at expiry, delete binding, ServiceAccount or CNP
  B->>A: grant expired
```

```yaml
apiVersion: dev-env.haynesops.com/v1alpha1
kind: AccessGrant
metadata:
  name: grant-1006-134210-9f1c         # also its ServiceAccount, bindings and policy (D-54)
  namespace: dev-agents                  # beside the sessions (D-54)
spec:
  requester:                             # from the caller's token, never from the body
    session: haynes-ops-1006-1310
    repo: haynes-ops
    profile: full
  type: kube                             # kube | egress | credential | breakglass (lease: plan 09)
  kube:
    role: dev-env-grant-workloads        # from the grant role catalog
    namespaces: [home-automation]
  ttl: 1h
  reason: "Patch zigbee2mqtt Deployment image to test 2.12.1 before the PR"   # agent-written
status:
  phase: Active                          # Pending | Active | Denied | Expired | Released | Failed
  approvedBy: authentik/tom              # or policy/<name>
  approvedAt: "2026-10-06T13:43:10Z"
  expiresAt: "2026-10-06T14:43:10Z"
```

Grant types:

| Type | Made of | Revoked by | Longest TTL |
|---|---|---|---|
| `kube` | ServiceAccount `grant-<id>` in `dev-agents`, RoleBindings (or a ClusterRoleBinding) to a role from the catalog, and a token from TokenRequest with the grant's TTL. agentd writes it to tmpfs as kube context `grant-<id>`; `agent-run grant use <id>` switches to it. | The token's own expiry; then the broker deletes the ServiceAccount and bindings, which invalidates its tokens at once. | 8 h |
| `egress` | A CiliumNetworkPolicy selecting `dev-env.haynesops.com/session: <id>`, with `toFQDNs`, `toCIDR` or `toEndpoints` and ports. | Deleting the policy. | 8 h |
| `credential` (Q-07, Tom 2026-10-06) | The keeper writes the file into the pod's tmpfs. The credential itself is short-lived: an SSH certificate from the keeper's CA for hw-ssh, valid for the grant's TTL; a Proxmox API token for `dev-env@pve` with `expire` set to the grant's end, minted by the keeper over SSH (Q-15, Tom 2026-10-07): with a certificate from its own CA it runs `sudo pvesh create /access/users/dev-env@pve/token/<grant> --expire <end> --privsep 0` on a Proxmox node, and deletes the token when the grant ends. The operator token cannot mint one, and v2 never holds it. If the mint fails, the grant fails closed: it is refused and Tom is told. No long-lived Proxmox token enters a session pod. | Removal, and the credential's own expiry. A value an agent has read cannot be un-read; that is why short-lived credentials come first. | 4 h |
| `breakglass` | A `kube` grant bound to ClusterRole `dev-env-grant-breakglass` cluster-wide (D-27). | As `kube`, then the keeper forces a refresh of both logins. | 1 h |
| `lease` | The LLM lease of 8.3, approved through the same policies. | Label removal. | per pool |

The **grant role catalog** is a set of ClusterRoles in haynes-ops, and the broker
holds `bind` on those names only, so it cannot hand out anything else. The built-in
`edit`, `admin` and `cluster-admin` are not in it: `edit` and `admin` include Secret
read and write and pods under any ServiceAccount, which would reopen #3392 inside
every granted namespace. What each role allows, plainly:

| Role | Allows (in the granted namespaces) | Note |
|---|---|---|
| `dev-env-grant-workloads` | create, update, patch, delete Deployments, StatefulSets, DaemonSets, Jobs, CronJobs, Services, ConfigMaps, pods | Pods still run as `default` or a listed ServiceAccount, and no new Secret reference may be added (identity guard). It still **reads every Secret its namespace's workloads already mount**: changing such a workload's image or command is enough. The approval page says so, and a GrantPolicy may auto-approve it only for namespaces it names one by one. |
| `dev-env-grant-storage` | create, delete PVCs and VolumeSnapshots; delete StatefulSets | The observability and CNPG cases v1 solved with one-off Roles. |
| `dev-env-grant-secrets-read` | get, list Secrets | Always shown with its namespaces in red on the page. |
| `dev-env-grant-nodes` (cluster-wide) | cordon, uncordon, drain (evictions), node labels and taints | The talosw01 drain of 2026-09-25 was a headlamp job. Its evictions in the dev-env namespaces stay refused: before a drain, `agent-run fleet evacuate <node>` has the operator move that node's sessions and tool instances (below). |
| `dev-env-grant-breakglass` (cluster-wide) | every verb on every resource except Secrets, `serviceaccounts/token`, `nodes/proxy` (the kubelet API bypasses admission), `pods/ephemeralcontainers`, the verbs `bind`, `escalate` and `impersonate`, RBAC objects, CSR approval, admission policies and webhooks, Kyverno policies, CustomResourceDefinitions, APIServices, Flux objects, `external-secrets.io` objects, `CiliumClusterwideNetworkPolicy` and the `dev-env.haynesops.com` CRDs | Built from API discovery minus that list; a CI check regenerates it when the cluster gains an API group. The identity guard applies on top. |
| `dev-env-grant-namespace-operator` (DESIGN-042 5.1) | exec into pods; get, list and delete pods; patch Deployments and StatefulSets (rollout restart); create and delete Jobs; read ConfigMaps and events. No Secret rule: each grant's own Role allows `use` on exactly the Secrets it names | New pods and Jobs may reference only the grant's named Secrets. **"No Secret get or list" does not mean "cannot read Secrets"**: exec reaches every Secret the namespace's pods already hold, and their ServiceAccount tokens, and a command in a Job that uses a named Secret can print it. For grant identities, rule 3 of the installed `dev-env-identity-guard` (not `dev-env-agent-guard`) limits created Jobs to the namespace's **default ServiceAccount**. The residual authority is that account's RBAC plus the existing exec reach. No standing policy approves the role. The ClusterRole is haynes-ops P4 and not yet in git. |

*Amendment 2026-10-31 ([DESIGN-042](042-homelab-operator-access.md) S5, source only;
DESIGN-042 is proposed in PR #782; revised the same day by the lead's decision Q1 and
the coordinator's review of PR #785).* A kube grant may now name Secrets.

- **The grant names them.** `KubeGrant.secrets` holds 1 to 16 Secret names, each a
  DNS-1123 subdomain, so there is no wildcard and no pattern. A
  `dev-env-grant-namespace-operator` grant must name at least one, and no other role
  takes any. The names hold in every namespace the grant names. The scope digest covers
  them, sorted, so an attestation or a delegate decision binds the exact list. A grant
  that names none digests byte for byte as before.
- **The policy does not.** A policy for the role names its namespaces and may deny
  Secrets (`KubePolicy.deniedSecrets`: up to 32 exact names, or prefixes ending in
  `*`). It does not list the Secrets it allows, so a new Secret needs no policy change.
  No standing policy approves the role: the schema requires `spec.attested` for a
  policy that names it, and the broker's standing match approves nothing through such a
  policy or for such a grant.
- **Who approves the list.** Mode (a), the requester's own attestation, applies only
  when the policy opts in with `attested.allowSecretUse: true`. The policy may
  instead carry only `delegated`, or both blocks; delegated Secret use does not
  enable the attested path without that opt-in. The schema allows that field only
  on a policy that names the role. Mode (b), a delegate decision, arrives
  with S2. Tom's own decision (`Decide`) needs no policy. **Activation-review risk for
  Tom:** within a policy's namespaces, an approver may authorize the use of any Secret
  the deny list does not name.
- **Exposure, plainly.** "No Secret get or list" must not be read as "cannot read
  Secrets." Exec into a namespace's pods reaches every Secret they already hold in their
  env or volumes, such as Prowlarr's own API key, and each pod's ServiceAccount token,
  so the grant can also act as those workloads' ServiceAccounts. A command the agent
  chooses, in a Job that uses a named Secret, can print it. So the class effectively
  grants read of every Secret mounted in the namespace's pods, plus the named ones. The
  named-Secret guard bounds only what a new pod may add. The baseline `dev-env-agent`
  already has the same exec, outside the guarded namespaces.
- **Use is RBAC, checked per reference.** For each granted namespace, the broker gives
  the grant's ServiceAccount the catalog RoleBinding `<grant>` plus a Role and a
  RoleBinding named `<grant>-secret-use`. Their one rule is the custom verb `use` on
  `secrets`, with `resourceNames` set to the grant's Secrets. Revoke deletes the
  secret-use binding and Role first, then the catalog binding, then the ServiceAccount.
  P5's new ValidatingAdmissionPolicy `dev-env-grant-secret-names` matches pod-bearing
  requests from `dev-agents/grant-*`. For each added reference, up to 16, it asks the
  authorizer whether the requester may `use` that Secret, by name, in that namespace. It
  takes no params, so it fails closed:
  - without the caller's own binding, nothing is allowed;
  - another grant's Role never helps;
  - an ended grant authorizes nothing.

  An earlier draft took every AccessGrant as a param. That fails open: the API server
  refuses only when one param's evaluation fails, and a paramRef cannot select the
  requester's own grant.
- **The API.** `POST /v1/grants` takes `secrets` only for type kube with this role, and
  answers 422 otherwise. It refuses a duplicate, more than 16 names, or a name that is
  not a Secret name. It stores the names sorted. The grant view (show and list) returns
  exactly the names the scope digest covers, so an approver sees what it binds. A
  request that differs only in its names never merges into another grant. A decision
  bound to another list's digest gets 409.
- **What release or expiry stops.** Release or expiry deletes the grant's RoleBindings
  and its ServiceAccount, so a new API call fails at once. Three things outlive it:
  - An exec stream already open was authorized at connect, and may run until it
    closes.
  - A Job or Pod the grant created keeps running unless it is bounded. So
    `dev-env-grant-secret-names` requires every grant identity's Job and Pod to set
    `activeDeadlineSeconds`, at most 3600, on create, and an update may not lift or
    raise it. The policy cannot see the grant's TTL, so the cap is a fixed hour,
    DESIGN-042's longest TTL for this class. It also bounds app-operator (C1) Jobs.
  - A Secret value already printed or copied cannot be recalled.
- **What "added" means.** A reference is added when its Secret becomes newly visible
  to the containers (env, envFrom, a secret or projected volume), or is newly referenced
  at all. The second case covers a source only the kubelet uses, such as
  `csi.nodePublishSecretRef`. The volsync short list (`*-volsync-aws-secret`) stays
  exempt, as in the identity guard. Widening a reference to the same Secret, such as one
  key to a whole `envFrom`, is not an added reference: that is a residual risk.
- **Where the proposals live.** The ClusterRole and the policy are proposed in
  `internal/broker/testdata/proposed-haynes-ops/`. They are not copies of haynes-ops.
  The broker's envtest suite proves them on the 1.35 API server, with identities that
  the broker's own `ensure` and `revoke` make and end.
- **Inert.** No GrantPolicy names the role, and the live CRD's role enum refuses it
  until the CRD copy (R1), so a request for it fails at create. The haynes-ops pieces are P4 and P5:
  - P4: the ClusterRole; the broker's `bind` on it; create, get and delete on Roles;
    `use` on secrets; and the broker-guard entries for `<grant>-secret-use`.
  - P5: the policy, and an identity-guard rule 4 clause that leaves a grant identity's
    added references to the policy and caps Job deadlines at 3600 seconds.

  **Any-ServiceAccount Job HIGH — premise refuted:** rule 3 of the installed
  `dev-env-identity-guard` (not `dev-env-agent-guard`) applies to grant identities
  and limits created Jobs to the granted namespace's default ServiceAccount.
  The residual authority is that account's RBAC plus exec reach into existing
  pods, including their Secrets and ServiceAccount tokens. The named-Secret
  guard only bounds direct Secret references. This is a factual correction,
  not risk acceptance or new hardening. The activation proposal and user risk
  review remain separate.

  Until P4, a namespace-operator grant that somehow got approved would fail when the
  broker creates its Role.

**Draining a node with sessions on it.** `agent-run fleet evacuate <node>` (API `POST
/v1/fleet/nodes/{node}/evacuate`) asks the operator to move that node's sessions:
each one drains at its next idle moment, as Q-03 does for revisions, or within a
deadline (default 30 minutes) is suspended after rescue, and its tool instances stop.
Because it suspends sibling sessions, only Tom (his laptop or the workbench) or a
caller holding an active `dev-env-grant-nodes` or break-glass grant may call it, and
the operator refuses it unless the node is already cordoned, so the resumed sessions
land elsewhere. A drain
by another identity, such as a Talos upgrade through Omni, evicts session pods
directly: that cuts a busy turn, but the volume stays and the operator resumes the
session on another node.

**No grant reaches the dev-env namespaces.** The `AccessGrant` and `GrantPolicy` CRD
validation, and the broker, refuse `dev-env-system`, `dev-agents` and `dev-tools` as a
target for every grant type, and the identity guard (6.11) refuses any request there
from a grant identity even if one slipped through. Tom works in those namespaces with
his own credentials.

**Standing grants are code.** `GrantPolicy` resources live in haynes-ops (namespace
`dev-env-system`). Each one matches requests (requester profile, repo or agent kind;
grant type; namespaces and role; FQDN or CIDR patterns; longest TTL) and approves
them at once, recorded under the policy's name. Examples: egress to the 3D printer's
LAN address for haynes-quest sessions, 2 h; role `dev-env-grant-workloads` in
`frontend` for haynesnetwork sessions, 1 h, which records that Tom accepts an agent
reading the Secrets that `frontend`'s workloads mount; leases on the shared LLM pool
up to 60 minutes. CRD validation rejects any GrantPolicy for type `breakglass`, for
role `dev-env-grant-breakglass` or `dev-env-grant-secrets-read`, or for a dev-env
namespace, so no policy can approve those. It also rejects a GrantPolicy for
`dev-env-grant-workloads` whose namespaces are a wildcard or a pattern: each
namespace is named. The day-one policy set
covers preapproved OPERATOR and accepted credential scopes. Preserve accepted
Headlamp tasks through the existing owner-directed route or an equivalent route
with the same directive requirement. The deployed baseline (6.11) does not yet
preserve effective parity; R-04 records the blocking gaps.

**Limits and audit.** At most 3 pending requests per session; identical requests
merge. A request nobody answers in 30 minutes ends as `Denied` (timeout). Every grant
is kept for 90 days as a resource and logged to Loki with requester, parent session,
reason (shown as agent-written), scope, approver (policy name or Tom's Authentik
user) and times. Talos writes the API server's audit log on each control-plane node;
every action under a kube grant appears there as `grant-<id>`. Shipping those lines
to Loki is part of plan 07.

**The broker** is the operator binary in a second mode (`dev-env-operator broker`),
deployed as its own Deployment with its own ServiceAccount (6.11), so the operator,
which serves agents all day, holds none of these privileges. Agents cannot write
`AccessGrant` or `GrantPolicy` objects; they request through the API. A broker
outage stops new grants and nothing else: kube grants still die with their tokens,
and the operator deletes expired grants' network policies as a backstop. Upgrading the broker
never touches sessions (5.1 applies to it).

**D-54 (2026-10-07, plan 07 step 1). The `AccessGrant` and `GrantPolicy` schema as
built.** `api/v1alpha1/accessgrant_types.go`; an envtest suite proves each rule.

- **Where they live.** AccessGrants live in `dev-agents`, beside their sessions, not
  in `dev-env-system` as the example above showed. The operator's cache and its Role
  for its own CRD group are in `dev-agents` (6.11, as built), and so are the grant
  ServiceAccounts and network policies. Agents still cannot write them: their RBAC
  reads the group only, and the identity guard refuses any write in `dev-agents`.
  GrantPolicies live in `dev-env-system`, applied by Flux from haynes-ops.
- **One name for everything.** A grant is named `grant-<MMDD>-<HHMMSS>-<4 hex>`. The
  same name is its ServiceAccount, its bindings and its network policy, so the audit
  log's `system:serviceaccount:dev-agents:grant-...` is the grant itself, and the
  identity guard's `grant-` prefix (D-19, as built) already matches it.
- **Spec.** `requester` (session, repo, profile, agent, parent: the API copies them
  from the calling session, never from the body), `type`, one of `kube`, `egress`
  or `credential` to match the type (`kube` for `breakglass` too), `ttl`, `reason`
  (shown as agent-written) and `release`. Spec is immutable after create, except
  `release`, which only goes from false to true: it is how the API asks the broker
  to end a grant early, because the API holds no status write.
- **Status is the broker's.** Only the broker writes `accessgrants/status`: phase,
  who approved or denied it and when, the TTL it was approved for (Approve for less
  time), expiry, end, when Tom was notified, the ServiceAccount, and the pod it was
  last installed in. The operator's API cannot approve a grant, because it cannot
  write status.
- **TTL.** From 10 minutes, the shortest token TokenRequest issues, to the type's
  longest: 8 h for `kube` and `egress`, 4 h for `credential`, 1 h for `breakglass`.
- **Egress.** A grant names DNS names (exact, or one leading `*.`), CIDRs, or
  in-cluster pods by namespace and labels, and at least one port. In-cluster
  destinations go by endpoint, never by name: a `.local` name is refused, because
  Cilium enforces in-cluster traffic by the destination pod's identity, which an
  endpoint rule names. An endpoint's labels are plain pod labels: the
  `io.kubernetes.`, `io.cilium.` and `k8s.io/` meta labels, and Cilium's `k8s:` or
  `reserved:` sources, are refused, so a selector cannot leave its namespace (the
  advisory review on #66 found this).
- **Credentials.** `proxmox` and `hw-ssh` (Q-07).
- **GrantPolicy.** It matches a request when the type is its type, the requester's
  profile, repo and agent are in each list it sets (it sets profiles, repos or both),
  the request's scope lies inside its scope, and the TTL is at most `maxTTL`. A
  `description` says what Tom accepts by it. The schema refuses type `breakglass`,
  roles `dev-env-grant-breakglass` and `dev-env-grant-secrets-read`, profile `ops`,
  a dev-env namespace, and a namespace that is not a plain name. A policy's name is a
  DNS label of at most 63 characters, because a grant records it as `policy/<name>`.
- **Not yet.** Type `lease` joins with plan 09.

**D-56 (2026-10-07, plan 07 step 2). `/v1/grants` as built.**
`internal/apiserver/grants.go`; the wire types are in `apiv1`.

- **Routes.** `POST /v1/grants` requests a grant. `GET /v1/grants` lists every
  grant, newest first, with the filters `session`, `phase` and `mine`. `phase` is
  exact: `Pending`, `Active`, `Denied`, `Expired`, `Released` or `Failed`, and any
  other value is a 400. A grant the broker has not seen yet shows as `Pending`.
  `GET /v1/grants/{name}` shows one grant. `DELETE /v1/grants/{name}` releases it.
  Every caller the API serves may read: agents can read AccessGrants anyway, and
  `agent-run grant list --all` shows requester, approver and times.
- **Who may request.** Only a session, because a grant is installed in a session's
  pod. Tom and clients get a 403 that says grants are requested by sessions and
  approved on the broker's page. A session being reaped gets a 409.
- **Requester from the token.** `spec.requester` is the calling session: its name,
  its `spec.repo`, the profile its pod was built with, its `spec.agent` and its
  `spec.parent`. The body has no requester field, and unknown fields are refused.
  The grant lives in `dev-agents`, carries the label `dev-env.haynesops.com/session`,
  and is named `grant-<MMDD>-<HHMMSS>-<4 hex>` in UTC (D-54). A taken name is tried
  again with new hex.
- **The body.** `type`, `reason` (required), `ttl` (a Go duration), and the fields
  of the type: `role` and `namespaces` for `kube`; `fqdns`, `cidrs`, `endpoints` and
  `ports` for `egress`; `credential` for `credential`. A field of another type is a
  422, because the API would otherwise drop it without a word. For `breakglass` the
  API sets role `dev-env-grant-breakglass`; the body names that role or none. A port
  with no protocol gets TCP, as the schema's default would.
- **Defaults.** The TTL is 30 minutes for break-glass and 1 hour for the rest.
- **Checks.** The API checks only what the schema cannot (D-46's split): the type,
  the TTL's form, the fields each type needs, and no field of another type. The
  schema's rules (D-54: the dev-env namespaces, the TTL bounds, the catalog roles,
  CIDRs, label keys) run at create. The API server's Invalid causes come back as 422
  fields under the request's names: `namespaces[1]`, `ports[0].port`, `credential`.
- **Identical requests merge.** Before it creates, the API lists the session's
  grants from the API server. If one is pending, or Active and not past
  `status.expiresAt`, and not released, with the same type and scope, the API
  returns it with 200 and its `Location`, and creates nothing. Scope is the role
  and namespaces, the FQDNs, CIDRs, endpoints and ports, or the credential; each list
  compares as a set, in any order. TTL and reason take no part. The merge comes
  before the limit below, so asking again at the limit returns the grant.
- **At most 3 pending per session.** A grant counts while it has no phase or
  `Pending`, and is not released. A fourth is a 429 `limit_exceeded`. A replica
  serialises its grant requests together with its session creates, and reads the
  session's grants from the API server, so its checks see its own writes. **The
  limit is per replica:** two replicas can race inside the same few milliseconds, so
  two identical requests can make two grants, and a session can reach 4 pending for
  that moment.
- **Release.** `DELETE` merge-patches `spec.release: true` and answers 202 with the
  grant. The broker then ends it and revokes what it made; the object stays as the
  audit record. The requesting session, Tom and clients may release a grant; another
  session gets a 403. A grant already released or ended is answered with 200,
  unchanged. The API never writes status, so it can neither approve nor end a grant.
- **Approval link.** `--grant-approval-url` is the base URL of the broker's page,
  an https URL. While a grant is pending and not released, its view carries
  `approvalURL`: that base plus the grant's name, which a coordinator shows Tom bare
  (D-26). Empty, the default, links nothing.
- **Reads.** The grant routes read from the API server, not the manager's cache: a
  session polls its grant right after it asks. The routes do not use the
  AccessGrant informer added for D-64's expiry backstop. The operator's
  `dev-agents` Role has `create`, `get`, `list`, `patch` and `watch` on
  `accessgrants`, and nothing on `accessgrants/status` (H1).

**D-61 (2026-10-07, plan 07 step 3). The broker as built: kube and break-glass
grants.** `internal/broker`; `dev-env-operator broker` (`cmd/dev-env-operator/broker.go`).

- **The mode.** Its own flags: `--session-namespace` (`dev-agents`),
  `--policy-namespace` (its own namespace), `--leader-elect`, and the operator's
  metrics and probe addresses. Its Lease is `dev-env-broker.dev-env.haynesops.com` in
  its own namespace. Its cache holds AccessGrants, AgentSessions and session pods
  (`app.kubernetes.io/name: dev-env-session`) in `dev-agents`, and GrantPolicies in
  its own namespace. ServiceAccounts, RoleBindings and ClusterRoleBindings are read
  and deleted by name through the API server, never cached or listed.
- **One grant at a time, read live.** Each reconcile reads the grant from the API
  server, not the cache: a copy that has not seen the broker's last write could make
  an identity for a grant that has already ended. Every status write goes through the
  status subresource with the grant's resourceVersion.
- **The finalizer.** `dev-env.haynesops.com/grant-revoke` goes on every grant the
  broker sees. A deleted grant is revoked, then the finalizer comes off.
- **Checks first.** The broker repeats the schema's rules in Go before anything else:
  the name is `grant-<id>`; type and role go together; the role is in the catalog; a
  cluster-wide role takes no namespaces and the others name some; no namespace is
  `dev-env-system`, `dev-agents`, `dev-tools` or the broker's own; the TTL is within
  the type's bounds. A failure ends the grant `Denied`, `deniedBy: broker`, with the
  reason. At step 3, egress and credential grants ended the same way ("not built
  yet"). D-64 adds egress enforcement; credential grants remain refused until
  step 8.
- **The requester.** The session in `spec.requester.session` must exist and not be
  being deleted. A session missing from the cache is read from the API server before
  a grant ends for it. Once the session is gone, a pending grant ends `Denied` ("the
  session ended") and an active one ends `Released`, revoked.
- **Pending.** Phase "" becomes `Pending`. Then `spec.release` ends it `Released`,
  with nothing made. Thirty minutes after creation it ends `Denied`, `deniedBy:
  timeout`. A matching GrantPolicy approves it at once: `approvedBy: policy/<name>`,
  `approvedTTL` = `spec.ttl`, `expiresAt` = `approvedAt` + `approvedTTL`, phase
  `Active`. Otherwise the Notifier is called once, `notifiedAt` is recorded, and the
  broker looks again at the 30-minute deadline. The message goes at least once: a
  lost status write sends it again.
- **The policy match** (`Match`, a pure function with table tests). Policies in name
  order, first match wins; a policy being deleted matches nothing. A policy matches
  when the type is the same; each requester list it sets holds the requester's
  profile, repo or agent (one that sets neither profiles nor repos matches nobody);
  the profile is not `ops`; `spec.ttl` is at most `maxTTL`; and the scope lies
  inside. Kube: the role is one of its roles and every granted namespace one of its
  namespaces (a cluster-wide role takes none). Egress: every FQDN equals one of its
  FQDNs or lies under one of its `*.suffix` entries (`*.a.x` lies inside `*.x`; `x`
  does not); every CIDR lies inside one of its CIDRs of the same family; every
  endpoint is in one of its endpoints' namespace and carries that endpoint's labels;
  every port and protocol (TCP by default) is one of its ports. Credential: the name
  is one of its names. Break-glass, `dev-env-grant-breakglass` and
  `dev-env-grant-secrets-read` never match, whatever the policy says: the schema
  refuses such a policy, and the broker does not rely on that.
- **Decide and Notifier, step 6's seams.** `Broker.Decide(ctx, name, Decision)`
  records Tom's answer: approve, optionally for less time, or deny with a reason, by
  `authentik/<user>`. It refuses a grant that is not pending (answered, released,
  deleted or past 30 minutes), a TTL longer than `spec.ttl` or shorter than 10
  minutes, an empty approver, an approver that is a policy (for every grant, so for
  break-glass too), and an approval of a grant that fails the checks. It writes status
  only, with the resourceVersion, so any replica can call it; the reconciler then
  makes the grant. `Notifier.NotifyPending` only logs until step 6 brings Pushover.
- **Active.** Past `expiresAt`: revoke, then `Expired`. `spec.release`: revoke, then
  `Released`. Otherwise the broker makes what is missing and looks again at
  `expiresAt`: the ServiceAccount `dev-agents/<grant>`
  (`automountServiceAccountToken: false`), and a RoleBinding `<grant>` in each
  granted namespace, or one ClusterRoleBinding `<grant>` for nodes and break-glass,
  binding the catalog ClusterRole to that ServiceAccount alone. Each carries
  `dev-env.haynesops.com/grant: <grant>`, `dev-env.haynesops.com/session: <session>`
  and `app.kubernetes.io/managed-by: dev-env-broker`; `status.serviceAccount` records
  the name. The grant ends `Failed`, revoked, when an object of its name exists that
  the broker did not make for it (left alone) or that binds something else, when a
  granted namespace does not exist, or when RBAC or the broker guard refuses a create.
- **The token.** Installing it in the pod is step 4, behind the `Installer` interface
  (`Install`, `Remove`). When the session's own pod (named after the session,
  controlled by it, not a hold pod) is Running and its UID is not
  `status.installedPodUID`, the broker mints a token, calls `Install`, and records
  `installedPodUID` and `installedAt`. It mints again only for a new pod UID, so a
  restart mints nothing. With no installer, as in this step, nothing is minted. The
  mint is a TokenRequest for the grant's ServiceAccount and the API server's own
  audience, lasting until `expiresAt`, rounded up to at least 600 seconds
  (TokenRequest's shortest), and never exactly 3607 seconds, which the API server
  would extend to a year.
- **The token is not bound to the pod.** Plan 07 meant it to be: a pod-bound token
  dies with its pod. The API server refuses that. It binds a token only to a pod that
  runs as the same ServiceAccount ("cannot bind token for serviceaccount ... to pod
  running with different serviceaccount name"), and session pods run as
  `dev-env-agent`. The suite keeps a case that shows the refusal. So a token copied
  out of a pod outlives that pod until the grant ends, which is at most the grant's
  TTL. The real revoke is deleting the ServiceAccount: the API server checks the
  ServiceAccount's UID on every request, so every token of the grant stops at once.
- **Revoke** (on `Expired`, `Released`, `Denied` or `Failed` after approval, and on
  deletion). The RoleBindings in each granted namespace, or the ClusterRoleBinding,
  then the ServiceAccount: each is read by name and deleted only when it carries the
  grant's label, with a UID precondition. NotFound counts as done, so revoke can run
  again. Then `Installer.Remove` on the session's pod if it still exists, best effort:
  a failure is logged and never blocks the revoke. Then `endedAt`.
- **Retention.** An ended grant is deleted 90 days after `endedAt`; its finalizer
  revokes once more and lets it go.
- **Watches.** A session that is deleted or starts deleting, and a session pod that
  appears or turns Running, enqueue that session's grants (by the label
  `dev-env.haynesops.com/session` that the API sets, D-56, checked against
  `spec.requester.session`). A GrantPolicy change enqueues every pending grant.
- **Audit.** One log line per decision and per revoke (grant, session, type, role and
  namespaces, approvedBy or deniedBy, expiresAt), and an Event on the AccessGrant for
  each. Never a token; the suite checks the log for it.
- **A restart.** The broker keeps nothing outside AccessGrant objects (5.1). A new
  broker reconciles every grant. For an active one it finds the ServiceAccount and the
  bindings, creates and deletes nothing, writes no status, and mints nothing while the
  pod's UID is the same. The suite proves it: the ServiceAccount's and the binding's
  UID and resourceVersion do not change, and the token still passes a TokenReview.
- **Proved under haynes-ops' RBAC.** The envtest suite runs the broker as
  `dev-env-system/dev-env-broker` with haynes-ops' `broker.yaml`, `broker-guard.yaml`,
  `grant-catalog.yaml` and `operator.yaml`, copied verbatim (haynes-ops d5371366).
  The broker binds every catalog role. RBAC's escalation check refuses it
  `cluster-admin` and a role outside the catalog; envtest aggregates no ClusterRoles,
  so `admin`, `edit` and `view` are empty there, and bind SARs show RBAC refuses
  them. The guard refuses it a token for `dev-env-workbench`, a ServiceAccount not
  named `grant-<id>`, and a binding to another subject, in a dev-env namespace, or of
  a role from the other scope. SARs show that the operator can neither create a
  RoleBinding or ClusterRoleBinding nor bind any role, and that neither can write a
  `CiliumClusterwideNetworkPolicy`. A minted token passes a TokenReview while the
  grant is active and is refused once it is revoked. The suite found a fault in the
  first guard: validation 3 read `request.namespace`, which a cluster-scoped request
  lacks, so every ClusterRoleBinding failed closed. haynes-ops #3531 fixed it.

**D-63 (2026-10-07, plan 07 step 4). Installing kube grants in the session pod.**

- **Memory only.** New session pods have an `emptyDir` volume with `medium: Memory`
  at `/run/dev-env/grants`. `DEV_ENV_GRANTS_DIR` names it, and `KUBECONFIG` names its
  `kubeconfig`. Existing pods keep their spec and process; they gain the volume only
  on a later resume. agentd refuses to create a missing grants directory, so it
  cannot fall back to writing a grant token on the session's disk.
- **The commands.** `agentd ctl grant-install` takes the grant name, role,
  namespaces and expiry as flags, and the token on stdin. It writes a private
  directory per grant with `token` and token-free `grant.json`, and a kubeconfig
  with a context named after the grant. The kubeconfig references token files,
  rather than copying token values. Files are mode 0600 and grant directories 0700;
  a file lock serializes changes, and file replacements are atomic.
  `grant-list` shows scope and expiry, with JSON available; `grant-use` selects a
  live grant or `default`; `grant-remove` deletes the grant and its context.
- **The baseline context.** `default` uses the pod's own projected ServiceAccount
  token, CA and namespace. The server comes from `KUBERNETES_SERVICE_HOST` and
  `KUBERNETES_SERVICE_PORT`, because the pod's `ndots:1` cannot resolve
  `kubernetes.default.svc`. Installing a grant does not select it. Removing the
  selected grant returns to `default`; expired grants cannot be selected.
- **Exec.** The broker installs in the session's own running container by exec,
  with the token on stdin only. A downward-API pod UID is checked before stdin is
  read, so a replacement pod cannot receive a token meant for its predecessor.
  Neither the command, its output nor a transport
  error may expose the token. A successful install records the pod UID; a new pod
  gets another token and install, and a broker restart leaves an installed grant
  alone. The broker records the TokenRequest response's actual expiry and refreshes
  before it when the API server caps the requested lifetime. As D-61 requires, a
  TokenRequest lasts at least 600 seconds: one minted near the grant's end can
  outlive `expiresAt` if the broker is unavailable. Deleting the ServiceAccount at
  the approved expiry remains the authoritative revoke. A pod that lacks the volume is retried three times, then the grant fails
  and its ServiceAccount and bindings are revoked. Retry counts are recorded as
  AccessGrant annotations for that pod UID, so a broker restart keeps the count. The broker never restarts a pod
  to install a grant. Removing the file is best effort after the authoritative
  revoke in D-61.

**D-64 (2026-10-07, plan 07 step 5). Egress grants and the operator expiry backstop.**

- **One policy per grant.** The broker creates a namespaced CiliumNetworkPolicy in
  `dev-agents`, named after the grant and labelled with its grant, requesting session
  and manager. Its source selector names the session and excludes `hold=true`, so
  a replacement agent pod inherits the grant while a rescue pod does not. Egress
  grants make no ServiceAccount, token or pod credential file.
- **Scope.** FQDNs, CIDRs and in-cluster endpoints are separate egress rules, each
  with the complete requested port list; Cilium forbids combining `toFQDNs` with
  other L3 selectors in one rule. Exact DNS names use `matchName`, leading `*.`
  names use `matchPattern`, and endpoint labels are prefixed with `k8s:` and bounded
  by an explicit namespace label. Ports are strings and an omitted protocol is TCP.
  The platform tier already supplies DNS inspection. The broker repeats the
  schema's checks for destination names, CIDRs, namespaces, label keys and ports.
- **Ownership.** A same-named policy is accepted only when its namespace, labels,
  source selector, destinations and ports match the grant. A foreign collision is
  left alone and the grant fails. Both deletion paths verify the identity labels
  and source selector, then delete with a UID precondition; a replacement must
  pass a fresh ownership check. Partial creation remains subject to cleanup. A
  policy whose finalizer delays deletion keeps the broker's grant active until
  revocation completes.
- **The broker.** Expiry, release, session deletion and grant deletion revoke its
  policy before the grant ends. A restart finds and preserves an unchanged policy.
  Credential grants remain refused until step 8.
- **The operator.** A separate `egress-grant-expiry` controller watches AccessGrants,
  reads the grant and its same-named policy directly from the API server, and
  deletes an owned policy at `expiresAt` even when the broker is unavailable.
  Its namespaced CNP permissions are `get` and `delete` only: no list, watch or
  policy writes, and no CNP informer. It writes no grant status or finalizer,
  preserving the broker's approval and 90-day audit record. A restart rebuilds
  timers from the grant informer. An expired Active record is checked again each
  minute, including when its policy is absent, to catch a broker create crossing
  the expiry boundary. The controller never writes or restarts a session pod.
- **Tests.** Unit cases exercise mixed destinations, namespace/source bounds,
  default TCP, ownership and UID races with fake clocks. Envtest uses a focused
  projection of the live Cilium CRD schema, and proves broker lifecycle and
  restart, finalizer-delayed cleanup, and expiry under the operator's precise
  get/delete-only RBAC with the broker stopped. H2's runtime smoke passed on
  2026-10-07: egress opened only while active, release blocked it, and a real
  ten-minute grant expired with zero broker pods. The operator was restarted
  after approval and deleted `grant-1007-232214-4f02`'s policy at
  23:32:14.018Z; HTTP was blocked and the audit phase stayed Active. Restoring
  the broker ended it Expired. Session/v1 UIDs and restart counts were preserved;
  the dedicated session and fixtures were removed (haynes-ops #3542–#3544).

**D-69 (2026-10-08, plan 07 step 8). Keeper-owned Proxmox minting over SSH.**

This implements Q-15 A. The Proxmox backend is disabled by default until owner
CA/node trust, standing policies and the real acceptance pass. It does not enable
human approval or general hw-ssh grants. [R-04](../research/R-04-v1-capability-parity.md)
records the remaining cutover blockers.

- The broker creates a `CredentialJob` in `dev-env-system` with immutable
  AccessGrant/session namespace, name and UID, credential kind and fixed expiry.
  Release is one-way. The broker alone decides and writes AccessGrant status.
  The keeper writes job execution/cleanup receipts, never approval or grant status.
  RBAC and admission enforce this division; a receipt contains no token.
  The broker pins the created job UID on the grant before execution. Request
  deduplication and pending quota use the authenticated session UID, so replacing
  a session under the same name cannot inherit its grant. Newly UID-bound kube
  and egress requests follow the same identity fence; historical unbound
  non-credential grants retain their compatibility path.
- A leader-only keeper worker uses native Go SSH with explicitly pinned hosts.
  It signs an ephemeral key from its own mounted Ed25519 CA for the existing
  Unix user `dev-env`, with principal `dev-env-keeper-proxmox-minter`, a critical
  fixed command and no PTY/forwarding. The node must map that principal to the
  account. This restriction applies only to keeper minting. The command uses
  `sudo -n pvesh create /access/users/dev-env@pve/token/<grant> --expire <end>
  --privsep 0`; deletion checks the matching ownership identity.
- A private named Secret, `dev-env-keeper-credential-journal`, stores intent
  before possible SSH dispatch and returned material before installation. Only
  keeper gets/patches that name. The bounded journal holds at most 128 entries
  and 512 KiB serialized data; capacity causes backpressure before minting.
  No token is written to events, job/grant status, annotations or logs.
  Before dispatch, a public receipt records the provider token identity without
  its value. If the private journal disappears while that receipt or dispatch
  marker survives, the worker reconstructs uncertain cleanup and never remints.
- A persisted token is reinstalled after keeper restart or replacement session
  pod, without reminting. If dispatch may have occurred and its returned value
  was lost, the job fails closed. Cleanup retries deleting the possibly minted
  token until removal is confirmed; it never remints under that token name. A delayed first command might still complete.
  A new grant has a new UID/token name. Uncertain intent survives through the
  provider expiry and confirmed cleanup; a local error cannot claim revocation.
- Private typed agentd files carry grant and pod UIDs and fixed expiry. Install
  sends material on stdin to a freshly validated session pod; cleanup is fenced
  against replacements. Kube contexts and typed credentials coexist. The `pve`
  helper selects an unexpired grant per call through a child process with its
  validated operator environment; it never prints the token. `--ro` retains
  baseline reader access, and existing flags/generic CRUD remain available.
  A private ownership record is committed before the first temporary token file,
  so recovery can remove an interrupted first installation without deleting a
  different grant's material. A pending credential is never selectable.
- Release, session end/deletion and expiry persist cleanup intent before provider
  deletion. Broker waits for the keeper's cleanup receipt before claiming early
  revocation. Provider expiry independently bounds API authentication during an
  outage. Leadership loss cancels work; revalidate leadership and live immutable
  identities before remote writes and installation. No session is restarted.
  Before deleting a keeper-confirmed revoked job, the broker persists its job UID,
  grant UID and revocation time on the grant. That receipt makes finalizer retries
  safe after job deletion. An unexplained missing pinned job cannot claim early
  revocation, and the receipt never authorizes another mint.
  The native SSH create path repeats live job, grant, session, pod and expiry
  checks after channel setup, immediately before dispatch, then refreshes the
  Lease check. Cleanup can still run after release or session disappearance.

Owner provisioning names (corrected by D-72): vault `HaynesKube`, existing
1Password item `dev-env`, fields
`SSH_CA_PRIVATE_KEY_B64` and `SSH_CA_PUBLIC_KEY`; projected Secret
`dev-env-system/dev-env-keeper-ssh-ca`, keys `private-key` and `public-key`, mounted
at `/etc/dev-env-keeper/ssh-ca`. The owner generates and stores the fresh CA.
Never reuse v1's hardware private key or move its long-lived operator token.
Pinned SSH target/trust files are explicit configuration, with no public default
addresses. Missing/changed trust fails closed. These names are the design record,
not a claim that owner provisioning or node trust is complete.

Acceptance covers crashes at every persistence boundary, ambiguous results,
provider ownership collisions, lease loss, released/expired/replaced identities,
installation retries, typed-store coexistence and secret canaries. Use fake clocks
and local fake providers at the shared-node CPU limits. GitOps applies CRD and
exact RBAC/admission copies before image pins; agent changes require a signed
release. The declared real test follows owner trust, with fixture cleanup and
unchanged v1/session pod UIDs and restart counts.

**D-70 (2026-10-08, coordinator correction). Parity measures effective access,
including Headlamp.**

Tom challenged the premise: "Today agents just jump into my headlamp pod and do
whatever they want, you can look and see for yourself, so what exactly is parity
here and what is enhancements?" The read-only check found `headlamp-admin` binding
ServiceAccount `frontend/headlamp` to `cluster-admin`; the running Headlamp pod
uses that identity and its GitOps init builds a kubeconfig from its projected
credential. DESIGN-001 already recorded this route and a drain performed through
it. No credential values were read or privileged operation performed by the
follow-up check.

Parity means retaining the tasks agents can already accomplish through accepted
OPERATOR, pod-exec, Headlamp ServiceAccount-workload and self-merged GitOps paths,
under the existing owner directives and disruptive-work rules. It is not limited
to permissions on the agents' direct ServiceAccount. Secret reads, node drains,
snapshots, workload creation and RBAC changes already fall within Headlamp's
cluster-admin scope. Calling them new effective Kubernetes powers was incorrect.

Technical reach does not remove the existing owner gate. Headlamp work retains
Tom's live directive for the requested task or access scope. An equivalent direct
route must preserve that requirement; standing GrantPolicies cover the already
preapproved direct OPERATOR and accepted credential scopes, not blanket Headlamp
admin access. A task already authorized by Tom's live directive does not need a
second request. This is a coordinator's factual correction, not a new owner
ruling or permission expansion.

Distributed sessions, direct access without the Headlamp detour, temporary
credentials, expiry and per-session attribution are operational or security
enhancements to the mechanism. A phone approval workflow is another proposed
mechanism. None establishes a hard boundary against administrators of the
infrastructure hosting its authority. No concrete additional Kubernetes power
has been identified by the earlier five-category list.

This corrects the baseline rather than authorizing a blanket direct cluster-admin
grant. Preserve an equivalent accepted route before removing Headlamp access;
restricted break-glass alone is not full parity. Do not add a new approval gate
to an existing capability or remove existing owner requirements. The coordinator
withdraws Q-18's earlier prompt until a concrete new capability or workflow is
specified; Tom has selected no approval route. Q-16 still governs any future
approval implementation. Keeper provisioning and the parity checklist continue.

**D-71 (2026-10-09 UTC, Tom). Retire Headlamp after guarded parity.**

Tom clarified: "They may be needed changes though and headlamp should go away once
parity with guardrails is reached". The target is to replace the Headlamp detour
with guarded access that supports every accepted v1 task, including its existing
owner-directed work. Retain Headlamp only as a migration fallback until that
replacement passes parity acceptance and callers have a migration path, then
retire it through GitOps. Do not remove it now or treat the fallback as the final
architecture.

Guardrails may be necessary changes to how existing powers are exercised: precise
scope, temporary credentials, expiry, attribution and an approval mechanism where
the owner directive is required. Classifying those powers as parity does not
waive controls or select an implementation. Functional task parity and the
replacement's guardrail tests must both pass. Preserve existing owner rules;
no blanket standing admin grant or Q-18 implementation is selected by this target.
The old Q-18 premise remains withdrawn, while R-03's candidate approval mechanisms
remain relevant to a concrete guarded replacement workflow.

**D-72 (2026-10-08 America/New_York, storage correction prompted by Tom). Reuse
the existing 1Password item.**

Tom asked why the CA needed a new item when `dev-env` already exists, and asked
for explicit copy-paste instructions. The earlier `dev-env-ssh-ca` item name was
a documentation choice, not a keeper requirement. Use the existing
`HaynesKube/dev-env` item. This supersedes Q-19's originally proposed item name;
its fresh CA requirement and field names remain.

Source verification at haynes-ops `04c611e7ccf6d057f5b6b466dc4d52f5bb5672c8`
confirmed that v1 and current v2 ExternalSecrets select individual item
properties. No current mapping selects either CA field. Adding these fields
therefore does not add them to the current v1 or session Secrets. Provision a
separate keeper-only ExternalSecret with `remoteRef.key: dev-env`: decode
`SSH_CA_PRIVATE_KEY_B64` once with `decodingStrategy: Base64` into `private-key`,
and map `SSH_CA_PUBLIC_KEY` unchanged into `public-key`. Use the planned
destination `dev-env-system/dev-env-keeper-ssh-ca` and planned read-only keeper
mount at `/etc/dev-env-keeper/ssh-ca`. The CA projection is not deployed yet and
minting remains disabled.
Do not add the fields to v1's consumed Secrets or session profiles.

Owner instructions: open a terminal on a trusted Mac or Linux computer and paste
the whole block below from any working directory. It creates the private folder
`dev-env-keeper-ca` under the owner's home and prints its location; all generated
files stay there until the owner has saved them. If that folder already exists,
the block stops before key generation. The keeper loads the key unattended, so
the private key has an empty passphrase.

```bash
(
  set -eu
  set -o pipefail
  umask 077
  ca_dir="$HOME/dev-env-keeper-ca"
  mkdir -m 700 "$ca_dir"
  ssh-keygen -q -t ed25519 -N '' -C dev-env-keeper-ssh-ca \
    -f "$ca_dir/ssh_ca"
  base64 < "$ca_dir/ssh_ca" | tr -d '\r\n' \
    > "$ca_dir/private-key.b64"
  printf 'Files saved in: %s\n' "$ca_dir"
)
```

Open the files locally and add these exact fields to the existing item:

| Field | Contents |
|---|---|
| `SSH_CA_PRIVATE_KEY_B64` | Entire `private-key.b64` file; concealed field |
| `SSH_CA_PUBLIC_KEY` | Entire `ssh_ca.pub` public-key line |

After verifying both fields saved, paste this second block to remove the two
local private-key files. It keeps `ssh_ca.pub` for the subsequent node-trust step:

```bash
rm -- "$HOME/dev-env-keeper-ca/ssh_ca" \
  "$HOME/dev-env-keeper-ca/private-key.b64"
```

Send only saved confirmation in chat, never key contents. The existing Proxmox `dev-env`
accounts and sudo access are reused; accepting the fresh CA with the required
principal/command restrictions and keeper host-key trust remains a subsequent
provisioning step. **Owner update, 2026-10-08 America/New_York:** Tom confirmed both
CA fields saved in the existing item. Q-19's generation/storage step is complete
by owner confirmation; the coordinator received/read no key values. CA format
and delivery validation, node trust and real acceptance remain pending, and
minting remains disabled.

**Keeper CA delivery update, 2026-10-09 America/New_York.** Haynes-ops
[#3642](https://github.com/thaynes43/haynes-ops/pull/3642), `4bccaa899`, projected
the saved fields into the separate keeper-only Secret and read-only mount.
ESO is Ready/SecretSynced; the replacement keeper is Ready on its unchanged
image with minting off. V1 and all other protected runtime identities were
preserved. No key values were accessed. Key-pair parsing, owner node trust and
the remaining private configuration/provider acceptance still precede enabling.
[Owner trust instructions](../../../../docs/keeper-node-trust.md) are prepared
and have not been executed. This completes projection, not P-18 closure.

**D-76 (2026-10-09 America/New_York, Q-22). Node CA trust delegated to Codex.**
Tom answered the structured prompt: "Delegate the trust installation to Codex".
Use a reviewed public-key-only delivery path, the existing `dev-env` accounts
and guarded append/rollback; preserve current keys, ownership and modes, and
verify v1 read-only access on each node. Private CA material stays keeper-only.
This authorizes the trust installation and its temporary delivery/cleanup,
not sudo/sshd changes, node restarts, actual token minting or activation flags.
No additional owner approval is required for that reviewed scope. Installation
and certificate/provider acceptance remain distinct evidence.

**Delivery update, 2026-10-09 America/New_York:** haynes-ops #3647 (`9dabb4d5`)
installed the saved public CA on all five PVE nodes at `17:08:59–17:09:07 UTC`.
Each guarded append preserved the exact original key bytes and passed existing
v1 SSH/read-only PVE access afterward. #3651 (`b8f83ff9`) removed the temporary
public delivery app; Job/pods, child Kustomization and ExternalSecret are gone,
and fresh metadata corroborates public-target cleanup. Backups/receipts remain
on nodes; protected pod identities/images/restarts and disabled minting flags
were preserved. Private CA stayed keeper-only. Pair validation, certificate
authentication, private targets/pinned host keys/egress/policies and actual
mint/install/expiry/recovery/revocation acceptance remain pending. This does
not close P-14/P-15/P-18 or the general hardware certificate contract.

**Local CA validation:** `dev-env-keeper validate-ssh-ca` exits before the normal
keeper's Kubernetes, journal, leadership or network initialization. It reads one
projected CA generation through the same bounded parser as SSH issuance, checks
an unencrypted Ed25519 private key and one matching plain public key, and emits
only versioned validation booleans and predefined failure codes. It enables no
grant and performs no certificate/provider operation. Execute it only inside
the keeper after the signed image is deployed; private CA material stays there.
Source checks use synthetic keys. Live pair validation passed after source #133
(`3b0d043`) and keeper-only haynes-ops #3669 (`ab023471`): one offline invocation
returned exit 0/all validation booleans true. The other six protected pod
identities/images/restarts were preserved and activity ended. Real certificate
and provider acceptance remain separate gates; minting stays off.

**D-26. Approvals: a Pushover link to an approval page behind Authentik.**

**Superseded by Q-16, 2026-10-08.** The following is historical design, not a
build instruction. Approvals must happen inside the Claude Code app and preserve
v1 parity. The docs-only spike is [R-03](../research/R-03-claude-code-approvals.md);
Q-18's earlier premise is withdrawn under D-70; no route is selected and no human
approval path is enabled.

| Channel | Verdict |
|---|---|
| Remote Control `AskUserQuestion` | Not the approval. Tom's answer passes through the agent, so the operator cannot tell it from the agent's own claim, and headless tasks have no such channel. A coordinator still shows the approval link to Tom bare, the way it relays the login URL. |
| Home Assistant actionable notification | No. The tap comes back as an HA event, and agents hold the Home Assistant MCP server, which can fire events, so an agent could forge an approval. It would also make HA part of the security boundary. |
| **A small web page served by the broker behind Authentik, its link sent by Pushover** | **Chosen.** Tom's identity comes from Authentik (his passkey), which no agent holds. Pushover is already his paging channel. The page shows the full scope and works the same for task, local and remote sessions. |

The page, now the console's approvals page (3.8), lists each pending request with
requester, repo, parent, scope, TTL and reason, and offers Approve, Approve for less time, and Deny. It is served on its own
port that only traefik can reach, on an external host behind Authentik like Tom's
other apps. A break-glass approval needs an Authentik login from the last 5 minutes.
The page can show a request as a GrantPolicy snippet, so an approval Tom keeps
giving becomes a standing policy through a haynes-ops PR.

**D-88 (2026-10-27 America/New_York, Tom 23:27:01Z; "D-88 (attestation)", see the numbering notes in D-89). Agent attestation for grants that a
policy names.** Tom: "No just accept what the agent says add guidance for the agent to
seek coordinator or user approval first." This is a deliberate trust model for a home
lab, not verified human identity, and it changes neither Q-16 nor the R-03 finding that no
provider receipt of human origin exists. A GrantPolicy with `spec.attested` approves a
request only when the requesting session also records, through the default-off
`POST /v1/grants/{name}/attestation` (`agent-run grant attest`), a claim that it obtained
the user's or a coordinator's approval for exactly that grant. The attestor is taken from
the token (session, session UID, pod UID), never from the body. The statement binds the
grant UID, the scope digest (type, credential, role, namespaces, egress destinations and
ports, TTL, session) and one use per grant, and lives in one grant annotation that only
the operator writes. The broker (`--enable-attested-grants`, default off) approves with
`approvedBy policy/<name>` and a message that says "agent attestation, not verified human
identity", so credential execution, the keeper, TTL, expiry and revoke are unchanged;
`ensureCredentialJob` re-checks the statement. The pod UID is checked at approval only,
so a pod roll still reinstalls. A coordinator reference is checked for syntax and is an
unverified claim. Fail closed on a rollback: an attested policy names its requesters only
under `spec.attested` and leaves `profiles`, `repos` and `agents` empty, which a broker
that predates this reads as "names no requester" (`Matches`), so it approves nothing.
Order for an agent: `grant request ... --no-wait` (or MCP `request_access`, which returns at once, because the plain command waits up to 30 minutes on the session's own pending grant), then `grant attest`, then follow it with `grant show`. Guidance (help and the MCP tool text): ask the coordinator first, the user where the
coordinator cannot approve, attest only what was approved, and never use an attestation
in place of a confirmation the coordinator must itself obtain. Known gap, unchanged and
left for a follow-up: kube and egress execution never read `approvedBy`, so the decision
point for them is `pending()` only.

*Amendment 2026-10-31 (Tom, relayed by lead dev-env-1029-132039 in the OP233
work order: "I or an agent can approve with a message to the agent requesting
the grant"; [ADR-013](../adrs/013-attested-maintenance-approval.md)).* D-88 now
also reaches maintenance grants (ADR-012), which it did not before: the broker
handled them before reading any policy, and the schema refused every
maintenance policy. An attested GrantPolicy may carry a `spec.maintenance`
scope that matches the envelope exactly (node, node UID, resource, runtime
profile and image equal; capabilities a subset; CPU and memory at or below the
caps; workers, devices and read-only mounts only when the policy names each
one exactly; `maxTTL` at most 1 hour). No standing policy approves
maintenance. The human decision route runs first and is unchanged. It wins
only while the grant is Pending; after a policy approval, revocation is by
release, policy removal or a flag. The route needs a top-level requesting
session (no parent session), never approves an extension, and approves one
lease per node UID and resource at a time. `activeMaintenance` re-checks the
policy by name, and the statement, on every pass; recording the policy's UID is
a follow-up. The scope digest above now
also covers the whole maintenance envelope, with its sets sorted; the digests of
kube, egress and credential grants are unchanged. Code defaults: the broker
needs `--enable-maintenance-grants`, `--enable-attested-grants` and the new
`--enable-attested-maintenance`, and all three are false in code. Live on
2026-10-31, the first two broker flags and the operator's
`--enable-grant-attestation` and `--enable-maintenance-api` are already true.
What remains is the CRD copy, a release and pin, the new flag, and one attested
maintenance GrantPolicy that Tom approves. ADR-012's executor-shape admission is
not installed (ADR-013, "Live state"). This is path (a), the requester's
self-attestation. Path (b), authenticated delegate approval, is a planned
follow-up.

*Amendment 2026-10-31 (DESIGN-042 S2, source only, default off).* Authenticated delegate decisions are implemented for kube, egress and maintenance grants, including fresh maintenance extension grants. [ADR-015](../adrs/015-authenticated-delegate-grant-decisions.md) records the contract and amends the earlier human-route requirement for extensions. Runtime activation remains held.

- The operator and broker take the same `--grant-delegates` list, default empty. Human, client, shared session, workbench and portal identities are refused as delegates. A configured coordinator host reaches only its own direct child sessions. A named coordinator session reaches only strict descendants. Self, ancestor, sibling, cousin and unrelated requests are refused. A top-level session uses attestation after Tom's message to that requester.
- Named coordinator sessions use S4's actual caller classification and exported `Policy.NamedCoordinatorSessionEligible` rule. The live pod must still be Running, controlled by that session, on its admitted account, and its account must have one holder. Suspension, drain, replacement, reaping or archival refuses a decision; ordinary session routes retain their prior classification behavior.
- `POST /v1/grants/{name}/decision` binds UID, `ScopeDigest`, approve or deny, an optional shorter TTL, required message ref and optional reason. The optimistic-lock-protected annotation slot is set once across replicas for a valid decision. Before writing either approve or deny, the API requires delegated coverage from an uncached policy list in `--policy-namespace`; no coverage returns 403 with no write, and read errors fail closed (OP335, [ADR-016](../adrs/016-delegate-decision-slot-recovery.md)). It records `delegate/<namespace>/<account>`, pod name/UID, host binding where applicable and controlling session UID. A delegate authenticates its own actor; any relayed claim of Tom's consent remains an agent assertion. This is not a human decision.
- **202 means recorded, not Active.** The response is the Pending Grant view. A structured `404 not_found` means the grant is missing; an unregistered route's untyped 404 means the feature is unavailable. With no delegates the route is absent, the non-maintenance grant view is unchanged, and the human route writes its prior annotation shape.
- A decision dated ahead of the broker clock waits until it falls within the allowed clock skew, retaining the record and respecting the grant's existing Pending deadline.
- The broker requires a matching `spec.delegated` policy for approvals and denials, selected with an uncached `APIReader.List` and rechecked by the existing live named-policy read. A cache miss cannot clear a decision; a live policy-list error returns for retry without applying or clearing it. At every apply retry it rereads the annotation, grant binding, delegate pod/session, sole holder, requester separation/ancestry and policy. It repeats the live checks before materialization and while active (at most one minute for kube/egress, the maintenance loop for executors). Removing a delegate or policy, or losing identity or tree reach, ends the grant through its existing revoke/stop-proof cleanup tail. Delegate identity and policy read errors outside the explicit permanent refusals retry.
- Maintenance still requires the exact policy envelope, live participants and one lease per target. An extension is a fresh grant with a fresh decision and bounded executor; the previous executor is never prolonged. Self-attested extensions remain refused. Two approved Pending grants for one target can mutually wait until timeout under the conservative reservation rule; no progress guarantee is claimed.
- The API refuses credentials, break-glass, Secret-read and storage roles pending S7, as well as maintenance envelope participants deciding that envelope. The human maintenance route is an alternative before the shared set-once slot is filled. A permanently refused Pending delegate record is removed only after a live comparison of the exact annotation, grant UID and Pending state, with a resourceVersion CAS; human records and concurrent replacements are preserved (OP335, ADR-016). Busy targets and transient read failures retain the record. Pending maintenance identity checks classify only invalid envelopes, identity/ownership or eligibility mismatches, and definitive NotFound reads as permanent; other session, pod and node read errors return for retry, keep the annotation and emit no refusal event. Active maintenance participant/target failures keep their existing stop-proof behavior. Kube and egress keep their separate approval-page path. Reserved decision authority does not imply a human-only execution actor. ADR-016 is accepted for source preparation only by the OP335 lead ruling under the coordinator's direction; activation remains held.
- GrantPolicies may carry attested, delegated or both requester blocks, with empty top-level requesters. Older brokers ignore delegated; older CRDs refuse delegated-only policies, so remove those policies before rollback.
- **Held activation prerequisites:** matching operator/broker flags and policies, P3's protected annotation guard on kube/egress including guarded broker removal of refused Pending delegate records, proposed operator GrantPolicy `get,list` in the policy namespace, and named-pod broker GET access in every configured host namespace. P6's coordinator profile/SA remains held. Trusted roots (human, configured clients and depth-0 workbench sessions) may launch and exec into delegates; compromise of a trusted root compromises its delegate. This trust assumption does not grant fleet-wide reach.
- The combined source test launches a lead from a workbench session, resolves its pod token through S4, launches its child, requests/decides the child's grant over HTTP, observes Pending at 202 and Active after broker reconciliation, then checks scope refusal and revocation. Authentication, pod construction and storage are fixtures; installed/usable acceptance remains a separately authorized step.

**D-89 (Accepted 2026-10-28 America/New_York, Tom 01:37:41Z). hw-ssh credential grants lease
the existing static shared key, not an SSH certificate.** (Numbering notes. Both numbers of the two entries are reused. "D-88" was first used on
2026-10-12 for "closed-set reason codes for private catalog bootstrap": README row 67 and the
link in the paragraph below the decision-log table ("D-88 links its DESIGN-006 section in row
67"), and `.agents/HANDOFF.md` (about line 1298, PR #239). The grant-attestation entry above is the one that reused "D-88" (2026-10-27),
so it is "D-88 (attestation)". "D-89" was first used for Q-35, "preserve v1 during archive
migration", recorded 2026-10-13; the hw-ssh entry reused it later. The Q-35 citers are: README
row 70 and the link in the paragraph below the decision-log table ("Q-35/D-89 links ADR-007");
ADR-007 (header); backlog 11 (about line 308); design
024 (about line 296); design 025 (lines 2194 and 2231, where "D-89's trusted-v1 boundary" means
Q-35, NOT hw-ssh); `.agents/HANDOFF.md` (the Q-35 row, about line 3296); and
`.agents/CLAUDE-RESUME-2026-10-13.md` (about line 160). This entry is "D-89 (hw-ssh)". Both
newer entries have the later claim to a new number; renumbering them is a FOLLOW-UP, not done
here. It touches these two entries, their index rows, plan 07, the quickstart, CLAUDE.md, the
CHANGELOG mention, and the "D-88" and "D-89" comments in the code and CRD descriptions that cite
them (`api/v1alpha1`, `internal/keeper`, `internal/broker`, `internal/grantattest`,
`internal/agentrun`, `internal/apiserver`, `cmd/`, `images/agent/tools`, `config/crd`). The saga
README decision log records both under rows 89 and 90.)

Ruling. Tom was asked, as relayed, at 2026-10-28T01:27:48Z
(Sentinel_7cdc8415acf48191808faa381f648607): "SSH delivery passed independent review and all
tests. To enable it after the signed release, approve this production scope: The keeper may read
only the existing hardware SSH Secret. Full-profile haynes-ops sessions may request that
credential for up to one hour using the agent-reported approval model you requested. First
pilot: your UPS session to HaynesIntelligence on SSH port 22, without restarting the session.
This enables future requests from that haynes-ops session class, not just this one session. The
shared key has root-level access to multiple machines; removing its temporary lease does not
revoke a copy taken from it. Approve enabling that scope?" His answer, at 2026-10-28T01:37:41Z
(Sentinel_fd1573472fec819197c80e8b20ab7143): "Approved." This departs from his Q-07 answer
(credential grants with a CA certificate for hw-ssh): the lease is accepted for hw-ssh now, and
the CA certificate path stays the stronger follow-up. The two policies below are therefore
STANDING: they are removed only by Tom's decision, not after the pilot, and eligibility is still
the whole class, not one session. The ruling does not cover the Proxmox attested policies or
Plex exec (the scope recorded in OpenProject #219, entry 1990).

Installed. dev-env v2.52.0, operator image
`sha-fd89b72@sha256:053d1905ecc6fb18c9a00189c50f1961949389264eaddd29b4e20c743eb8f5b3`;
haynes-ops #4363 (CRDs), #4364 (pins), #4366 (RBAC and flags), #4379 (policies). Pilot PASSED on
2026-10-28: the grants `grant-1028-021357-eb4a` (egress) and `grant-1028-021357-3f93` (hw-ssh)
were requested at 02:13:57Z, attested (HTTP 201) and Active at 02:14:12Z by the two attested
policies (expiry 03:14:12Z); the lease was installed in the session's pod at 02:14:22Z with
modes 0700/0600; `hw-ssh haynesintelligence 'hostname; id'` printed HaynesIntelligence and
`uid=1000(dev-env)`, rc 0; the session released both grants at 02:14:32 to 02:14:38Z; the
`CredentialJob` went to Revoked with no failure code and its finalizer lifted, no
CiliumNetworkPolicy remained, the lease directory was empty, and the helper then printed "no key
at".

Pilot findings (guidance). (a) The lease appears up to about 15 s AFTER the grant shows
Active (the keeper polls every 15 s; 10 s was observed in the pilot): wait for the key file, not only the
phase (`ls "$XDG_RUNTIME_DIR/dev-env-hwssh/<grant>/key"`, or retry `hw-ssh` until it stops
printing "no key at"). (b) A 2.45 session has no `grant attest`; it uses the supported route
directly with its own projected token. Write the `curl -K <(printf 'header = "Authorization:
Bearer %s"\n' "$(cat "$AGENTD_API_TOKEN_FILE")")` argument inline in each call: a process
substitution stored in a bash array is closed before curl runs.

The original proposal follows. Q-07 and plan 07 described hw-ssh as a short-lived certificate from
the keeper's CA. That is not built and the hosts trust no CA. This decision delivers the
EXISTING static ed25519 key (Secret `dev-agents/dev-env-hw-ssh-secret`, field
`HW_SSH_PRIVATE_KEY_B64`) as a leased projection into the requesting pod, on the existing
credential grant path (request, standing or attested approval, `CredentialJob`, keeper,
cleanup). A CA certificate path is the stronger follow-up; it needs host changes (trust the CA,
principals, expiry) and is out of scope.

What a lease is not. Removing the projection at expiry, release or session end is neither
containment nor revocation. Anything in the pod can copy the key while it is installed. The key
has no cryptographic expiry and stays valid on every host. Real revocation means rotating the
key on every host, out of band. The authority is the one shared key's: user `dev-env` on all
five PVE hosts (sudo allowlist; `qm` is root-equivalent), root on HaynesTower and PiKVM, and
the other documented hardware. Network limits do not reduce it. `agent-run` prints this for
every hw-ssh grant and the MCP text carries it; the wire view is unchanged.

What "Revoked" means for hw-ssh. The `CredentialJob` phase `Revoked`, `status.revokedAt` and the
broker's cleanup-receipt annotation that copies them mean ONLY that the lease was removed from
the pod, or the pod is gone. They never mean the key was revoked. That is true because the
keeper keeps the job `CleanupPending`, with its cleanup finalizer, and retries the removal with
backoff, and writes `Revoked` or lifts the finalizer only after a removal succeeds or the pod
is gone or can hold no lease: not found, another session's, a hold pod, in a terminal phase,
or in phase Pending (a pod phase never moves back to Pending, and the install needs Running, so
it never ran). A pod that is Running is always targeted live, never by the UID in the last
receipt: after a lost receipt the lease may be in a replacement pod. A removal the script
refuses as incompatible (exit 2 or 3) counts as complete only for a pod this job never
installed into (`status.installedPodUID` differs), because the script's checks before any write,
the pod-UID environment variable and the argument shapes, are the same for install and
remove and a pod's environment cannot change: a removal refused that way means the install
would have been refused first and wrote nothing (a test runs the real script both ways).
An install refused as incompatible therefore ends the job once, with failure code
`IncompatiblePod`. An incompatible answer from a pod the job did install into is unexpected: it
is not counted as removed; the job stays `CleanupPending` with its finalizer, failure code
`RemovalRefused`, a log line, and the retry backoff.

Mechanism. The keeper reads the Secret at install time (a new `get` on that one resourceName
in `dev-agents`, approved by Tom and installed with haynes-ops #4366), checks it is a bounded, unencrypted OpenSSH
ed25519 key before any exec, and execs a fixed `sh` script into the pod. The key goes on stdin,
only metadata in argv. The lease is `$XDG_RUNTIME_DIR/dev-env-hwssh/<grant>/` (tmpfs): `key`
0600 and `manifest.json` 0600 (grant UID, pod UID, expiry, fingerprint; written last as the
commit marker), directory 0700; a symlinked root or directory is refused. Two fences guard the
exec: the keeper re-reads the pod from the API right before it and checks its UID, and the
script checks `$DEV_ENV_POD_UID`. The key is not in a `CredentialJob` status, an Event or a log
(a test scans for it). There is no provider side: nothing is minted or revoked at the hosts.

Crash recovery without a journal. An hw-ssh lease writes NO entry in the shared proxmox
credential journal: the journal's validator and its whole-journal load accept only proxmox, so
a rollback to a keeper that predates hw-ssh would fail to load the journal for every job if it
held one. The job's status and its cleanup finalizer carry recovery instead, with an
idempotent install and remove. A crash between the install and the status write leaves no
receipt; the next reconcile, on release, expiry or session end, still removes the lease from
the live pod whatever the recorded phase (a test does exactly this). If the job object is
force-removed with its finalizer stripped, nothing remains to retry the removal; the lease is
then bounded only by the pod's tmpfs (the pod's life), plus the new helper deleting an expired
lease when it next runs. A 2.45 pod that uses `HW_SSH_KEY` never checks expiry, so there the pod
is the only bound.

Flags and rollback. The broker and keeper each take `--enable-hw-ssh-grants` (default off); the
proxmox flags do not enable it and it does not enable proxmox. Rolling back: turn both
hw-ssh flags off and let the jobs drain (with the flag off the keeper removes existing leases
and ends the jobs; the broker creates no new hw-ssh jobs) before downgrading either image. A
keeper image that predates hw-ssh cannot process an hw-ssh `CredentialJob` (it would end it as
an invalid request without touching the pod), so a lease could be left installed until its
expiry check. The `CredentialJob` CRD accepts `hw-ssh`; its receipt names a lease
(`hw-ssh-lease-<grantUID>`). Attestation (D-88) works for it through a policy whose
`credential.names` is `[hw-ssh]`.

Why not agentd's credential store. `internal/agentd/credentials.go` accepts only proxmox, and a
2.45 agentd's `Use()` returns on the first entry it cannot read, so an hw-ssh entry in its
grants root would break `credential-use proxmox` in every older pod. The lease directory is
one agentd never reads, so the install works in an unchanged 2.45 session (agentd, Claude and
the pod untouched): there the existing 2.45 `hw-ssh` helper is given the leased key with
`HW_SSH_KEY=$XDG_RUNTIME_DIR/dev-env-hwssh/<grant>/key`. A test runs the unmodified 2.45.0
helper against a lease: it uses the override; after the lease is removed it finds no key and
does not call ssh (a session that already has `~/.ssh/dev-env-hw` keeps using that, as before).
The new helper finds a live lease itself, prefers it over `~/.ssh/dev-env-hw`, and deletes an
expired one.

Eligibility is by policy, not by session. While the policies exist, ANY `full`-profile session in
repo haynes-ops, and its haynes-ops children (children inherit the profile), can attest and
obtain the key; "the UPS session only" was procedural for the first pilot and was never
enforced. No session selector is added. The policies are standing and are removed only by Tom's
decision; deleting a policy stops new approvals but does not end Active grants (release those).

First pilot (as approved). The UPS session, to `haynesintelligence.haynesnetwork` TCP 22, for
one hour, with the existing `dev-env` login and sudo authority and the wider shared-key
authority above disclosed to Tom. Destination egress is a separate scoped policy and grant
(`egress-haynesintelligence-ssh-attested`: that host and port 22 only; any other host would need
its own approved policy). Old Failed or Released grants stay as they are. The credential policy
as deployed (haynes-ops #4379; the description is the live text word for word):

```yaml
apiVersion: dev-env.haynesops.com/v1alpha1
kind: GrantPolicy
metadata: {name: credential-hw-ssh-attested, namespace: dev-env-system}
spec:
  description: >-
    Standing scope Tom approved on 2026-10-28T01:37:41Z: every full-profile haynes-ops session and
    their haynes-ops children may request an agent-attested lease of the ONE shared hw-ssh key, up
    to 1h per grant. The key is user dev-env on the five PVE hosts (sudo allowlist; qm is
    root-equivalent), root on HaynesTower and PiKVM, and the other documented hardware. Anything
    in the pod can COPY the key while it is installed; removing it at expiry, release or session
    end is NOT revocation and not containment, and the key has no cryptographic expiry (revoking
    means rotating it on every host). Eligibility is that whole class, NOT one session. Approval
    is the requesting agent's own claim that the user or a coordinator approved (D-88), not
    verified human identity. Removal of this policy is Tom's decision only; deleting it stops new
    approvals but does not end Active grants (release those). Request with --type credential
    --credential hw-ssh --ttl 1h, then attest.
  attested: {profiles: [full], repos: [haynes-ops]}
  type: credential
  credential: {names: [hw-ssh]}
  maxTTL: 1h
```

Known gaps, unchanged: kube and egress execution still never read `approvedBy` (D-88).

**D-27. Original restricted break-glass replacement (historical).**

**Superseded by Q-16/D-70 wherever it reduces effective parity.** The proposed
role below omits powers Headlamp already supplies, and no approval adapter is
deployed. It cannot be called a complete replacement for the accepted Headlamp
route. The original proposal follows for context, not as a cutover requirement.

Agents have reached cluster-admin
by running a Job as `frontend/headlamp` or exec-ing into the headlamp pod, only on
Tom's live directive (2026-08-21, 2026-09-22). In v2 both paths are closed by the
guards (6.11), and the sanctioned path is `agent-run breakglass --reason "…" --ttl
30m`: a kube grant of `dev-env-grant-breakglass`, at most 1 hour, approved only by Tom
on the page, announced by Pushover at high priority, every action attributable to
`grant-<id>` in the audit log, and revoked at expiry.

Break-glass is deliberately not `cluster-admin`. A `cluster-admin` token in an agent
pod could read the keeper's refresh tokens and the GitHub App key, delete session
volumes without rescue, and mint tokens for other ServiceAccounts that outlive the
grant. The break-glass role has no Secrets, no `serviceaccounts/token`, no RBAC,
admission, CRD, Flux or ExternalSecret writes. The identity guard keeps it out of
the dev-env namespaces and the enforcing namespaces, away from privileged pods and
other ServiceAccounts, and from adding Secret references. When it expires, the keeper
forces a refresh of the Claude and Codex logins (each refresh issues a new refresh
token and retires the old one), and the broker sends Tom the list of objects the
grant created, read from the audit log.

**What break-glass can still do**, stated as the residual risk: for up to an hour it
can change or delete any household workload, volume or node setting outside the
dev-env and enforcing namespaces, and it can create workloads (as `default`
ServiceAccounts) that keep running after it expires. It can change the image or
command of a workload that already mounts a Secret, and so read that Secret through
the workload. It can edit another operator's resource that names a Secret to mount
(a CNPG `Cluster`'s `projectedVolumeTemplate`, a volsync repository Secret), so that
the operator mounts it, and then read it by exec. Building break-glass from an
allowlist of API groups would close that, but break-glass exists largely for those
operators' resources (CNPG re-clones, volsync unlocks, Rook), so the design keeps
discovery minus exclusions and names the risk. It can read a Secret mounted in a running pod by exec, as the baseline
can (v1's accepted exec trade-off, Tom 2026-08-06). That is what "do this for me" needs; the audit list
is how Tom sees what was left behind. Giving break-glass only to Tom's own workbench
or laptop was considered and rejected: the point is to let an agent do the work Tom
asks for without a headlamp detour.

**How this meets haynes-ops #3392.** That issue (open, Tom's decision for v1) found
the escalation class. v2 takes its option 1 as the baseline guard (D-19). The policy
is written once with the matched ServiceAccounts as a parameter, so if Tom picks
"mitigate" for v1, the same policy can also match `dev/dev-env` and
`upgrade-agent/dev-env-ops` before cutover. Once break-glass exists, closing the
headlamp path is safe only after equivalent accepted tasks pass R-04. The earlier
claim that restricted break-glass costs no capability is superseded by D-70.
Nothing in this correction changes haynes-ops today.

### 6.13 Local-model agents

Tom (2026-10-06): local models such as Qwen should work alongside Claude Code and
Codex, and heavily once more GPUs come online.

**D-33. Local-model agents run opencode in ordinary session pods.** `agent: opencode`
is a third agent kind beside `claude` and `codex`. It gets the same session pod,
lifecycle, egress tiers and broker. Its model is a pinned model from an LLM pool
(8.3), named by the pool's full model id, for example
`qwen3-coder-30b-a3b-instruct-q4_k_m` on pool `llm-coder`; never an alias.

| Harness | For | Against |
|---|---|---|
| **opencode** (chosen) | Talks to any OpenAI-compatible endpoint (llama-server, vLLM, Ollama), so one harness serves every local model and can be compared against vendor models. MCP client over stdio and HTTP. Headless `opencode run` and a TUI. Sessions are kept on disk and can be resumed, which drain-and-resume needs. A permission config that allows everything (D-23). A server mode for a later browser or phone path. | Tool-call quality depends on the model's chat template. A third CLI to pin and bump. |
| Qwen Code | Tuned for Qwen3-Coder's tool calls; `--yolo`; MCP. | One model family; follows Gemini CLI's release churn. |
| goose | MCP-native, Ollama provider, headless runs. | Its session and config model is further from the Claude and Codex shape agentd already handles. |

Spike S-11 confirms the pinned opencode does what the table says, against a Qwen
coder model on llama-server, before plan 09 builds on it.

agentd talks to each harness through an adapter with five verbs: start, resume,
status (busy, idle, waiting), deliver a message, and register MCP servers. Adding
goose or Qwen Code later is one adapter.

- **Profile:** opencode sessions start on profile `dev` (gh token and MCP tokens
  only). Smaller local models follow injected instructions more readily, and they
  have the same open web tier. Tom can pass `--profile full`.
- **Lease:** an opencode session holds an LLM lease for its whole run (8.3). When
  its pool's backend changes (a reclaim, a satellite going away), agentd's gateway
  sends the next request to the new backend. If no backend is available, agentd marks
  the session `waiting` and resumes it when one is.
- **Quota:** local models do not draw on the Max plan, so bulk work (mechanical
  refactors, triage, test writing) can move to them as GPUs arrive.

## 7. Scheduling and resources

### 7.1 Placement

**D-20 (revised 2026-10-06). Session pods run on worker nodes only; the scheduler
places them.**

- Required node affinity `topology.kubernetes.io/zone In [w]`. No control-plane node
  ever runs an agent session, so EMQX, traefik, the CNPG operator and etcd keep their
  CPU. talosw04 stays out through its `gpu-test` taint.
- Preferred anti-affinity (weight 30) against nodes labelled
  `feature.node.kubernetes.io/nvidia-gpu=true`. It keeps GPU hosts' CPU and memory for
  GPU work, and keeps sessions away from 3090 bus drops (the reason v1 moved off
  talosw01 on 2026-09-23). NFD sets the label, so a new GPU node needs no change.
  The first draft named talosw01 instead.
- Topology spread over `kubernetes.io/hostname`, `maxSkew: 2`, `ScheduleAnyway`.
- PriorityClass `dev-env-agent`, value -10, `preemptionPolicy: Never`. Agents never
  preempt anything, not even each other; household workloads preempt agents. A
  preempted session resumes from its volume.
- The operator, broker and keeper are tiny and may run anywhere; the operator's and
  broker's two replicas each spread across zones `m` and `w`.
- Tool pods have their own placement rules (8.1, 8.2).

### 7.2 Size classes

Size classes are presets for requests and limits (Q-04, Tom 2026-10-06).

| Class | For | Requests (CPU / memory) | Limits (CPU / memory) |
|---|---|---|---|
| S | coordinators, chat, ops triage | 100m / 1Gi | 2 / 4Gi |
| **M (default)** | a normal dev task | 250m / 2Gi | 4 / 8Gi |
| L | monorepo test suites and builds (haynesnetwork `pnpm test`, playwright) | 1 / 6Gi | 8 / 24Gi |

Why these numbers: a single Claude process is about 400 MiB; v1's whole-pod median
is 0.09 cores and its normal peaks are 1 to 6 cores across all sessions together; the
known memory-heavy job (haynesnetwork's parallel vitest with embedded Postgres)
broke an 8Gi limit that it shared with other sessions, so it gets L. Requests are
sized to typical use, so the scheduler's picture of each node is true; limits cap
bursts. **CPU limits are mandatory**: a Kyverno policy rejects a session
pod without a CPU limit, or with a limit above L (D-47 replaced the LimitRange this
paragraph first called for). `/tmp` is an emptyDir with an 8Gi `sizeLimit`.

Each pod exports its CPU limit as `DEV_ENV_CPU_LIMIT`, and the pod CLAUDE.md tells
agents to size test workers to it. A limit throttles a runaway; it does not stop
`vitest` from starting 20 workers on a 4-CPU pod and timing out its own tests.

**D-47 (2026-10-06, plan 01 step 8.6). The `dev-agents` ceiling is a Kyverno policy,
not a LimitRange.** 7.2 called for a LimitRange that sets M as the default and L as
the most one pod may ask for. haynes-ops #3470 did not ship it. A LimitRange
makes the API server fill in every limit a container leaves unset, before any
webhook runs: with only `max`, the default is the max; with a `default` of M, it is M.
Either way no pod would ever reach Kyverno without a CPU limit, so the "no CPU limit"
rule could never fire. A request left unset also defaults from the limit when
`defaultRequest` is absent, so a container with no request of its own, such as the
k8tz timezone init container, would reserve the default (M: 4 CPU and 8Gi), not
nothing. The ceiling lives in the ValidatingPolicy `dev-env-require-cpu-limit`. It is
scoped to the `dev-agents` namespace, acts on pod CREATE, and denies a pod when a container (init containers
are not checked, because the k8tz timezone init container has no limit) has no
`limits.cpu`, a CPU limit above 8, or a memory limit above 24Gi. A container with
no memory limit passes: the policy does not require one, and the operator sets every
class's memory limit from `dev-env-templates` anyway. The policy is `failurePolicy:
Ignore`, like the other policies in haynes-ops, so a Kyverno outage does not block
pod creation; the operator also refuses a template with no CPU limit. Nothing sets a
per-container default in `dev-agents`: the operator writes every request and limit
from the size class (D-44). Q-08's LimitRange (50m default CPU request in non-system
namespaces) is a different object and is unchanged.

### 7.3 Capacity: the scheduler, not a fleet cap

**Ruling (Q-04, Tom 2026-10-06):** "The pods should have requests and limits and
kubernetes should handle scheduling so the cluster can grow without us having to
tune how the dispatcher allocates resources." The first draft's cap (48 CPU of
limits and 20 pods in a ResourceQuota) is withdrawn.

**D-21. The Kubernetes scheduler decides where and when a session runs.**

- No ResourceQuota on CPU, memory or pod count in `dev-agents` or `dev-tools`, and
  no capacity logic in the operator. The operator never picks a node and never
  counts cores.
- A session that does not fit stays `Pending`. The scheduler's queue is the queue:
  it places the pod when room appears (a session ends, a node joins). `agent-run`
  returns at once with the scheduler's reason and the idle sessions that could be
  suspended to make room. A Pending session is visible, never silent.
- What protects household workloads, all of which grow with the cluster on their
  own: (1) a CPU limit on every agent pod; (2) under CPU contention the kernel shares
  CPU in proportion to requests, so a household pod gets at least what it requested;
  (3) under memory pressure the kubelet evicts pods using more than their request,
  lowest priority first, so agents go first; (4) PriorityClass -10 with
  `preemptionPolicy: Never`; (5) workers only for sessions.
- **The gap: BestEffort pods.** Mechanism (2) protects only pods that request CPU.
  A BestEffort pod (no CPU request) has CPU weight 1 and gets almost nothing on a
  saturated node. That, not a starved kubelet, is why probes failed on 2026-10-05.
  With no fleet cap, the CPU limits of the sessions on one worker can add up to more
  than its cores, so a busy fleet can saturate a worker the same way. Every household
  pod on the workers therefore needs a CPU request. Ruling (Q-08, Tom 2026-10-06): a
  Kyverno-generated LimitRange with a 50m default CPU request in every non-system
  namespace. It is a cluster-wide fix in haynes-ops, live since 2026-10-06
  (haynes-ops #3406; the BestEffort infrastructure pods had already got requests in
  haynes-ops #3387, #3388 and #3404). At 03:34Z that day no Running pod in the
  cluster was BestEffort. This design does not repeat it; cutover depends on it
  staying true.
- **No capacity backstop.** The five mechanisms above, with the BestEffort gap
  closed, are the backstop, and none of them has a number to retune when a node is
  added. Three guards stay because they
  are about runaway agents, not capacity, and do not depend on cluster size: at most
  4 child sessions per session, two levels deep (D-05); at most 4 tool sessions per
  session (8.1); and the standby's circuit breaker (4.3).
- **Plan quota.** The Max plan's 5-hour and weekly windows are an account limit, not
  a cluster one, and with no fleet cap the plan's own wall is the limit. agentd
  recognises the CLI's quota error (`out of usage credits`), marks the session
  `QuotaExhausted`, and `agent-run fleet` shows it. Local-model sessions (6.13) do
  not draw on the plan.
- **Priority against Tom's work** (V-14). One plan pool serves Tom and the summoned
  sessions, and curation alone drew 4.5 M output tokens in a month (R-01). So the
  quota is acted on for summoned work, by session priority, without capping Tom:
  - The keeper reads plan usage (the 5-hour and weekly windows) the way the CLI's
    `/usage` does, every 5 minutes, and `GET /v1/fleet` shows it. That call is
    undocumented; spike S-16 checks it. If it is not usable, the operator falls back
    to counting quota errors in the last hour.
    **S-16 result (2026-10-06): usable.** The call is `GET /api/oauth/usage` on
    `api.anthropic.com`, with the access token as `Bearer`. It returns `five_hour`
    and `seven_day`, each with `utilization` (a whole-number percent) and
    `resets_at`, plus per-model buckets and a `limits[]` list. The server computes it
    per request (no cache headers, and two reads 2 minutes apart differed), so a
    5-minute read is fresh. It is a plain GET, made without a refresh token, so the
    read has no side effects. The thresholds below compare against
    `five_hour.utilization` and `seven_day.utilization`. The error count stays as the
    fallback, because the call is undocumented and can change with any release.
    Key names are in backlog 00.
  - Priority is set per session kind in each `CallerPolicy`, so one caller's
    escalations and its upgrades differ. `urgent` sessions (every escalation, every
    remediation) always start. `normal` sessions (upgrades) start unless the 5-hour
    window is past 95 %. `bulk` sessions (curation) wait in their lane while the
    5-hour window is past 80 % or the weekly window past 90 %, and are refused with a
    reason after 12 hours. CRD validation requires `urgent` for the escalation and
    remediation lanes. The thresholds are policy data in git.
  - Tom's interactive sessions are never gated. This is not a fleet cap (Q-04): it
    orders the summoned callers by the plan's own signal and limits none of Tom's
    work.
  - On a quota wall a summoned session moves to its policy's fallback plan model,
    never to a metered key (V-05).

### 7.4 Image pull

The image is over 1 GB, and a cold pull took 6m15s. A DaemonSet on the worker nodes
keeps the current agent image pulled (a pause container that references it), so a
new session starts in seconds. It moves to the new digest when the template changes.

## 8. Tool pods, GPUs and local LLMs

Tom (2026-10-06): "We do need more advanced considerations for GPU usage when we add
in local LLMs. We may also want the ability to spin up specialized tools agents can
work in that may be on other pods (like needing a GPU) like image gen / speech to
text (whisper) for transcription / Blender / 3D Printer tools / minimax and other
video gen tools / audio gen tools (like we use for haynes-quest) / etc".

### 8.1 Tool pods

**Today.** Two tools run beside v1, each deployed by hand from haynes-ops in namespace
`dev`:

- `blender-authoring` (and `blender-authoring-2`, added because one Blender scene
  takes one author): Blender with its MCP adapter, MCP over streamable HTTP on
  `:8000/mcp`, a confined `GET /artifacts/<path>` route, a 10Gi CephFS workspace,
  requests 500m / 1Gi, limits 4 / 8Gi, CPU only.
- `audio-authoring`: Stable Audio Small-SFX on CPU, the same MCP and artifact
  pattern, a job queue (one running, four waiting), requests 1 / 4Gi, limits
  4 / 16Gi, a provisioning Job that fills a read-only model volume.

Both mount no ServiceAccount token, deny all egress, admit only the v1 pod on port
8000, use `Recreate` with one replica, and run all day whether used or not. Each new
tool needs its own hand-made app, and a second author needs a second app.

**D-28. Tools are `ToolPool`s; an agent's use of one is a `ToolSession`.** A
ToolPool is GitOps data: how to run one kind of tool. A ToolSession is one agent
session's claim on it. The operator starts tool pods for claims and stops them when
idle. Tool pods run in namespace `dev-tools`.

Why not reuse `AgentSession` with a tool profile: a tool pod has no agent CLI, no git
work to rescue, none of the agent's credentials, may serve several sessions at once,
and may hold a GPU or a vendor API key. Reusing AgentSession would bend its
lifecycle (rescue, Remote Control, resume) around things that do not apply. The two
share the operator's machinery (idle detection, revisions, drain on idle), and the
shapes follow agent-sandbox's `SandboxTemplate` and `SandboxClaim`, as AgentSession
follows `Sandbox`.

```yaml
apiVersion: dev-env.haynesops.com/v1alpha1
kind: ToolPool
metadata:
  name: blender
  namespace: dev-tools
spec:
  image: ghcr.io/thaynes43/blender-authoring:<tag>@sha256:…
  mode: dedicated                     # dedicated | shared | external
  mcp: { port: 8000, path: /mcp }
  resources:
    requests: { cpu: 500m, memory: 1Gi }
    limits: { cpu: "4", memory: 8Gi }
  gpu: { memoryGiB: 0 }               # > 0 claims VRAM (8.2)
  storage:
    workspace: { class: gasha01-rbd, size: 10Gi }
    models: { nfsPath: "", readOnly: true }   # gasha01 NFS path for model files
  egress: []                          # declared destinations; none by default
  secretRefs: []                      # Secrets in dev-tools, mounted into the tool only
  idle: { scaleToZeroAfter: 30m }
status:
  toolManifest: { tools: 4, hash: 9c1e… }    # cached tools/list (D-29)
  instances: 1
---
apiVersion: dev-env.haynesops.com/v1alpha1
kind: ToolSession
metadata:
  name: haynes-quest-1006-0912-blender
  namespace: dev-tools
spec:
  pool: blender
  holder: haynes-quest-1006-0912      # the AgentSession, from the caller's token
status:
  phase: Ready                        # Pending | Starting | Ready | Released
  endpoint: http://blender-7f2c.dev-tools.svc:8000/mcp
  nodeName: talosw02
  gpuMemoryGiB: 0
```

**Modes.**

- `dedicated`: one instance per ToolSession. For tools with one mutable state per
  user, such as a Blender scene.
- `shared`: one instance, scaled between 0 and 1, serves every claim; the tool queues
  work itself (audio, transcription, video).
- `external`: no pod. A claim opens egress to an existing service by grant, for a
  deliberate use of a household service (household ComfyUI, for example).

**Lifecycle.**

- **Start on demand.** A claim makes the operator create (dedicated) or scale up
  (shared) an instance. The claim is Ready when the tool's ready check passes.
- **Release.** `agent-run tools release`, the holder's suspend or reap, or the
  holder idle for the pool's idle window.
- **Scale to zero.** An instance with no claims that reports not busy for
  `scaleToZeroAfter` (default 30 minutes) is stopped. Its volume stays.
- **Revisions.** A pool spec change reaches an instance only when it is not busy,
  the same rule as sessions (Q-03).
- **Guard.** At most 4 tool sessions per agent session, so a confused agent cannot
  start a fleet of Blenders. It is a per-session rule, independent of cluster size.

**Tool contract** (every pool image): MCP over streamable HTTP; `GET /readyz`;
`GET /status` returning `busy` (running or queued jobs, or for Blender a scene with
unsaved changes); a confined `GET /artifacts/<path>`; a bounded `PUT /inputs/<path>`;
on SIGTERM, finish within the grace period or record the running job as
interrupted. blender-authoring and audio-authoring already meet most of it.

**Storage.** Each instance's workspace is a `gasha01-rbd` volume (D-22). A dedicated
instance's workspace follows its holder: kept while the holder session exists,
suspended included, and deleted when the holder is archived. A shared pool keeps one
workspace with a directory per holder and its own retention, as audio-authoring keeps
job history today. Model files are mounted read-only from gasha01 NFS, filled by a
provisioning Job, as audio-authoring does.

**Network.** Tool pods mount no ServiceAccount token and none of the agent's
credentials. A clusterwide policy keeps every tool pod default-deny (6.10); the
operator's namespaced policies only add these allows. Ingress: only from session
pods holding a claim (the operator labels the
holder's pod `dev-env.haynesops.com/tool.<pool>: bound`; a dedicated instance admits
only its holder's session label) and from the operator for health checks. Egress:
none, plus what the pool declares in git: the video pool reaches its vendor's API,
the printer pool reaches the printer's LAN address. A pool that calls a paid API
holds the key in a Secret in `dev-tools`; the agent never sees it.

**Placement.** Tool pods carry requests and limits and the scheduler places them
(D-21). CPU-only tool pods run on workers, like sessions. GPU tool pods go wherever
their VRAM claim fits the dynamic budget (8.2), control-plane GPU nodes included
within D-31's cap.

**D-29. Tools reach the agent through agentd's loopback gateway.**

- At boot, agentd registers one MCP server per pool in the session's `tools:` list
  (default from the profile; for example, haynes-quest sessions get `blender`,
  `audio` and `image`) at `http://127.0.0.1:7700/tools/<pool>/mcp`, for whichever CLI
  runs. The URL never changes, so nothing re-registers when a tool pod moves.
- The gateway answers `initialize` and `tools/list` from the pool's cached manifest
  (the operator records it in ToolPool status the first time an instance is Ready),
  so session start never waits for a cold tool.
- The first `tools/call` creates the ToolSession, waits for Ready while sending
  progress notifications, and then proxies. After 60 seconds it returns a tool error
  ("starting, retry in N s") rather than hang the agent's turn.
- `agent-run tools attach <pool>` adds a pool mid-session. If the CLI does not pick
  up a server added mid-session (spike S-10), the pool takes effect at the next
  `agent-run restart`, which resumes the conversation.
- **Artifacts.** `agent-run tools get <pool> <path> [dest]` and
  `agent-run tools put <pool> <src> <path>` move files through the same gateway.
  Small results, such as screenshots, still come back inline in MCP.
- **Access tools, 2026-10-17.** `request_access`, `grant_status` and
  `release_access` are `agent-run mcp`, one JSON-RPC message per line on stdin
  and stdout. agentd registers that command as the `dev-env` server for Claude
  and Codex when it renders the session, including when `mcp.json` is absent,
  unless git already named `dev-env`. The process answers `initialize` before
  it connects, and connects on the first `tools/call`. These three tools call
  `/v1/grants`. They do not approve a grant or install one. `request_lease`
  and `attach_tool` stay on the loopback gateway when that gateway is built.
- The gateway listens on loopback only. Session pods still open no port on the pod
  network (D-08).

**The tools Tom named, as pools:**

| Tool | Today | Pool | GPU | Notes |
|---|---|---|---|---|
| Blender | `blender-authoring`, `blender-authoring-2` in `dev` | `blender`, dedicated | none; GPU render Jobs later claim VRAM | one scene, one author |
| Audio generation (haynes-quest) | `audio-authoring` in `dev` | `audio`, shared | none (CPU route) | keeps its internal queue |
| Image generation | ComfyUI in `ai` (household, on the RTX 2000 Ada) | `image`, dedicated: ComfyUI plus an MCP adapter, models read-only from the household's NFS path | yes, 8 to 12 GiB | agent renders never queue in front of household ones; reaching household ComfyUI directly is an `external` claim |
| Transcription | `whisper`, `vexa-whisper` in `ai` (household, Wyoming and vexa) | `whisper`, shared: faster-whisper behind MCP, files through artifacts | optional, about 4 GiB; CPU fallback | |
| 3D printing | none | `printer`, dedicated: a slicer CLI (OrcaSlicer or PrusaSlicer) and the printer's LAN API | none | the only pool with LAN egress, declared in git |
| Video generation (MiniMax and others) | none | `video`, shared: holds the vendor API key, egress to the vendor only | none for hosted APIs; a local video model later claims VRAM | agents never see the key |
| Coder LLM | none | `llm-coder`, `kind: llm` (8.3) | about 20 GiB | |

The existing blender and audio apps keep running from haynes-ops until plan 08
converts them; phase 1 only lets `dev-agents` pods reach them.

### 8.2 GPUs

**Facts** (read 2026-10-06):

| Node | Card | VRAM | In use by | Free |
|---|---|---|---|---|
| talosw01 (worker) | RTX 3090 | 24 GiB | llama-server (Muse Glimmer 30B, Home Assistant voice), ollama-prime, Immich ML | about 7 GiB |
| talosm01 (control plane) | RTX A2000 | 12 GiB | whisper, vexa-whisper, kokoro, speech-to-phrase | about 4 GiB |
| talosm03 (control plane) | RTX 2000 Ada | 16 GiB | ComfyUI, ollama-assist02, Immich ML | about 3 GiB |
| talosm05 (control plane) | RTX A2000 | 12 GiB | nothing | 12 GiB |
| talosm04 (control plane) | RTX A2000, not enumerating | | node out of service | |
| talosw04 (tainted `gpu-test`) | RTX A2000 (eGPU test bench) | 12 GiB | nothing; it hosts card tests | |

The second 3090 is out of HaynesIntelligence. Household GPU pods pick a card through
RuntimeClass `nvidia` and an `NVIDIA_VISIBLE_DEVICES` UUID pin, or no pin at all; only
`vexa-whisper` requests `nvidia.com/gpu`. The NVIDIA device plugin advertises one
`nvidia.com/gpu` per card with no sharing, so the scheduler's view of GPUs is fiction:
it would happily place a new GPU pod on a card that is 70 % full. NFD labels each GPU
node by model (`feature.node.kubernetes.io/nvidia-3090-gpu` and so on). The cluster
runs Kubernetes 1.35.5 and serves `resource.k8s.io/v1` (DRA).

**D-30. GPU capacity is counted in VRAM and claimed through the scheduler, by
everyone.**

- The device plugin (already deployed) advertises each card as time-sliced
  replicas, one per GiB of VRAM, under `nvidia.com/gpu.shared`: 3090 24, RTX 2000
  Ada 16, A2000 12. A node's config is chosen by a label that an NFD rule sets from
  the card model (the model rules exist today), so a new card of a known model needs
  no change, and a new model needs one config entry beside the NFD rule it already
  needs.
- Every GPU workload requests its steady VRAM in those units: household pods
  (llama-server, Ollama, ComfyUI, whisper, kokoro, speech-to-phrase, Immich ML,
  vexa-whisper) and agent pods alike. Household pods drop their UUID pins; the
  plugin assigns the card. This changes household manifests in haynes-ops; plan 09
  does it one app per PR, verified after each, before any agent GPU pod runs.
- The units are accounting, not enforcement. Each workload caps its own VRAM in its
  own config (model and context size for llama-server, `OLLAMA_MAX_LOADED_MODELS`
  for Ollama, vLLM's `--gpu-memory-utilization`, ComfyUI's VRAM flags), and the
  operator sets an agent GPU pod's cap from its claim. A guard backs this: if a
  card's used VRAM passes its total less 1 GiB while an agent pod holds a claim on
  it, that agent pod is evicted at once. The guard runs on each GPU node, apart from
  the operator (D-34), and reads each card's total from NVML, so it has no per-node
  numbers.
- **Alternatives.** HAMi enforces VRAM limits, but replaces the device plugin, adds
  a scheduler extender and preloads a CUDA hook into every GPU pod, household ones
  included: more blast radius than the problem. DRA is the long-term shape, but
  splitting one card's memory between claims needs DRA's consumable-capacity feature
  and NVIDIA's DRA driver to support it on these cards. Spike S-9 checks both before
  plan 09 builds; a claim's `memoryGiB` maps onto a ResourceClaim later without
  changing the ToolPool shape.

**D-31. Household first; the scheduler queues; agents never preempt.**

- Agent GPU pods use PriorityClass `dev-env-agent` (-10, `preemptionPolicy: Never`).
  Household GPU pods keep the default priority, so when one needs VRAM an agent pod
  holds, the scheduler preempts the agent pod. Agent GPU pods get 60 seconds to stop
  and record their running job as interrupted (tool contract, 8.1).
- A GPU claim that does not fit stays Pending, and the scheduler places it when VRAM
  frees, by priority and then age. `agent-run tools` and `agent-run lease` show the
  scheduler's reason and the pods ahead.
- A model that needs a whole card claims all of the card's units.
- Session pods never claim a GPU. GPU work lives in tool pods and LLM pools.
- **Control-plane GPUs** (Q-06, Tom 2026-10-06: allocate dynamically, every card
  included). Three of the five working cards sit on control-plane nodes (talosm01,
  talosm03, talosm05). Agent GPU pods may use them, within the dynamic budget
  (D-34). A GPU pool may run on a control-plane node only if its limits are at most
  2 CPU and 16Gi; CRD validation enforces that, and pools above it require zone `w`.
  A pod capped at 2 CPU cannot starve a 20-core node (the 2026-10-05 outage took 18
  cores).
- **talosw04** (the eGPU test bench) is left out unless its node carries
  `dev-env.haynesops.com/gpu-lend: "true"`, which Tom sets in git when no card test
  is running.

**D-34 (revised 2026-10-06). A VRAM budget per card that follows the household's
reservations and the cards in the cluster.** Rulings: Q-06 (Tom 2026-10-06):
"Allocated GPU resources which can be dynamically adjusted. Will depend on what other
workloads we need VRAM for." Q-09 (Tom 2026-10-06): "None but I bring online more
GPUs in cluster". So no household app ever lends VRAM to agents. Agents get only what
is left on a card above every household app's full reservation, and their share grows
as Tom adds GPUs to the cluster. A budgeter in the operator keeps that number current.

```mermaid
flowchart LR
  subgraph inputs[What the budgeter reads]
    decl["GpuReservation data in git<br/>floor + burst per household app"]
    cards["GPU nodes and their units<br/>found automatically"]
    live["nvidia-gpu-exporter<br/>used VRAM per card"]
    hold["Tom's holds<br/>agent-run gpu hold"]
  end
  bud["budgeter (operator)"]
  res["reserve pods per GPU node<br/>priority -1, request the reserve"]
  sched["Kubernetes scheduler"]
  agents["agent GPU pods<br/>priority -10, gated"]
  decl & cards & live & hold --> bud
  bud -->|"un-gate when budget fits;<br/>reclaim notice when it shrinks"| agents
  bud -->|"resize"| res
  res --> sched
  sched -->|"preempts what is left"| agents
```

**What the household reserves.** Each household GPU workload gets a `GpuReservation`
entry in haynes-ops, next to its HelmRelease: `floor` (the VRAM it always holds, equal
to its pod's request in units, D-30) and `burst` (the extra it may load on demand,
for example ollama-prime 8 GiB, ComfyUI 10 GiB, Immich ML 3 GiB). Both are always
reserved, active or idle. There are no activity probes and nothing is lent.

**Agent budget per card** = card total − the floors and bursts of the household pods
on that card − 1 GiB headroom − Tom's holds − any live overage, never below zero.

- **Live overage:** if the exporter shows the household using more than its
  reservations on a card (an app without a `GpuReservation`, or a burst larger than
  declared), the budget drops to match, and the budgeter logs the gap so the data
  can be fixed.
- **Holds:** `agent-run gpu hold talosm03 --for 2h` (Tom only, like evacuate)
  reserves a whole card for the house, for a session of his own.
- Today that leaves agents little: on the 3090, llama-server's floor plus
  ollama-prime's burst already fill the card. talosm05's A2000 is the main in-cluster
  agent capacity, and the large models run on the satellites (8.4).

**New cards are picked up automatically.** Tom's answer to Q-09 is more GPUs, so
adding one must need no tuning. The budgeter finds GPU nodes from their advertised
`nvidia.com/gpu.shared` units and the NFD GPU label, and reads each card's total
VRAM from the exporter. A new node with a card of a known model gets its units from
the device-plugin config that the NFD model label selects (D-30), and its guard pod
from the same label, so it joins the budget on the budgeter's next pass. A card of a
new model needs one device-plugin config entry beside its NFD rule. A card that
leaves (a node drained, a card pulled) leaves the budget the same way, and agent
pods on it are reclaimed like any other shrink.

**How the budget reaches the scheduler.** The scheduler only sees the device
plugin's units, which are static. So the budgeter holds the part of the reservation
that household pods do not already request (bursts, headroom, holds and overage)
with **reserve pods**: pause containers in `dev-tools`, pinned to the GPU node by
required node affinity (not `nodeName`, which would skip the scheduler and its
preemption), each requesting some units. Their PriorityClass `dev-env-gpu-reserve`
has value -1: above agents (-10), so a reserve pod preempts agent pods, and below
household pods (0), so a household pod that does not fit (an app added or resized
before its `GpuReservation` catches up, a reschedule, a surge rollout) preempts a
reserve pod instead of waiting behind it. The budgeter recreates a preempted reserve
pod and logs the household pod that took its place, because that means the
reservation data is behind. Growing the reserve adds a reserve pod for the
difference; shrinking it deletes one.

**Only the budgeter lets agent GPU pods schedule.** Every agent GPU pod is created
with a scheduling gate (`dev-env.haynesops.com/gpu-budget`), so the scheduler ignores
it until the budgeter removes the gate. Before removing it, the budgeter picks one
node whose budget fits the claim and is not being reclaimed, and narrows the pod's
required node affinity to that node alone (Kubernetes lets a gated pod's affinity be
narrowed). The scheduler still binds the pod and checks every other constraint. When a
reclaim starts on a node, the budgeter first deletes and recreates, gated, any agent
GPU pod that was un-gated toward that node and is still Pending. So no Pending agent
pod can take units that a reclaim is freeing. A pod that stays Pending a minute after
its gate is removed is also recreated gated. Gated claims wait first in, first out.

**Reclaiming from agents, gracefully.** Two things make the budgeter take VRAM back
from agent workloads:

- **The agent budget on a card shrinks:** a household reservation is added or
  raised, Tom holds the card, live overage appears, or the card leaves.
- **Agent against agent:** a gated claim is waiting, and the card's agent budget is
  held by agent workloads that are idle (a tool instance that is not busy, an LLM
  backend with no request in flight). An idle holder yields to a waiting claim. A
  busy agent workload is never interrupted for another agent; the claim waits.

In both cases:

1. The budgeter picks agent workloads on that card until enough units are covered:
   first idle tool instances and LLM backends. Agent against agent stops there: if
   the idle holders on one card cannot cover the claim between them, nothing is
   reclaimed and the claim keeps waiting. Only when the budget
   shrinks does it go on to LLM pools that have another backend available (8.3 moves
   the pool first, then this backend stops), and then to busy tools and pools,
   newest claim first.
2. Before any notice goes out, it re-gates any Pending agent GPU pod aimed at that
   node, and from then on it un-gates nothing toward it except the waiting claim
   the reclaim is for.
3. It sends each a reclaim notice: the tool contract's `POST /reclaim` (finish or
   checkpoint the current job, then exit) or, for an LLM backend, stop taking new
   requests and finish the ones in flight. The grace is 60 seconds for LLM backends
   and 120 seconds for tools.
4. As each workload releases, or at the end of its grace, the budgeter adds the
   reserve pod (for a shrink) or un-gates the waiting claim (agent against agent).
   For a shrink, anything still on the card is then preempted by the scheduler,
   which gives it its termination grace.

The household never waits on a reclaim: its full reservation is never in agent
hands. A shrink only happens when the household's reservation or the card set
changes, so it is rare, and it is never driven by a household app becoming active.

**Safety nets that do not depend on the operator.** A small DaemonSet,
`dev-env-gpu-guard` (namespace `dev-env-system`, on every node with the NFD GPU
label, a few millicores), reads the node's cards through NVML every 5 seconds. It
does two things on its own:

- **Near full:** if a card's used VRAM passes its total less 1 GiB while an agent GPU
  pod runs on that node, it evicts that pod through the Eviction API at once. This is
  D-30's live guard, moved out of the operator.
- **Budgeter gone:** the budgeter renews a Lease every 15 seconds. If the Lease is
  more than 5 minutes old, the guard evicts every agent GPU pod on its node. No new
  agent GPU pod can start meanwhile, because only the budgeter removes scheduling
  gates.

Its RBAC is pods get and list, and `pods/eviction` create, in `dev-tools` only, and
read on that one Lease. An operator outage therefore costs agents their GPU work
after 5 minutes and never costs the house its VRAM.

**Multi-card nodes.** Time-sliced units are per node, not per card. On a node with
two cards (talosw01 when both 3090s are in) the budget is per node, and a claim
cannot choose its card. DRA would make it per card (plan 06).

### 8.3 LLM pools and leases

The seam reserved in the first draft becomes the design.

**D-32 (revised 2026-10-06). LLM pools name a model and a list of backends; leases
grant access; agentd routes.**

- **Pools** are GitOps data next to the session templates. A pool names one model
  family and an ordered list of **backends** that can serve it:
  - `household`: a household model server that agents may also call, such as
    llama-server serving Muse Glimmer 30B on the 3090, or ollama-prime. Agents get at
    most the server's own parallel slot count less one, so a household request never
    waits behind agents for a slot. It uses no extra VRAM.
  - `cluster`: an agent model server (llama-server, llama.cpp as pinned in
    haynes-ops) started in `dev-tools` on demand with a VRAM claim inside the dynamic
    budget (D-34), model files read from gasha01 NFS, scaled to zero 30 minutes after
    the last lease, reclaimed when the house needs the VRAM.
  - `satellite`: a model server on one of Tom's own machines outside the cluster
    (8.4).
- **Choosing a backend.** For each pool the operator keeps one active backend: the
  first in the pool's list that is available and has room (a satellite that is
  lendable and has the model loaded or can load it; a cluster backend whose claim
  fits the card budget). Satellites come first by default: they cost the house
  nothing. When the active backend goes away (a satellite starts a game, a reclaim),
  the operator starts the next one, switches the pool to it when it is ready, and
  then stops the old one.
- **agentd routes every request** (extends D-29). opencode, and any CLI that calls a
  local model, points at `http://127.0.0.1:7700/llm/<pool>/v1`, an OpenAI-compatible
  path on agentd's loopback gateway. agentd forwards each request to the pool's
  current backend, with that backend's address, TLS trust and lease token. Requests
  are stateless (each carries the whole conversation), so switching backends between
  two requests is invisible to the agent. A request that fails because its backend
  went away is retried once on the new backend.
- **The same model on every backend of a pool.** Backends may differ in quantisation
  and context size (a 5090 may run 6-bit with 64k context where a 3090 runs 4-bit
  with 32k). The response records which backend served it, so a quality difference
  can be traced.
- **Today's limit, plainly.** A 30B coder model at 4-bit with a long context needs
  about 20 GiB, a whole 3090, and the one worker 3090 runs Muse Glimmer for the house.
  So, in-cluster, agents mostly get the household pool's spare slot, or small models
  in the budget left on the A2000s and the RTX 2000 Ada. Satellites (8.4) are where
  the large models run.
- **`LLMLease`** (resource name kept from the first draft). Spec: `pool`, `model`,
  `minutes`, `holder` (from the caller's token). Status: `granted`, `backend`,
  `expiresAt`, `queuePosition`.
- **Enforcement.** In-cluster backends: while a lease is granted, the operator labels
  the holder's pod `dev-env.haynesops.com/lease-<pool>: granted`, and a clusterwide
  policy per pool (GitOps, not written by the operator) allows egress to the pool's
  in-cluster endpoints only for pods with that label. Satellites: the same label
  opens egress to the satellites in the pool's list (8.4), and each request also
  carries a lease token that the satellite checks. Expiry removes the label and the
  token stops being valid.
- **Queue.** Leases beyond the active backend's slots wait in a first-in, first-out
  queue in the operator. It counts the model server's request slots, a property of
  the server's own config, not of nodes or cores, so adding nodes needs no retuning.
- **Approval.** A lease goes through the broker's policy check like any grant (6.12).
  A standing policy approves normal use, so Tom is not asked per lease.
- **Holders.** An opencode session holds a lease for its whole run (6.13). A Claude
  or Codex session may take one for a subtask, for example to have a local model
  summarise a large log.
- **Household first.** Leases govern agents only. Home Assistant voice, Open WebUI
  and ComfyUI never queue behind an agent lease.
- **API:** `POST /v1/leases` (request), `GET /v1/leases`, `DELETE /v1/leases/{id}`.

### 8.4 Satellite inference workers

Ruling (Q-06, Tom 2026-10-06): "Can also run larger models on satellite workers like
something on my 128Gb shared memory m5 MacBook, or my 5090 or 4090 PCs."

**D-35. Tom's own machines serve models to agents as satellites, when he is not
using them.** A satellite is an inference endpoint, not a Kubernetes node. It runs no
agent and executes no tool call; it only answers completion requests. Joining these
machines to the cluster (Talos, or a virtual kubelet) was rejected: a laptop and two
gaming PCs that sleep and play games are not nodes, and agents only need an HTTP
endpoint.

| Machine | Memory for models | What it serves | Notes |
|---|---|---|---|
| M5 MacBook, 128 GB unified memory | up to about 100 GB | the largest models: 100B-class mixture-of-experts models at 4-bit, or 70B dense at 8-bit, with long context. Pool `llm-big` lives only here. | Slower per token than the PCs for a model that fits both, so mid-size pools list it last. macOS lets the GPU wire only part of unified memory by default (about three quarters, so about 96 GB). `sysctl iogpu.wired_limit_mb` raises it, but needs root and resets at boot, so the installer adds a small root LaunchDaemon that sets it at each boot, leaving 24 GB for macOS and Tom's apps. If Tom declines the root part, the default limit still fits 100B-class models at 4-bit; S-14 records which. |
| PC with an RTX 5090 | 32 GB | the fastest card: the `llm-coder` pool's first backend (a 30B coder model at 6-bit with 64k context) | Later, a ComfyUI or video-generation backend (plan 06). |
| PC with an RTX 4090 | 24 GB | `llm-coder`'s second backend (4-bit, 32k context), or `llm-small` (7B to 14B models, embeddings) | |

Exact model ids and files are pinned in the pool data, never aliases. A pool's list
(for example `llm-coder`: 5090, 4090, cluster) decides who serves it when several
machines are available.

**The satellite agent.** One small Go program, `dev-env-satellite`, built for macOS
(arm64) and Windows (amd64) from this repo. Tom installs it once per machine: a user
LaunchAgent on the Mac, a Windows service on the PCs. It:

- runs the model server as its child: llama.cpp's `llama-server`, the same engine the
  cluster pins, with Metal on the Mac and CUDA on Windows, serving an
  OpenAI-compatible API. One engine everywhere means one model file format (GGUF),
  one set of flags, and one health check. MLX on the Mac is faster for some models;
  spike S-14 measures it, and the agent can run `mlx_lm.server` instead for a pool
  that names it;
- downloads the pool's pinned model files from Hugging Face to local disk and checks
  their SHA256 before loading;
- fronts the model server with HTTPS on the LAN, using a certificate from the
  operator's CA, and accepts only requests that carry a valid lease token;
- reports to the operator and decides when the machine is lendable.

**Registration.** Each satellite is an `InferenceWorker` resource in haynes-ops
(`dev-env-system`): name, LAN address (a DHCP reservation, set by Tom or by an agent
with his confirmation), OS, memory for models, the pools it may serve, and its
owner-first settings (for example how long the machine must be idle before it lends). To enrol, Tom runs `agent-run satellite enroll m5-macbook` (Tom only), which
prints a one-time code. The code is bound to that satellite's name, valid for 15
minutes and usable once, and it carries the fingerprint of the operator's CA so the
first connection is verified. On the machine, `dev-env-satellite enroll <code>`
calls `POST /v1/satellites/enroll` with the code and a certificate signing request,
and gets back a client certificate (for heartbeats), a server certificate (for its
HTTPS endpoint) and the operator's public key for lease tokens. That endpoint is the
only one on the satellite listener that takes no client certificate. It
authenticates by the code alone, allows 5 attempts per minute per address, and voids
a code after 5 failures. The certificates last 30
days and renew while the satellite reports; one that has been away longer enrols
again. Each satellite is the only owner of its own certificates.

**Reaching the operator.** Satellites call `https://dev-env-api.haynesops.com`, an
internal-only route on traefik-internal that passes TLS through, by SNI, to a
separate listener in the operator (port 9443). With passthrough, traefik cannot
filter by path, so the operator enforces it: the 9443 listener serves only the
satellite paths (enrol and heartbeat) and requires a satellite client certificate on
every path except enrol. The agent API stays on 8443, which this route never
reaches.

**Availability.** Machines sleep, travel and play games, so a satellite is used only
while it says it is lendable.

- **Heartbeat** every 15 seconds: state, loaded model, free model memory, requests in
  flight. Three missed heartbeats (a machine asleep, off the LAN, or shut down) make it
  `Unavailable`, and its pools move to the next backend.
- **Owner first.** The satellite agent stops lending when Tom uses the machine for
  something that needs it. On a PC: a process other than the model server holds more
  than 1 GB of VRAM or 20 % of the GPU (a game), or a game launcher reports a game
  running. On the Mac: on battery, in Low Power Mode, under memory pressure, or not on
  the home network. It then reports `Draining`, takes no new requests, finishes those
  in flight within 30 seconds, unloads the model, and frees the memory. The game never
  waits on an agent.
- **Never woken** (Q-10, Tom 2026-10-06: A). A satellite is used only while it is
  awake and Tom is not using it, by the owner-first rules above. The operator never
  sends Wake-on-LAN or wakes a machine in any other way; leases for a sleeping
  satellite's pools go to the next backend or wait.
- **Pause** from the machine itself: `dev-env-satellite pause [--for 3h]`, or the
  menu-bar and tray icon, stops lending at once.

**Routing and network.** Agents never call a satellite directly by name. agentd's
gateway sends each request for pool `llm-coder` to whichever backend is active (8.3).
For a satellite, that means HTTPS to its LAN address with the lease token. Session
pods reach the LAN only by grant (6.10), so each satellite has a clusterwide policy in
haynes-ops that allows egress to its address and port from pods labelled with a lease
on a pool it serves. Adding a satellite is therefore two GitOps changes (its
`InferenceWorker` and its policy) plus the enrolment.

**Lease tokens.** For each lease routed to a satellite, the operator mints a token
signed with its key: audience the satellite, subject the session, expiry the lease's
end. agentd holds it in memory and adds it to each request; the model never sees it.
The satellite checks signature, audience and expiry. A copied token works only
against that satellite, only until the lease ends, and only for completions. That is
the whole blast radius, because satellites run no tools.

**Cold starts.** A satellite loads a model from its own NVMe in seconds to a minute.
When a pool moves to a satellite, the operator asks it to load the model first and
switches the pool only when the satellite reports ready, so no request waits on the
load.

## 9. Build vs adopt

| Candidate | What it covers | What it leaves us to build | Verdict |
|---|---|---|---|
| **kubernetes-sigs/agent-sandbox** (Go, v1beta1, release v1.0.2) | `Sandbox`: a singleton pod with stable hostname, volume claim templates, `operatingMode: Suspended` (pod deleted, volumes kept), `shutdownTime`; `SandboxTemplate`, `SandboxClaim`, `SandboxWarmPool`; Go and Python SDKs. Read on `main` (2026-10-05): it does not re-apply a changed pod template to a running pod, and sets owner references to the Sandbox. | The API, idle detection, rescue, drain-and-resume, credentials, messaging, activities, leases: most of this design. | Strong option for the pod-and-volume layer (Q-01, option B). Costs: a third-party controller whose generated RBAC writes pods, PVCs and Services, a beta API, and upgrade behaviour we must re-check on every release. |
| **Coder** (coderd + Postgres, Terraform templates, "Coder Tasks" for agents) | Workspaces on Kubernetes with autostop, a UI, Claude Code modules. | Credentials (it does not solve the Max login), Remote Control, rescue, Codex phone control. Templates in Terraform would be a second config plane beside GitOps. | No. Too large for what it solves here. |
| **DevWorkspace Operator** (Eclipse Che) | Devfile-based IDE workspaces with routing. | Everything agent-specific. | No. IDE-centric and heavy. |
| **Daytona, E2B and similar sandbox platforms** | Short-lived code-execution sandboxes. | Long-lived interactive sessions with cluster credentials, which is the whole job. | No. Different problem. Not evaluated further. |
| **No operator: a StatefulSet per session, made by a script** | Pods and volumes. | Every lifecycle rule, with no reconcile loop to keep them true. | No. It is v1's sweep problem again. |

**Ruling (Q-01, Tom 2026-10-06): build a small operator that owns pods and PVCs
directly**, modelled on agent-sandbox: `AgentSession` follows `Sandbox`, and
`ToolPool` and `ToolSession` follow `SandboxTemplate` and `SandboxClaim` (8.1). The
pod-and-volume layer is the easy fifth of this design. Owning it keeps the one
guarantee the vision cares most about ("an operator upgrade never takes down running
sessions") in code we test, and keeps all write access namespaced to `dev-agents` and
`dev-tools`. Warm pools, agent-sandbox's main extra, stay a later item (plan 06). The
code is Go (Q-02, Tom 2026-10-06).

## 10. Repository split: what moves, what stays, migration order

The repo is decided (Tom, 2026-10-05): **thaynes43/dev-env**, private, keeping the
image name `ghcr.io/thaynes43/dev-env`. haynes-ops records it in its dev-env saga
(ADR-001 there).

**Moves to thaynes43/dev-env (code):**

| From haynes-ops | Becomes |
|---|---|
| `scripts/dev-env/Dockerfile` | the agent image source; tag line `2.x` |
| `.github/workflows/dev-env-build.yml` | the agent image build, smoke test and cosign signing |
| `scripts/github-app-token.sh` | copied into the keeper (the shepherd keeps its own copy) |
| `agent-run.sh` | the `agent-run` CLI |
| `dev-init.sh`, `post-ready.sh`, `mcp-json-to-codex-toml.sh`, `bashrc.sh` | agentd boot and config rendering; the standby moves into the operator |
| `declare-activity.sh` | the `declare-activity` client |
| `login-check.sh`, `auth-check.sh`, `gh-token-refresh.sh` | the keeper |
| `pve.sh`, `hw-ssh.sh` | tools baked into the agent image |
| `dev-env-ops`'s `work-order-watch.sh`, `session-launch.sh`, `order-status.sh`, the lane, watchdog and digest logic | the operator's summoned-session support (3.7) and `agent-run report` |
| (new) | the operator, its CRDs, its image `ghcr.io/thaynes43/dev-env-operator`; the same binary runs as the broker |
| (new) | `dev-env-satellite` for macOS arm64 and Windows amd64, signed release binaries (8.4) |

**Stays in haynes-ops (GitOps):** every manifest. v1 (`apps/dev/dev-env`), maintained
as today until cutover; the new `dev-env-system`, `dev-agents` and `dev-tools` apps
(namespaces, CRDs, operator, broker and keeper HelmReleases, RBAC with the grant role
catalog and the baseline guard, CNPs, ExternalSecrets, PriorityClass, the
Kyverno limit policy; no LimitRange, D-47); the config the pods read (`CLAUDE.md`,
`mcp.json`, Codex `config.toml` and `requirements.toml`, opencode's config, subagent definitions,
`dev-env-templates`) and the ToolPools, GrantPolicies, CallerPolicies and LLM pools,
because config is deploy-time data and belongs in the audited GitOps diff; the
summoning callers (alert-responder, upgrade-shepherd, triage, health-gate, the
curation CronJob), whose scripts call the API from plan 10 on; `dev-env-ops` until
plan 10 retires it; the Kyverno image policy. Tool images keep their own sources (blender-authoring and
audio-authoring build in haynes-ops today); a ToolPool pins any signed image.

**Migration order:**

1. Bootstrap the repo (done: PR #1) and land this saga.
2. Run the spikes (no cluster change; S-1 to S-4 and S-7 run in the v1 pod with
   scratch directories).
3. Move the image build: thaynes43/dev-env builds `2.x` from a copy of the
   Dockerfile. haynes-ops keeps building `0.6.x` for v1 and freezes its Dockerfile
   except for security bumps. A Renovate rule holds the v1 HelmRelease below `2.0.0`.
   Kyverno's attestor for `dev-env*` gains `https://github.com/thaynes43/dev-env/.github/workflows/*`.
4. Build the operator, keeper and agentd here; deploy them from haynes-ops (phases 1
   to 4 in [section 12](#12-phased-migration-from-v1)).
5. At cutover, delete the v1 Dockerfile, build workflow and Renovate carve-outs from
   haynes-ops, and the v1 ConfigMap scripts with the v1 app.

**Versioning:** semver with release-please (conventional commits). The operator and
agent images are tagged with the release version and signed with cosign keyless;
haynes-ops pins tag plus digest, and Renovate bumps it there. Agents squash-merge a
green release PR themselves, after checking the version and changelog (Tom,
2026-10-07: "Merge, and let agents merge releases").

## 11. Repo bootstrap

The day-one setup follows haynes-ops
[`.agents/runbooks/new-repo-setup.md`](https://github.com/thaynes43/haynes-ops/blob/main/.agents/runbooks/new-repo-setup.md);
this design does not repeat it.

| Item | State on 2026-10-06 |
|---|---|
| Claude PR reviewer and `@claude` workflows, repo-specific review prompt, CLAUDE.md and AGENTS.md (runbook steps 1 to 3) | Done in PR #1 |
| `CLAUDE_CODE_OAUTH_TOKEN` repo secret (step 4) | Set by Tom: the advisory review ran on PRs #2 to #4 |
| Review verified on a later PR (step 5) | Done: PR #2 was the verification PR |

Added by phase 1, in this repo: build, smoke-test and sign workflows for both images
(the operator image publishes from `main`, the agent image from a release tag, D-53; cosign keyless); Go lint and tests (envtest); one
aggregate `… - Success` check to make required, as haynes-ops does; Renovate config
with the Dockerfile `customManagers` copied from haynes-ops.

**Only Tom can do:**

- set the `CLAUDE_CODE_OAUTH_TOKEN` repo secret;
- add branch protection on `main` with the required checks once CI exists (the bot has
  no Administration permission);
- grant `thaynes43/dev-env` write access to the existing GHCR package
  `ghcr.io/thaynes43/dev-env` (package settings, "Manage Actions access"). The package
  was created by haynes-ops' workflow, so the new repo cannot push to it until then.
  `dev-env-operator` is a new package and needs nothing;
- make sure the Renovate app covers the repo, if its installation is not "all
  repositories".

The haynes-dev-bot installation already sees the repo.

## 12. Phased migration from v1

v1 keeps running, maintained in haynes-ops as today, until Tom approves the cutover.
v2 work never edits
`apps/dev/dev-env/app/resources/**` (that bounces the v1 pod and every session in it).

| Phase | Delivers | Done when |
|---|---|---|
| **0. Design and spikes** | This saga; spikes S-1 to S-16 (S-2 answered) | Q-01 to Q-11 answered (done 2026-10-06), spike results recorded, ADR-001 Accepted |
| **1. Foundation** | Repo CI; operator with `AgentSession`, pod and volume lifecycle; agentd boot; agent image `2.0` (tini, agentd, baked Codex and kubectl-cnpg); keeper minting the gh token; haynes-ops apps for namespaces, CRDs, operator, keeper, RBAC with the baseline guard (D-19), CNPs with the web and platform tiers (D-24), PriorityClass, Kyverno limit policy (no LimitRange, D-47); session volumes on `gasha01-rbd` (D-22). No ResourceQuota. **Task mode only**, static token. | `agent-run -p` from the v1 pod creates a pod on a worker; the task opens a PR; reap leaves a verified bundle. An operator rollout mid-task leaves the task untouched. The guard refuses each #3392 path. |
| **2. Interactive and lifecycle** | `local` mode, attach, idle detection, timers, rescue, resume, restore; `/v1/activities` and dev-env-ops reading both sources; messaging tier 3; optional external CLI access | A local session survives suspend and resume with its conversation; a declared activity is visible to dev-env-ops; sessions can be created and managed through the existing in-cluster `agent-run` CLI. Tom's 2026-10-08 correction removes the mandatory laptop test (Q-17). |
| **7. Access broker** (after 1; one plan at a time, README decisions 40/44/45) | `AccessGrant`, `GrantPolicy`, broker, kube and egress grants, credential grants; in-app human approval under Q-16/R-03/Q-18, not Pushover or web approval | Standing grants or equivalent accepted routes must preserve effective v1 task scope, including Headlamp. D-70 withdraws Q-18's earlier prompt; no human route is selected. Future approval proposals require a concrete use case, owner choice and phone/receipt/isolation/parity tests. |
| **3. Remote Control** | Keeper-owned Max login, made fresh with `/login` (or the coordinator host if S-1 fails); agentd merging the access token into a writable credentials file and seeding the home; links from the CLI registry; archive on reap (S-15); the console with sessions, links, archive and the login page; the standby; messaging tier 2 | Tom drives a v2 session from his phone; a coordinator dispatches v2 task pods; the monthly renewal works from the console page. |
| **4. Rolling updates and Codex** | Revisions; drain-on-idle and resume (per Q-03); codex hub; keeper-owned Codex auth (S-3 passed); image pre-pull DaemonSet; Renovate auto-merge for `2.x` | An image bump reaches every idle session with its conversation intact and interrupts no busy turn; the phone's Codex entry survives a hub drain. |
| **5. Cutover** (needs 3, 4, 7 and Q-08 applied) | Workbench pod; dev-env-ops reads only `Activity`; v1 scaled to zero, its Max login retired with it (it lapses; nothing is copied), its PVC kept 30 days, then removed with its build and Renovate carve-outs | Tom approves the cutover. |
| **8. Tool pods** (after 2) | `ToolPool`, `ToolSession`, the loopback gateway, artifacts; blender and audio converted; image, whisper, printer and video pools | An agent calls a Blender tool with no pod running; the pod starts, serves, and stops 30 minutes after release, keeping its workspace. |
| **9. GPUs, satellites and local LLMs** (after 8) | VRAM accounting for every GPU workload (household included); the per-card budget with reserve pods, gates, reclaim and automatic card discovery; GPU tool pods; LLM pools with backends and leases; satellite workers; opencode sessions | An opencode session on a Qwen coder model opens a PR; no household app's VRAM is ever in agent hands; a GPU node that joins shows up in the budget with no config change; a pool moves to a satellite and back when Tom starts and ends a game. |
| **10. Summoned sessions** (after 2 and 3, with 7's `ops` tier) | `CallerPolicy`; `task` and `remote` kinds with names, idempotency, outcome reports, lanes, storm limits, watchdogs, pages and the digest; profile `ops` with the ops bot; quota priority; cost records (3.7, V-01 to V-17). Callers move one at a time (curation, remediation, escalation, upgrade), each by pointing its script at the API; `dev-env-ops` keeps serving the rest. When none is left, `dev-env-ops` is scaled to zero and its second Max login retired | Every R-01 caller runs on v2; an escalation page carries a link that opens on Tom's phone; a remediation that never reports is closed and escalated; no metered spend; `dev-env-ops` is gone. |
| **6. Later** | Profile tightening; Authentik OIDC for the laptop; Codex `exec-server` isolation; a web terminal route; warm pools; DRA for GPUs | Each on its own plan. |

Backlog plans: [`../backlog/`](../backlog/).

## 13. Spikes

| Id | Question | Where | Decides |
|---|---|---|---|
| S-1 | Does Claude Code run Remote Control on an access-token-only credentials file in a cold home, pick up a rotated token from disk without a restart, and never try to rotate? How long do 401s last after a keeper rotation, and does the 401 wait cover it? Does the env-token variant (S-1b: `CLAUDE_CODE_OAUTH_TOKEN` plus `CLAUDE_CODE_OAUTH_SCOPES`) register too? Do `--debug-file` logs confirm R-02's request bodies? | v1 pod, scratch `CLAUDE_CONFIG_DIR`, no refresh token copied. **Passed 2026-10-06** (CLI 2.1.292): it registers on a cold home with no `.claude.json` seeding (S-6: once the onboarding flags are seeded, it needs `oauthAccount` too), uses a merged token without a restart, and never tries to refresh. Each refresh revokes the old token at once, and the 401 wait does nothing for a file, so agentd's merge latency is the 401 window. S-1b registers too. The debug log confirms the endpoints, not the bodies (6.2) | D-11 target vs the coordinator host: **the target** |
| S-2 | Can the static token register Remote Control on the current CLI? | **Answered 2026-10-06: no.** The docs require a full-scope login token, the 2.1.284 binary checks for `user:profile`, and R-01 F-01 saw 45 of 45 executor sessions rejected. Kept as a one-line check on each CLI bump. **Re-probed on 2.1.292 (2026-10-06): still refused** ("Remote Control requires a full-scope login token", no `bridgeSessionId`) | The keeper is needed for Claude |
| S-3 | Do `codex exec` and `codex remote-control` run on `--with-access-token`, and pick up a new one? | v1 pod, scratch `CODEX_HOME`. **Passed 2026-10-06** (codex 0.160.1) on an `auth.json` with an empty refresh token, not on `--with-access-token`, which refuses a ChatGPT token (it takes an Agent Identity JWT or an `at-` token). `codex exec` answered, and an unpaired `app-server --remote-control` connected in 1.4 s and ran a turn. A file renamed into place was picked up with no restart (remote control back in 4 s). Inside the 5-minute window before `exp`, or past it, codex calls the refresh endpoint about three times a second with the empty token, so the keeper refreshes early (6.3) | D-12 step 2: **the keeper owns the Codex refresh** |
| S-4 | Can a hub thread execute in another pod through `codex exec-server`? | two pods, phase 4 | D-12 step 3 |
| S-5 | Does SendMessage reach a Remote Control session in another pod? | two pods, phase 3 | D-16 tier 2 |
| S-6 | Does `claude --resume <id> --remote-control <name>` reattach the same phone entry? | v1 pod, scratch access-token-only home. **Passed 2026-10-06** (CLI 2.1.292): the same bridge session id after `--resume`, and the server's event list kept both turns. A SIGTERM to the CLI archives the entry (agentd forwards the pod's) and the resume unarchives it, so a drained entry is off the active list until resume. Seeding needs `oauthAccount` (6.2) | 6.7: a drain keeps the entry, through the unarchive |
| S-7 | How long does `git clone --filter=blob:none` plus checkout take per repo? | v1 pod, one repo at a time. **Done 2026-10-06: no repo needs a mirror.** Clone plus checkout took 2.0 s (cigar-journal), 2.6 s (haynes-ops), 3.3 s (hass-sandbox), 10.9 s (haynesnetwork) and 22.9 s (haynes-quest); the limit is 120 s. Detail in [00-spikes](../backlog/00-spikes.md) | D-15: no mirror for any of the five |
| S-8 | How much slower is a session's clone, install and one test file on `gasha01-rbd` than on `ceph-block`? | one phase-1 task pod at size M, one run per class. **Done 2026-10-07** (00-spikes.md): one Job at size M's limits on talosw02, one volume of each class, two runs in swapped order. `gasha01-rbd` took 25.7 s and 23.0 s against 14.2 s and 14.8 s, 1.55 to 1.81 times slower, most of it in `pnpm install` | D-22's rule for size L: under the line of two, so L stays on `gasha01-rbd` |
| S-9 | Does the pinned device plugin count VRAM units with time-slicing (requests above 1, config chosen by an NFD-set label), and does a household-priority pod preempt an agent GPU pod? Is DRA consumable capacity usable with NVIDIA's driver on these cards yet? | talosw04 (nothing household runs there), one pod at a time | D-30 mechanism |
| S-10 | Do Claude Code, Codex and opencode accept a loopback MCP server that answers `initialize` and `tools/list` from a cache, and pick up a server added mid-session? | one session pod, phase 2 | D-29 |
| S-11 | Does the pinned opencode run headless, resume a session, use MCP over HTTP, allow everything by config, and make sound tool calls with a Qwen coder model on llama-server? | one session pod, one request at a time against the shared pool | D-33 |
| S-12 | Does the baseline guard refuse each #3392 path (Job as another ServiceAccount, image patch, Flux spec patch, exec into the headlamp pod) and allow each runbook action (rollout restart, CronJob suspend, Flux reconcile and suspend, volsync unlock Job, ExternalSecret force-sync)? Does the admission policy see `CONNECT` for exec? | a Job in `dev-agents` as `dev-env-agent`, every write a server-side dry run against real objects, phase 1. **Passed 2026-10-07** (haynes-ops #3477, #3479): 45 of 45 checks. **D-70 correction:** this is historical guard-denial evidence, not effective-parity acceptance; accepted Headlamp and stronger-identity tasks remain mandatory. Every #3392 path was refused, every write, exec and proxy into the dev-env namespaces was refused, and every runbook action was allowed, the real `flux reconcile` and the rook-toolbox exec included. **The ValidatingAdmissionPolicy sees `CONNECT`** for exec, attach and proxy, so it carries the namespace half of the exec rule; Kyverno carries the half that needs the target pod. Review added the Pod Security baseline to both guards. The break-glass half waits for plan 07 | D-19: built as written, with the additions in its 2026-10-07 note |
| S-13 | Does a reserve pod at priority -1 make the scheduler preempt an agent GPU pod and keep the units, and does a household pod preempt the reserve pod? Can a gated pod's node affinity be narrowed before its gate is removed? Does a GPU node that joins (talosw04 with its lend label set) appear in the budget with no config change? | talosw04, one pod at a time | D-34 |
| S-14 | On each satellite: does `llama-server` (Metal, CUDA on Windows) serve the pool models with the satellite agent in front; tokens per second for each pool model; MLX against llama.cpp on the M5; do the owner-first signals (a game's VRAM on Windows, battery and memory pressure on macOS) fire within seconds; model load time from local disk? | Tom's three machines, with Tom present, one machine at a time | D-35 |
| S-15 | Does the CLI's archive call (`POST /v1/code/sessions/{id}/archive`, undocumented) with an access token take a finished session off the phone's active list, and does the documented way back (`claude --resume`, then `/remote-control`) still reopen it? Does `--resume` alone? | v1 pod, scratch config dir, one `spike-s15` session. **Passed 2026-10-06** (CLI 2.1.292): 200 on an offline entry, and 200 again on a repeat (not 409); Tom saw the entry leave his list. `claude --resume` alone unarchived and reattached it, with no `/remote-control` | 6.7 archive on reap: the keeper's call, after the CLI's own archive on SIGTERM |
| S-16 | Can the keeper read the plan's 5-hour and weekly usage the way the CLI's `/usage` does, with the access token, without side effects? | v1 pod, one read and a repeat. **Done 2026-10-06: yes.** `GET /api/oauth/usage` with the access token returns `five_hour` and `seven_day` (`utilization`, `resets_at`), computed per request; a plain GET with no refresh token, so no side effects. Key names in [00-spikes](../backlog/00-spikes.md) | 7.3 quota priority (V-14): the keeper reads it; the error count stays the fallback |

Every spike is light: a handful of CLI invocations, one at a time. None runs a test
suite, a busy loop or anything parallel (the 2026-10-05 incident rule).

## 14. Risks

| Risk | Mitigation |
|---|---|
| S-1 relies on undocumented CLI behaviour that a CLI release can change | The fallback (coordinator host) is proven today. Every CLI bump re-runs S-1's checks in one canary session before the new revision reaches Remote Control sessions. |
| An abrupt node loss leaves RWO volumes attached (multi-attach) | The existing out-of-service taint job covers it; sessions resume once the volume frees. |
| More moving parts: an operator outage stops new sessions | Running sessions are unaffected (D-01). v1 stays until cutover. |
| More parallel sessions burn the Max plan's windows faster | No fleet cap (Q-04): the plan's own wall is the limit, shown in `agent-run fleet` (7.3). Fable is never a default (pod model policy). Local-model sessions take bulk work off the plan (6.13). |
| Many Pending sessions when the workers are full | The scheduler places them as room frees; `agent-run` shows the reason and suspendable idle sessions (7.3). |
| Open web egress lets a tricked agent send what it can read anywhere | The root-equivalent credentials are no longer mounted (Q-07); Hubble logs every agent DNS lookup; LAN and cluster stay behind grants (6.10). |
| The broker can bind the break-glass role | `bind` limited to the catalog by name, and the catalog has no `cluster-admin`, `edit` or `admin`; break-glass has no Secrets, token minting, RBAC or admission writes and never reaches the dev-env namespaces; approvals only from Tom's Authentik identity; break-glass is never auto-approved (6.12). |
| Break-glass leaves workloads behind | The broker sends Tom the audit list of objects the grant created; the keeper refreshes both logins at expiry (D-27). |
| A busy fleet saturates a worker and starves BestEffort household pods | Q-08's LimitRange gives every household pod a CPU request (live since 2026-10-06, haynes-ops #3406); a BestEffort pod appearing again is a regression to fix in haynes-ops (7.3). |
| Household VRAM use exceeds its declared reservation | Nothing is lent (Q-09), so this only happens with missing or low data. The budget drops to match the live overage, the per-node guard evicts agent GPU pods at once if a card nears full, and all agent GPU pods leave a node if the budgeter is gone for 5 minutes (D-34). |
| Little in-cluster VRAM for agents today | The household reservations fill most cards; agent capacity grows as Tom adds GPUs, picked up with no tuning, and the large models run on satellites (D-34, D-35). |
| The budgeter's data drifts from what household apps really load | The live VRAM check raises the reserve to match and logs the gap (D-34). |
| A satellite disappears mid-request (sleep, game, travel) | Missed heartbeats or `Draining` move the pool to the next backend; agentd retries the request once (8.3, 8.4). |
| A leaked lease token | Valid only against one satellite, only for completions, only until the lease ends (8.4). |
| A bug or compromise in the operator or broker deletes egress policies | The baseline tiers are clusterwide policies neither can write; namespaced policies only add allows (6.10). |
| GPU VRAM accounting is cooperative, not enforced | Each workload caps its own VRAM; the per-node GPU guard evicts an agent GPU pod when a card nears full (D-30); HAMi or DRA if that proves weak. |
| gasha01 is HDD-backed and outside the cluster | S-8 measures; size L can move to `ceph-block` by template; failure modes in 6.6. |
| Local models follow injected instructions more readily | opencode sessions start on the narrow profile `dev` (6.13). |
| CephFS MDS shared with home automation | The shared volume holds only small, rarely written files (6.6). |
| More pods hold the same broad Secrets as v1 | Profiles (D-18) allow tightening without code changes; Q-07 moved the root-equivalent ones behind grants. |
| The privileged-ServiceAccount list for the exec rule (D-19) must grow when a new privileged ServiceAccount appears | Rare; the list sits beside the guard in haynes-ops, and a reviewer of any new cluster-admin binding adds it. |
| Image pull latency on a cold node | Pre-pull DaemonSet (7.4). |
| A drain resumes a conversation on a new CLI version that reads old state differently | Drain happens on idle only; S-6 passed on CLI 2.1.292 (the resume reattaches and unarchives the entry); a failed resume leaves the volume suspended, not deleted. |
| Offline Remote Control entries pile up, one per reaped session, and push newer ones out of ListAgents' bounded listing | The CLI archives its own entry on agentd's forwarded SIGTERM (S-6), and the operator archives the rest through the keeper (6.7; S-15 passed 2026-10-06). If a CLI release breaks the undocumented call, Tom archives from the console and `agent-run fleet` counts them. |
| A keeper rotation revokes the access token pods hold | Measured by S-1: it does, at once, and a turn that lands in the gap fails once. The keeper refreshes once per token life and writes the Secret straight away; agentd watches it, merges at once, and resumes a turn that failed in the gap. `CLAUDE_CODE_OAUTH_401_WAIT_MS` does not cover a credentials file (6.2). |
| The keeper's Secret mounted read-only as the credentials file breaks the CLI's own writes | Never mounted: agentd merges into a writable 0600 file (6.2). |
| A cold home lacks the account, flags or policy cache ("Unable to determine your organization") | S-1 on a cold home: the CLI fetched the profile and its feature flags itself, with no seeding, because the onboarding prompts gave it time. S-6 found that once the onboarding flags are seeded, Remote Control is refused (`no_organization`) without a cached `oauthAccount`. So agentd seeds the onboarding flags, worktree trust and `oauthAccount` (the account and organization uuids, from the keeper's Secret); the egress tiers allow the CLI's flag and policy hosts (6.2). |
| A telemetry kill-switch variable set in the image turns Remote Control off | None of the four is ever set; a CI check on the image env (6.2). |
| Tom turns on Trusted Devices | Every pod would enrol as a device, email Tom and need an 18-hour sign-in; it stays off, and turning it on needs a design pass (6.2). |
| Server mode in a session pod leaves an environment per pod on the account | Session pods only use `--remote-control` (6.7). |
| A forged summon order runs with operator verbs (v1 F-11) | Callers authenticate with their ServiceAccount and a `CallerPolicy` limits kinds, prefixes, profiles and models; caller text is data, not instructions (3.7). |
| The static setup token dies unannounced and every automated path breaks (v1 F-07) | Mint date tracked, pages at 30 and 7 days, creates fail loudly; nothing falls back to metered (6.1, 3.7). |
| Summoned bulk work starves Tom's interactive plan use | Session priority acts on the plan's own usage signal; bulk waits past 80 % of the 5-hour window (7.3, V-14). |
| Up to three monthly Max logins to renew during the migration (v1 dev-env, v1 dev-env-ops, the v2 keeper) | Each v1 login retires with its pod (plans 05 and 10); the console turns each renewal into a page (6.2, 3.8). |

## 15. Open questions

Each gates the step it names. Ask Tom one at a time; fold the answer back in as a dated
ruling. Q-01 to Q-11 were all answered on 2026-10-06, and so were Q-13 and Q-14. Q-12
was settled on 2026-10-07: Tom made the repo public (B). Q-15 (plan 07, Proxmox
credential grants) was answered on 2026-10-07 too. Q-16 (how the human-approval authority is protected and surfaced) was ruled on 2026-10-08. ADR-001 was Accepted on
2026-10-06. Q-17 was withdrawn on 2026-10-08 after Tom corrected its premise:
laptop access is optional, and plan 02 acceptance uses the existing in-cluster
CLI. Q-18's earlier approval-route prompt was withdrawn by the coordinator after
Tom corrected its OPERATOR-only premise (D-70). No route was selected. Future
approval questions must name a concrete new capability or workflow before asking;
this old prompt blocks neither parity nor keeper provisioning. Each live question
blocks only the step it names.

| Id | Question | Options (recommended first) | Resolution |
|---|---|---|---|
| Q-01 | Do we write the pod-and-volume layer ourselves or adopt agent-sandbox? | **A. Build** a small operator owning pods and PVCs, shaped like agent-sandbox's `Sandbox`: more code we own, and the "upgrades never kill sessions" guarantee lives in code we test. **B. Adopt** kubernetes-sigs/agent-sandbox for pods and volumes, build the rest on top: less code and warm pools, but a third-party controller with pod and PVC write access to re-verify on every upgrade. **C. Adopt Coder**: a large system (coderd, Postgres, Terraform templates, its own UI) that still solves none of the credential, Remote Control or rescue problems. | **Ruling, Tom 2026-10-06: A, build.** A small operator modelled on agent-sandbox. Section 9. |
| Q-02 | Which language for the operator and the CLI? | **A. Go**: the standard operator toolkit (controller-runtime, envtest, leader election, CRD generation) and one static `agent-run` binary for laptop, pod and CI; a new language among Tom's repos. **B. TypeScript**: Tom's main app language, but thin operator libraries, and the CLI needs Node wherever it runs. **C. Python (kopf)**: quick to write, less proven for long-lived controllers, and the CLI needs Python. | **Ruling, Tom 2026-10-06: A, Go**, for the operator (and the broker, which is the same binary), agentd, and a static `agent-run`. |
| Q-03 | When the image or config changes, what happens to running sessions? | **A. Drain on idle, then resume**: sessions pick up new versions within hours, conversations continue, a busy turn is never cut. **B. New sessions only**: zero interruptions, but an old session can run stale tools for days until it is reaped. **C. Only on explicit `agent-run restart`**: nothing moves unless someone asks, so the fleet drifts. | **Ruling, Tom 2026-10-06: A, drain on idle, then resume the conversation on the new version.** Section 5.2. The same rule moves tool pods to a new pool spec (8.1). |
| Q-04 | How big is a session by default, and how big may the fleet get? | **A. Classes S/M/L, default M (4 CPU / 8Gi limit), fleet cap 48 CPU of limits and 20 pods** (12 M sessions, or 16 with a mix such as 8 M + 8 S): today's 13 to 16 sessions fit with idle coordinators as S, and the workers keep a third of their CPU even if every agent pegs. **B. Default M, cap 96 CPU of limits and 40 pods**: room for 24 M sessions, but a fully busy fleet can take every worker core. **C. Per-pod limits only, no fleet cap**: no quota errors, and no ceiling on total agent load. | **Ruling, Tom 2026-10-06: the fleet cap is rejected.** "The pods should have requests and limits and kubernetes should handle scheduling so the cluster can grow without us having to tune how the dispatcher allocates resources." Size classes stay as presets for requests and limits, default M, with the low PriorityClass; no ResourceQuota and no allocation logic in the operator (D-21, 7.3). He added GPU access for local LLMs (8.2, 8.3) and tool pods on other nodes (8.1) to the scope. |
| Q-05 | Where do repos, worktrees and agent state live? | **A. A ceph-block volume per session plus one small shared CephFS volume** (memory, rescue bundles, logs): fast builds, no shared locks or credentials, little load on the CephFS MDS. **B. One shared CephFS home for every pod** (closest to v1): nothing moves, but pid-bound locks and the Max credential are shared across pods, and installs load the MDS that zigbee2mqtt and zwave use. **C. A volume per session, nothing shared**: simplest, but Claude's memory stops being shared and rescue bundles die with the volume. | **Ruling, Tom 2026-10-06: A, and agents may also use gasha01** (the Proxmox Ceph through ceph-csi-rbd). Session volumes go on `gasha01-rbd`, the shared volume stays on the in-cluster CephFS (D-22, 6.6). |
| Q-06 | May GPU tool pods run on the control-plane nodes that carry GPUs? | **A. Yes, GPU tool and LLM pods only, capped at 2 CPU and 16Gi, low priority, never preempting**: agents get the idle talosm05 A2000 and spare VRAM on talosm01 and talosm03 now; a pod capped at 2 CPU cannot starve a 20-core master (the 2026-10-05 incident took 18 cores). **B. No, workers only**: masters never run agent work; agent GPU work waits for VRAM on talosw01 (about 7 GiB free beside the household model) or for more worker GPUs. **C. Only on masters Tom marks with a lend label in git**: control per node, but one more label to keep in step with the hardware. | **Ruling, Tom 2026-10-06: none of the static options; allocate dynamically.** "Allocated GPU resources which can be dynamically adjusted. Will depend on what other workloads we need VRAM for. Can also run larger models on satellite workers like something on my 128Gb shared memory m5 MacBook, or my 5090 or 4090 PCs." Every in-cluster card, control-plane ones included, gets an agent budget that grows and shrinks with household demand (D-34); GPU pods on control-plane nodes keep the 2 CPU / 16Gi cap (D-31); larger models run on satellite workers (D-35). |
| Q-07 | Do the root-equivalent credentials (the Proxmox operator token and the hw-ssh key) stay in every session pod, now that pods get open web egress? | **A. Move them behind the broker**: the Proxmox read token stays in the baseline; the operator token and an hw-ssh certificate (short-lived, from the keeper's SSH CA) come by credential grant; a page that tricks an agent can no longer take a root-equivalent key, and a standing policy can approve named repos so routine use does not ping Tom. **B. Keep them in profile `full`, as v1**: no change in habits, but any web page that tricks an agent can send a key that is root on all five Proxmox hosts anywhere. **C. Keep them, and keep v1's default-deny allowlist for pods that hold them**: safe, but those sessions keep today's web problem. | **Ruling, Tom 2026-10-06: A.** The Proxmox operator token and the hw-ssh key move behind the broker as short-lived credential grants and are not mounted in any session pod (6.10, 6.12). |
| Q-08 | How does every household pod get a CPU request, so a saturated worker cannot starve it? | **A. Kyverno generates a LimitRange with a small default CPU request (50m) in every namespace except the system ones**: no pod is BestEffort again, new apps included, with no per-app work; existing pods change at their next restart, and the scheduler counts a little more requested CPU. **B. Add CPU requests app by app in haynes-ops, with a Kyverno audit rule that flags BestEffort pods**: each request is sized to the app, but it is slow, and the gap reopens whenever an app lands without one. **C. Leave household pods as they are**: nothing changes for the house, but with no fleet cap a busy fleet can saturate a worker and starve its BestEffort pods, as on 2026-10-05. | **Ruling, Tom 2026-10-06: A.** A Kyverno-generated LimitRange with a 50m default CPU request in every non-system namespace, done in haynes-ops as a cluster-wide v1 fix (haynes-ops #3406, live 2026-10-06). Referenced here, not designed again (7.3). |
| Q-09 | Which household GPU apps may lend their burst VRAM to agents while they are idle? | **A. Only batch apps (ComfyUI, Immich ML); the voice stack and Ollama never lend**: agents get several more GiB on talosm03 and talosw01 when those apps are idle; the first render or Immich job after a lend may wait up to about two minutes, or fail once and be retried. **B. None; every declared burst is always reserved**: the house never waits; agents get only what no household app could ever use (talosm05's A2000, a few GiB elsewhere) plus the satellites. **C. All, Ollama and the voice stack included**: the largest agent share, but a voice or chat request can stall for up to a minute while agents release VRAM. | **Ruling, Tom 2026-10-06: B, none.** "None but I bring online more GPUs in cluster". No household app lends burst VRAM to agents; agents get only what is left above every household app's full reservation, and their share grows as GPUs are added, picked up automatically (D-34). |
| Q-10 | When may agents use Tom's satellite machines? | **A. Only while they are awake and Tom is not using them, by the owner-first rules; never woken**: no surprise fan noise or power use; satellites serve mainly when Tom leaves them on. **B. As A, and the operator may wake the 5090 and 4090 PCs with Wake-on-LAN overnight (01:00 to 07:00) when leases are queued**: overnight agent runs get the fast cards, and the PCs wake and run at night; the Mac is never woken. **C. Only when Tom switches a machine to lend himself**: full control, but the machines sit unused unless he remembers. | **Ruling, Tom 2026-10-06: A.** Satellites are used only while they are awake and Tom is not using them; they are never woken (8.4). |
| Q-11 | Which link that survives pod restarts did you mean, and what belongs in a front end? (R-02 section 9) | **A. The Codex computer `dev-env-574bdc9844-jhvfs` in the ChatGPT app**: survives because its enrolment is on the PVC; in v2 the codex hub keeps it; no front-end work. **B. A claude.ai/code session link**: each session has its own, bound to the account; the operator shows every session's link. **C. `dev-env.haynesops.com` (code-server)**: stable through DNS; the workbench keeps one host. | **Ruling, Tom 2026-10-06: the Claude Code auth**, the Max `/login` on the PVC that survives restarts, "something we just need baked into the front end". The keeper is its sole owner and session pods get access tokens only (D-11). The monthly renewal becomes a page in the console behind Authentik, replacing the chat relay; the same console lists every session's link and status with an archive button (D-37). Codex's enrolment also survives restarts but works differently: the codex hub keeps its single enrolment on its own volume (D-12). |
| Q-12 | Branch protection on `main` of this private repo. Ask only if GitHub says the "Protect Main" ruleset will not be enforced on Tom's plan (KICKOFF, Tom's settings item 1). | **A. GitHub Pro on Tom's account**: the ruleset is enforced as on hass-sandbox, so `CI - Success` really gates every merge, at a monthly cost. **B. Make the repo public**: enforcement is free, but the saga and code become public (they hold no secrets; haynes-ops already is public). **C. Convention only**: no cost and no change, but nothing stops a red merge or a direct push to `main`. | **Ruling, Tom 2026-10-07: B, the repo is public.** He made it public himself, before the question was asked: "I made dev-env public so I can go to bed but make sure it's good and safe". The trigger was GitHub Actions billing, which stopped CI on the private repo. The same day an agent checked the full history and every PR ref for secrets (none found), gated the `@claude` workflow on the commenter's association, and added the MIT `LICENSE` and `images/THIRD_PARTY.md`. A public repo gets the ruleset enforced at no cost, so the "Protect Main" ruleset is free to create: part 3 of the [laptop handoff](../../../handoffs/2026-10-06-tom-laptop-settings.md), done 2026-10-07 (the ruleset is live). |
| Q-13 | How does the cluster pull the new `ghcr.io/thaynes43/dev-env-operator` package? (B3) | **A. Make the package public**: the cluster pulls it anonymously, like `ghcr.io/thaynes43/dev-env` and every other image today; anyone can pull a binary that holds no secrets. **B. Keep it private, with an image pull secret**: the binary stays private, but a `read:packages` token in 1Password and an ExternalSecret become one more credential to rotate, and a lapsed one stops operator pods from starting. | **Ruling, Tom 2026-10-06: A, public.** "Public package write a prompt for an agent on my laptop to flip it". GitHub has no API for package visibility, so a laptop agent flips it in the browser after B3's first publish: [part 2 of the laptop handoff](../../../handoffs/2026-10-06-tom-laptop-settings.md). Until then the package is private and the HelmRelease cannot pull it. Blocks deploying the operator (plan 01's HelmRelease) until the flip. Done: the package allowed an anonymous pull on 2026-10-07, and 8.9 runs from it. |
| Q-14 | How does release-please open release PRs that CI checks? A PR opened with the workflow's `GITHUB_TOKEN` starts no workflows, so `CI - Success` never reports on it. (B4) | **A. A GitHub App key as a repo secret** (a small App with contents and pull-request write on this repo only): release PRs run CI like any PR; one more secret, which only Tom can add. **B. haynes-dev-bot closes and reopens each release PR** from the pod (App tokens do start workflows): no new secret, but every release needs an agent step, and a forgotten one leaves the release PR stuck. **C. No release-please; tag releases by hand**: nothing to set up, but versioning (section 10) becomes manual and inconsistent. | **Ruling, Tom 2026-10-06: A, a GitHub App key secret.** "GitHub App key secret (Recommended)". B4 uses the repo variable `RELEASE_APP_ID` and the repo secret `RELEASE_APP_PRIVATE_KEY`, read by `actions/create-github-app-token`. Refinement of the option text: the App also needs Issues read and write, besides Contents and Pull requests write, because release-please creates its `autorelease:` labels. Tom or his laptop agent adds both ([part 1 of the laptop handoff](../../../handoffs/2026-10-06-tom-laptop-settings.md)). Blocks B4's release-please part until the secret exists. |
| Q-15 | How does a Proxmox credential grant get its short-lived token? Plan 07 step 8's first check failed on 2026-10-07: the operator token (`dev-env@pve!operator`, PVE 8.4.16) cannot mint an expiring token for its own user. Proxmox answered 403 to both the list and the create of `/access/users/dev-env@pve/token`, so Q-07's mint "from the operator token" does not work. Confirmed: `dev-env@pve` holds `DevEnvOperator` and `PVEAuditor` on `/`, and hw-ssh's `dev-env` user may run `sudo pvesh` as root on every Proxmox node. | **A. The keeper mints it over SSH**: with a certificate from its own SSH CA (the one hw-ssh grants use), it runs `sudo pvesh create /access/users/dev-env@pve/token/<grant> --expire <end> --privsep 0` on a Proxmox node, so the token carries `dev-env@pve`'s operator role and dies at the grant's end, and it deletes the token at expiry. No new Proxmox identity, and the long-lived operator token is not needed by v2 at all. The keeper gains egress to the Proxmox nodes on port 22, and Proxmox grants depend on the SSH CA. **B. A dedicated minting user**: `dev-env-minter@pve` with a password and `User.Modify` on `/access/users/dev-env@pve`; the keeper logs in for a ticket and mints over the API. One more Proxmox identity able to make operator tokens, a password in 1Password, and Tom creates the user and its ACL. **C. No Proxmox credential grants**: Proxmox writes go through hw-ssh certificates and `sudo qm` or `sudo pvesh` on a node. Simplest, but the `pve` CLI's operator tier stops working in v2 sessions and its runbook steps move to the SSH path. | **Ruling, Tom 2026-10-07: A, the keeper mints over SSH.** "Keeper mints over SSH (Recommended)". The keeper, with a certificate from its own SSH CA, runs `sudo pvesh create /access/users/dev-env@pve/token/<grant> --expire <end> --privsep 0` on a Proxmox node and deletes the token when the grant ends. No new Proxmox user is made, and v2 never holds the long-lived operator token. The keeper needs egress on port 22 to the Proxmox nodes, and the nodes trust the keeper's SSH CA (plan 07 H5). Unblocks plan 07 step 8. |
| Q-16 | How should the approval authority be protected from agent access before plan 07 step 6 is enabled? Verified 2026-10-08: the guard protects Traefik ServiceAccounts, but not Authentik's server and outpost pods (`network/default`), its worker, or the shared `database/postgres16` state, so agents can change identity or login evidence through exec, workloads, blueprint ConfigMaps and routing objects. D-19's accepted trade-off therefore reaches the authority D-26 needs to trust. | As first drafted (closed PR #90), all ruled out by the Resolution: **A (was recommended). Protect the existing authority as enforcing infrastructure:** deny agents access to Authentik, its outposts, Traefik routing and `postgres16` through exec/attach, mutable workloads and configuration, routes and volumes; agents would lose operations on shared `postgres16`, and Tom would do them himself. **B. Isolate Authentik and its approval state** in enforcing namespaces with a dedicated database: a migration and a larger deployment first. **C. Defer human approval:** standing GrantPolicies only, console disabled. Costs no parity, and is the state until approvals ship. The approval surface is now the next design spike (issue #91): **(a)** an approver Remote Control session in a guarded pod, not in bypass mode and with a minimal toolset, whose permission prompts or AskUserQuestion answers reach Tom's phone, with a managed hook forwarding the recorded answer to the broker; **(b)** asking in the requesting session, which the agent can forge, so a soft gate only; **(c)** the coordinator session relays the request, also soft, and needing no new infrastructure. The spike records its own Q-NN. | **Ruled 2026-10-08 (Tom, from his phone).** His answers, quoted exactly: (1) "Agents handle all renovate upgrades and maintenance of the cluster via Haynes-ops we need to be extremely careful that we don't add guardrails I'll have to later peel back to reach parity with today's capabilities." (2) "The agents often have to wire new apps up to aithentik by creating or changing providers and applications." (3) "I am open to advanced security but I must be able to grant permission from my phone." (4) "There's some friction in getting a pushover then opening a website unless that website replaces Claude code app which is what I use today for both prompts : chat and approvals. Splitting it into two apps seems risky". The ruling: **Parity first.** No new guard cuts what agents do today: no Authentik, outpost, Traefik or postgres16 lockdown, no git review gate and no CODEOWNERS gate. Agents keep self-merging haynes-ops PRs, blueprint app wiring included. **Standing grants cover parity.** Auto-approved, short-lived grants must cover everything a v1 agent does today: the OPERATOR kube tier, Proxmox through the keeper's SSH minting (Q-15) and hw-ssh. Any gap blocks the cutover. **Human approval gates only capabilities beyond today's**, such as secret reads and break-glass above the OPERATOR tier. They stay unavailable until it ships, which costs no parity. **Approvals happen inside the Claude Code app**, not Pushover plus a web page; the surface is the next design spike. **Accepted residual risk:** Flux reconciles every Kustomization as cluster-admin and agents self-merge, so any agent can already change anything through git. A restricted Flux lane is a future option that only counts if it keeps full parity. The plan 07 build takes the D-NN. **Coordinator correction, later 2026-10-08 (D-70):** the OPERATOR-only examples above omit accepted Headlamp cluster-admin access. Those operations are existing reachable powers, with Tom's live directive still required for the Headlamp task or access scope. This factual correction is appended to the original ruling; it is not a new owner ruling or blanket standing admin authorization. |
| Q-17 | Does Tom's laptop already have a working admin kubeconfig for the main cluster? D-05 requires it for the external CLI path; the cluster's human ServiceAccount, CA ConfigMap and operator Service already exist, but the laptop configuration has not been checked. | **A. Use an existing admin context (was recommended):** verify its context and operator Service read locally, then use it for the external check. No new cluster identity. **B. Set up laptop cluster access first:** Tom or his laptop agent configures an admin kubeconfig through the existing owner access path. No credential values are sent to this chat or committed. | **Withdrawn 2026-10-08: Tom corrected the premise.** He would use a CLI such as `agent-run`, ask agents to start sessions, or consider a web UI for session management. Neither prerequisite option was chosen. No laptop setup or test blocks plan 02; acceptance uses the existing in-cluster CLI and agent-created sessions. D-68 remains an optional external path, with no claim of a real external-machine acceptance run. A web UI is an option, not an instruction to build one now. Q-16's approval and parity rulings remain in force. |
| Q-18 | Which approval route should plan 07 pursue for capabilities beyond today's v1 tier? [R-03](../research/R-03-claude-code-approvals.md) verified hook schemas and managed permission controls, but no route yet proves an isolated phone decision. Ordinary relays are forgeable; guarded execution still needs phone, complete authority, shared OAuth and parity tests. | **A. Staged guarded approver (recommended):** pursue a separate Claude Code control workload after plan 03's keeper-owned login and Remote Control core. Additional human-gated capabilities stay disabled until phone/receipt/isolation tests pass without reducing parity. **B. Coordinator soft gate:** use a Claude Code coordinator relay with explicit acceptance that its agent can forge the answer; less infrastructure, no independent human-provenance boundary. **C. Standing grants only for now:** finish parity and SSH minting, and defer the human path; capabilities beyond today's tier remain unavailable. | **Earlier prompt withdrawn by the coordinator, 2026-10-08, after Tom's baseline correction.** No route or blanket direct cluster-admin grant is selected. Preserve effective parity and existing owner rules. The withdrawal does not mean Tom chose to defer approvals; it removes a question built on an incomplete baseline. Parity and keeper provisioning continue. |
| Q-19 | Can Tom provision the fresh keeper SSH CA in the agreed 1Password location, or does he need generation instructions? This is the first owner step already required by the work order and D-69, not a new approval of Q-15 A. | **A. Provision and confirm saved (recommended):** fresh unencrypted Ed25519 OpenSSH CA in vault `HaynesKube`, item `dev-env-ssh-ca`, fields `SSH_CA_PRIVATE_KEY_B64` (base64 private-key file) and `SSH_CA_PUBLIC_KEY` (public-key line). **B. Request generation instructions:** walk through that same owner step. Never send values to the coordinator chat. | **Complete by owner confirmation, 2026-10-08 America/New_York.** After receiving instructions, Tom confirmed both CA fields saved. D-72 corrects the originally proposed item to existing `HaynesKube/dev-env`. No values were sent to or read by the coordinator; format and delivery validation are still pending. Do not ask to generate/store the CA again. Keeper minting remains disabled. Node trust and activation are subsequent steps. |
| Q-20 | Which app should register the initially proposed v1 project folders? | The earlier Codex-only/both/Claude-only choice was premature; it assumed an app choice before the management workflows were drawn. | **Superseded by Tom's explicit R2 on 2026-10-09:** both Claude Code and Codex use one project concept. The supplied baseline is `~/codex`; R7 adds multiple remote pod links sharing workspace files. The primary management surface remains under workflow review. No answer to the old options is required; this is not an owner deferral. See D-74. |
| Q-21 | Accept [ADR-002](../adrs/002-shared-project-workspaces.md): shared project/task files with private agent homes, two Codex remote hosts and explicit writer transfer, starting with a bounded trial of existing CephFS? | **A. Accept design and bounded trial (recommended):** test household impact, real client/preflight behavior, locking and recovery before normal rollout. **B. Keep the shared/private topology but design external RWX first:** additional storage setup to keep workspace IO off in-cluster disks. **C. Refine the user workflows before choosing:** preserve the current topology while reviewing the proposal. | **Accepted by Tom through the structured native prompt, 2026-10-09 America/New_York:** "Accept ADR-002 and the bounded CephFS trial (Recommended)". D-75 records the ruling. ADR-002 supersedes the affected architecture decisions; bounded trial first, normal rollout gated on acceptance. No v1 restart/cutover is included. Phone push remains unverified; receipt of the owner answer does not establish its device. Keeper projection and owner node trust are separate steps. |
| Q-22 | Who performs the prepared keeper CA node-trust step? The reset work order explicitly assigns it to Tom unless he delegates; the reviewed guide preserves the existing account/key and minting stays off. | **A. Tom installs using the reviewed guide (recommended):** use the retained public key locally on each node and report completion only. **B. Delegate trust installation to Codex:** prepare and verify an execution path using only the public CA, preserve existing keys and confirm read-only access; no private CA delivery to v1 or sessions and no minting activation. | **Delegated by Tom through the structured native prompt, 2026-10-09 America/New_York:** "Delegate the trust installation to Codex". D-76 records the scope. Prepare/review a public-key-only delivery path and guarded updates, verify v1 access per node, and clean temporary delivery resources. No private CA delivery, sudo/sshd edits, node restart, PVE token mint or enable flag is included. Workspace trial proceeds independently. Phone push remains unverified. |
| Q-23 | When must stalled work stop attempts and ask Tom for help? | **A. 30 minutes without progress or 3 failed attempts (recommended). B. 15 minutes or 2 failed attempts. C. 60 minutes or 3 failed attempts.** Counters carry across agents and pods. | **Accepted through the structured native prompt, 2026-10-09 America/New_York:** "60 minutes without progress or 3 failed attempts at the same blocker". D-84 records the stop, evidence, ownership, one-question escalation and bounded continuation contract. Required for the first owner test; enforcement and phone delivery remain unbuilt. |

## 16. Decisions settled in this design

| Id | Decision | Section |
|---|---|---|
| D-01 | The operator is control plane only | 3.1 |
| D-02 | Namespaces `dev-env-system`, `dev-agents` and `dev-tools` (revised 2026-10-06: `dev-tools` added) | 3.1 |
| D-03 | Sessions own their pods and volumes; CRDs never pruned | 3.2 |
| D-04 | Session templates are GitOps data; revision = hash | 3.3 |
| D-05 | API auth by ServiceAccount token and TokenReview; laptop by minted token | 3.4 |
| D-06 | `agent-run` is one static binary with v1's verbs | 3.5 |
| D-07 | `tini` is PID 1 | 3.6 |
| D-08 | Operator to pod by exec, pod to operator by heartbeat | 3.6 |
| D-09 | Lifecycle timers | 4.3 |
| D-10 | Rescue before reap; bundles in-cluster; never pushed | 4.4 |
| D-11 | Keeper is the sole owner of the one Max login (absorbing v1's two); pods get access tokens that agentd merges into a writable file; coordinator host only if S-1 fails (revised 2026-10-06). S-1 passed on 2026-10-06, so the build takes the target | 6.2 |
| D-12 | Earlier Codex hub/auth/exec-server stages; multiple-host target updated by D-74 | 6.3 |
| D-13 | Keeper mints the gh token into a Secret | 6.4 |
| D-14 | MCP registration per pod | 6.5 |
| D-15 | Fresh partial clone per session, v1 paths | 6.6 |
| D-16 | Three messaging tiers | 6.8 |
| D-17 | `Activity` resource via the API | 6.9 |
| D-18 | Profiles name Secrets, egress tier and standing grants: `full`, `dev`, and `ops` for summoned sessions (revised 2026-10-06) | 6.10 |
| D-19 | Historical field-level guard and identity restrictions; D-70 supersedes its full-parity claim wherever it blocks accepted Headlamp, stronger-identity exec or runtime maintenance. Those remain R-04 restoration requirements. | 6.11 |
| D-20 | Sessions on workers only, GPU nodes avoided by label, low priority that never preempts (revised 2026-10-06) | 7.1 |
| D-21 | Capacity is the scheduler's: requests and limits, no fleet quota, Pending is the queue; household pods need CPU requests (Q-08) | 7.3 |
| D-22 | Session volumes and tool workspaces on `gasha01-rbd`; the shared RWX volume on Rook CephFS; model files on gasha01 NFS | 6.6 |
| D-23 | No approval prompts inside a session pod; the platform is the boundary | 6.12 |
| D-24 | Egress tiers: web baseline (not for `ops`), platform baseline, ops tier for `ops`, controlled by grant; baseline as clusterwide policies; Cilium and Hubble, no proxy | 6.10 |
| D-25 | Access broker: `AccessGrant` and `GrantPolicy`, a separate Deployment, an identity per kube grant, a CNP per egress grant | 6.12 |
| D-26 | Original Pushover/web approval design superseded by Q-16; approvals belong inside Claude Code. R-03 is the docs-only spike; D-70 withdraws Q-18's earlier prompt, no human path selected or enabled. | 6.12 |
| D-27 | Historical restricted break-glass proposal; its claimed full Headlamp parity is superseded by Q-16/D-70 | 6.12 |
| D-28 | `ToolPool` and `ToolSession` in `dev-tools`: on demand, scale to zero | 8.1 |
| D-29 | Tools reach agents through agentd's loopback MCP gateway with cached manifests | 8.1 |
| D-30 | GPU capacity counted in VRAM units through the device plugin, by household and agents alike | 8.2 |
| D-31 | Household first: agents never preempt; the scheduler queues GPU claims; control-plane GPUs usable within a 2 CPU / 16Gi cap (revised 2026-10-06) | 8.2 |
| D-32 | LLM pools name a model and ordered backends (household, cluster, satellite); leases grant access; agentd routes each request (revised 2026-10-06) | 8.3 |
| D-33 | Local-model agents run opencode in ordinary session pods | 6.13 |
| D-34 | A VRAM budget per card: agents get only what is left above every household app's full reservation (floor + burst), nothing is lent; new cards join automatically; reserve pods at -1 carry the reservation to the scheduler; only the budgeter un-gates agent GPU pods; graceful reclaim from agents, including agent against agent; a per-node guard protects the house without the operator (revised 2026-10-06) | 8.2 |
| D-35 | Satellite inference workers on Tom's own machines, owner first, reached by lease token over the LAN | 8.4 |
| D-36 | Summoning is a first-class API use, authorized per caller by a `CallerPolicy`: kinds, names, idempotency, plan-only credentials, verified links, outcomes, lanes, storm limits, watchdogs, retention, cost records (V-01 to V-17) | 3.7 |
| D-37 | Planned management console for sessions, links, archive, login renewal and Codex status. Q-16 removes its approval page; R-03/Q-18 propose the Remote Control core/UI dependency split. | 3.8 |
| D-38 | The keeper is its own binary, `dev-env-keeper`, in the operator image; the broker stays a mode of the operator binary | 3.1 |
| D-39 | The AgentSession schema enforces the per-session rules as CEL; spec is immutable after create except `operatingMode` and `lifecycle`; per-caller rules stay in CallerPolicy's schema | 3.3 |
| D-40 | agentd reads its session from `AGENTD_SESSION` (JSON, `internal/agentd/protocol`); pod settings default to v1's paths; the `dev-init.sh` port links Playwright browsers and seeds onboarding and trust | 3.6 |
| D-41 | agentd's heartbeat: `POST /v1/sessions/{name}/heartbeat` with the pod's projected token, every 60 s and on a task's end; `agentd ctl status` prints the same status | 3.6 |
| D-42 | A task runs once per volume, under `agentd run-agent` in tmux session `agent`, prompt on stdin, stream-json kept, timeout and turn cap enforced, the pod's SIGTERM forwarded to the CLI | 3.6 |
| D-43 | `agentd ctl rescue` keeps v1's rules but commits through a copy of the index, leaving the worktree as it was, and prints the refs origin lacks for step 5's bundle | 3.6 |
| D-44 | The operator builds one bare pod and one volume per session from `dev-env-templates` (strict format, revision = hash of the parsed content), places it per D-20 in code, and never updates or deletes either; no probes, 60 s grace, `Outdated` reported for plan 04 | 3.6 |
| D-45 | Deleting an `AgentSession` is a reap: a finalizer on the session and its volume holds both until rescue; one guarded function deletes pods (Draining, or Suspended after rescue); `RemovalBlocked` reports the wait *2026-11-10 (ADR-020, DESIGN-061):* a private task Session's HOME and Session are deleted by the task clean-up's guarded path; a finished one is deleted by the operator itself once its record is Expired | 5.1 |
| D-46 | The `/v1` API of plan 01: HTTPS on 8443 on every replica; TokenReview per request; callers by class (human, client, session; the v1 pod a client until cutover); create checks what only the API knows and leaves the schema and agentd their own rules; idempotency by label per parent; children bounded by count, depth and the parent's profile (a workbench session's child excepted since 2026-11-09, OP502); reap is a delete held by the rescue finalizer; heartbeat merged into `status.agent` | 3.4 |
| D-47 | The `dev-agents` CPU and memory ceiling is a Kyverno policy, not a LimitRange, because a LimitRange fills every unset limit with its default, so the "no CPU limit" rule could never fire | 7.2 |
| D-48 | `agentd ctl rescue` writes one bundle per clone of its unpushed refs, thin against `origin/HEAD`, to `rescue/<session>/<stamp>/` on the shared volume with `manifest.json` last; it checks each bundle there before it reports `ok`; `--stop-agent` stops the CLI first | 3.6 |
| D-49 | The session config: four ConfigMaps in `dev-agents` built from v2 copies of v1's files, with a new `CLAUDE.md` for a session pod; `requirements.toml` keeps v1's floor, in its own ConfigMap at `/etc/codex` in every pod; `bashrc.sh` exports no `GH_TOKEN` | 3.6 |
| D-50 | `agent-run` v2 of plan 01: `-p`, `list`, `show`, `reap` and `fleet`; v1's defaults and checks before a create, with the API's effort table moved to `apiv1`; a new idempotency key per run, kept across retries; it waits for the pod and prints the scheduler's reason; the API found from flags, `DEV_ENV_API_*`, the session pod's settings, or a token minted for the pod's own ServiceAccount; exit codes 0 to 5 | 3.5 |
| D-51 | The operator rescues by exec (`agentd ctl rescue --stop-agent`) before a suspend deletes a pod that ran, writes the verdict to `status.rescue` first, marks it superseded when the session asks for its pod again, and archives only a reaped session's volume after a verified rescue of its last pod | 4.4 |
| D-52 | The minimal keeper: the haynes-dev-bot token minted v1's way from an App directory read at every mint, merged into `dev-env-gh-token` by one patch, every 40 minutes or two thirds of its life, retried from 10 s to 5 minutes with jitter; one replica behind a Lease (not a fence: plans 03 and 04 fence each refresh); Secrets `patch` only; ready while its token lives; nothing secret logged | 6.4 |
| D-53 | The agent image is built from `images/agent/Dockerfile` (v1's plus tini, agentd, agent-run, baked Codex and kubectl-cnpg, pve and hw-ssh; no code-server), smoke-tested in CI on every PR that touches it, and published as `dev-env:2.x.y` only, from a `v2.x.y` release tag by `publish-agent.yml`, signed keyless; the paired haynes-ops Kyverno change trusts that workflow on `refs/tags/v2.*` | 3.6 |
| D-54 | `AccessGrant` lives in `dev-agents`, `GrantPolicy` in `dev-env-system`; a grant's name is its ServiceAccount, bindings and policy; spec immutable but a one-way `release`; status the broker's only; TTL 10 m to the type's longest; in-cluster egress by endpoint, never by name | 6.12 |
| D-55 | A volume that needs a rescue and has no pod gets a hold pod: the session's pod running `agentd hold` at size S, with no agent credentials; common mounts and the profile mount at `/creds` remain for the rescue's Git credential helper; other profile mounts are omitted; the operator rescues in it, keeps it and retries every 15 minutes while the rescue fails, and archives once it passes; a volume with nothing but an empty `lost+found` is a valid rescue (`VolumeEmpty`) *2026-11-10 (DESIGN-061):* the task clean-up's hold pod runs the rescue with `--strict-home`; a refusal removes it and keeps the HOME, tried again daily | 4.4 |
| D-56 | `/v1/grants` of plan 07 step 2: only a session requests, for its own pod, with the requester from its token; every caller reads; each type's own fields; TTL 30 m for break-glass and 1 h otherwise; identical pending or active requests merge; at most 3 pending per session, per replica; release by `spec.release`; an approval link from `--grant-approval-url` | 6.12 |
| D-57 | The page on `RescueFailed` is a Prometheus alert: the operator serves `dev_env_session_rescue_failed` and `dev_env_sessions` from its cache at scrape time; haynes-ops' `DevEnvRescueFailed` (critical, 20 minutes) pages Tom through Alertmanager, and `DevEnvOperatorMetricsAbsent` pages when the series vanish. *2026-11-10 (DESIGN-061):* a task clean-up refusal is not in that series | 4.4 |
| D-58 | Local sessions run Claude's TUI in tmux on the static token; every later boot resumes the first launch's conversation in the TUI (`claude --resume`), so a task's prompt still runs once; run-agent gives a TUI the pane's terminal and records its pid and exit; render seeds `skipDangerousModePermissionPrompt`; `ctl prepare-restart`; `agent-run --local`, and `attach` and `detach` through `kubectl exec` for Tom only | 3.6 |
| D-59 | Idle detection: agentd reports Claude's own status (`busy`, `idle`, `waiting`) for a TUI and `lastActivity`, the newest of the task's log, Claude's last status change, an attached tmux client (now) and v1's `wt_busy` worktree signals (walked at most every 5 minutes, within 20 seconds and 200,000 entries, else now); the operator's timers judge the window | 4.2 |
| D-60 | Suspend and resume are `POST /v1/sessions/{name}/suspend` and `/resume`, which set `spec.operatingMode` and the `suspended-by` annotation; the idle timer sets the same field when an agent that is not busy has had no activity for its window (`spec.lifecycle`, else the templates' optional `lifecycle` block, else D-09); the only spec write the operator makes | 4.3 |
| D-61 | The broker mode of plan 07 step 3, kube and break-glass grants: checks repeated in Go; the policy match in name order, never for break-glass, `dev-env-grant-secrets-read` or profile `ops`; a 30-minute timeout; per grant a ServiceAccount and RoleBindings or one ClusterRoleBinding, labelled with the grant and deleted only by that label; a token not bound to the pod (the API server refuses it), lasting until `expiresAt` and at least 600 s, minted only for a new pod UID; deleting the ServiceAccount revokes; ended grants kept 90 days; `Decide`, `Notifier` and `Installer` as the seams of steps 4 and 6 | 6.12 |
| D-62 | A suspended session's volume is archived at `status.suspendedAt` plus `archiveAfter` (spec, templates, else 168h), through the reap's archive path with a hold pod when no valid rescue exists; the session stays Archived (`status.archivedAt`), is never resumed, and goes when reaped *2026-11-10 (ADR-020):* a task Session follows DESIGN-061 instead: 168h after its recorded end, then deleted | 4.4 |
| D-63 | Installing kube grants through exec with a stdin-only token, a memory-backed grants volume, private atomic files and a kubeconfig with baseline and grant contexts; installation follows the session pod UID, never a pod restart; three missing-volume failures revoke the grant | 6.12 |
| D-64 | One scoped CiliumNetworkPolicy per egress grant, separate FQDN/CIDR/endpoint rules with requested ports, source excluding hold pods; verified ownership and UID-precondition revoke; a separate operator expiry controller reads policies by name with get/delete-only RBAC and preserves audit records when the broker is unavailable | 6.12 |
| D-65 | Messages and logs run agentd by exec in the session's running pod: `POST /v1/sessions/{name}/messages` → `agentd ctl deliver` (one bracketed paste and Enter into the Claude TUI, `codex queue` for Codex, 409 for a headless task), never retried by agent-run; `GET .../log?tail=N` → `agentd ctl log`; the log is copied to `~/.shared/logs/` | 6.8 |
| D-66 | `Activity` CRD in `dev-env-system`: created only by `POST /v1/activities` with v1's limits enforced (scope required, 45m default, 8h cap, 2h for `cluster`), the declarer from the token, deleted by the operator at expiry; `declare-activity` is agent-run by another name; dev-env-ops reads both v1's files and the CRD | 6.9 |
| D-67 | A `dev-env-shelf` Deployment in `dev-agents` mounts only the shared volume and runs `agentd shelf`; the operator lists (`GET /v1/rescues`) and prunes (leader, every 6 h, `lifecycle.bundleRetention`, never a bundle of a session that still exists, logs too) there by exec; a restore is `POST /v1/sessions` with `restore`, checked and held through the shelf under the prune's lock, and agentd fetches the bundle into `refs/rescued/*` on the first boot; the base defaults to the old session's rescued branch and is never a rescued snapshot (rescue branch or stash) | 4.5 |
| D-68 | Optional external `agent-run` captures one kubeconfig context, reads the pinned CA, mints a short-lived human token in memory and owns a loopback port-forward; TLS checks the operator's service name; cleanup reaps the forward on every exit. Q-17 removes mandatory laptop acceptance. | 3.5 |
| D-69 | Disabled-by-default PVE credential jobs: broker owns approval/grant status; keeper owns pinned SSH minting, bounded private journal and cleanup receipts; typed UID-fenced agentd files preserve pve behavior. Q-15 A; owner CA storage complete by confirmation, CA projection/node trust and real acceptance remain required. | 6.12 |
| D-70 | Effective parity includes accepted Headlamp cluster-admin and GitOps paths. The five proposed extra Kubernetes categories are existing reachable powers; direct grants, expiry and attribution improve the mechanism. Q-18's earlier prompt is withdrawn, with no approval route or blanket direct admin grant selected. | 6.12 |
| D-71 | Tom's target: replace Headlamp with guarded access preserving accepted v1 tasks and owner rules; prove parity and guardrails, migrate callers, then retire Headlamp through GitOps. No approval implementation or blanket standing admin grant is selected. | 6.12 |
| D-72 | Reuse existing `HaynesKube/dev-env` for the fresh keeper CA. Current mappings select explicit fields; a separate keeper-only Secret will select the CA fields. Q-19 storage is owner-confirmed complete; projection, node trust and acceptance remain pending. | 6.12 |
| D-73 | New remote-based branch creation requires a successful clone/refresh and uses a pinned commit. Verify existing clone/path/HEAD identity, warn on changed branch or detached state, preserve WIP/branch recovery, fail when saved-launch workspace and branch are lost, and separate verified historical rescue restore from current remote source. Broader project/client integration remains plan 11. | 6.6 |
| D-74 | Joint Claude/Codex project catalog/rules/freshness, supplied `~/codex` baseline, multiple remote pod links sharing workspace files; revise single-hub/private-Git assumptions with tested ownership, storage and phone delivery. Management surface/backend remain under review. | 6.3/6.6, plan 11 |
| D-75 | Q-21 accepts ADR-002's shared workspace/private runtime topology and the bounded existing-CephFS trial first. Explicitly supersedes affected ADR-001/D-15/D-22/D-12 choices; normal rollout requires acceptance and v1 stays untouched. | 6.6, ADR-002 |
| D-76 | Q-22 delegates reviewed keeper CA node trust to Codex using public-key-only delivery, guarded preservation and v1 access checks; temporary cleanup included, private CA/flags/provider acceptance unchanged. | 6.12 |
| D-77 | Disabled-by-default shared core: explicit template/session opt-in, verified real mounts, shared Git locks, durable task writer identity, owned rescue and no global prune; stopped-executor proof is required before real resume/cleanup. | 6.6, plan 11 |
| D-78 | Disabled keeper-owned fresh Codex login, bounded private durable refresh intent/replacement and ambiguity refusal; access-only atomic host reload, independent private enrollment and actual two-host/refresh gates. | 6.3, plan 04 |
| D-79 | One accepted GitOps catalog, permanent project roots, explicit v2 sync/add route, immutable task rule/map snapshot with provider injection and native repo rules; conservative shared reference repair and actual-client acceptance. | 6.6, docs/shared-project-catalog.md |
| D-80 | Two retained Codex coordinator hosts with read-only shared files, scoped management identity and managed Claude/Codex executors; native threads remain host-local and real link/phone/refresh acceptance is required. | 6.3, docs/codex-coordinator-hosts.md |
| D-81 | Shared task rescue cannot delete private provider homes; UID-bound retained-PVC receipt/detach precedes Session finalization, with no automatic home expiry or destruction. | 6.6, docs/shared-private-home-retention.md |
| D-82 | Disabled fixed model-free project Job, dedicated namespace GET/named-catalog read tier and retained operation home; exact live actor/original deadline, trusted empty-storage initializer and no uncertain replay. | 6.6, docs/project-sync-runner.md |
| D-83 | Default-off private child questions, live direct-parent UID-fenced answers with operator-owned identity/content digest authority, exact native UUID continuation with genuine owned Wait/group-absence receipt and one-use same-writer consumption; local transport acknowledgment only. | 6.8, docs/managed-child-decisions.md |
| D-84 | Q-23: 60 minutes without progress or three failed attempts at the same blocker; durable parent/child budget history, actual stop and preserved ownership, one native phone escalation and explicit bounded continuation. Implementation #154 remains required. | 6.8, requirements/2026-10-09-task-budgets.md |
| D-85 | Owner scope correction: rules/context/coordination shared; repos/worktrees per pod; five outcomes and bounded pilot before full migration. Supersedes mandatory shared Git/RWX and trials; no runtime authority change. | ADR-003, plan 11 |
| D-86 | `agent-run` exit `6` (unconfirmed), amending D-50's codes 0 to 5: a one-shot request (`msg`, `canary create`, a `--once` read) that was sent and got no confirmed answer exits `6` and is not repeated; it exits `5` only when nothing was sent; a 429 to one exits `1` | 3.5 |
| D-87 | ADR-006 corrects ADR-005 (Q-31) after its review: the operator stops a private executor only for a Reaping Session with no owner hold, after a confirmed stop intent, never at the suspended-archive deadline; the archives are not private against v1's OPERATOR tier, the broker or the keeper, so H7 adds an archive guard; the terminal record sits beside `lastExecutor` (`executorTerminal`, with a once-only `executorMissed`); a fifth guard exception, `expiryHoldRemovalAllowed`; every HOME delete attempt re-verifies; copies of user files and unclassified agentd names are not exported | 4.4, 4.5, 5.1 |
| D-88 | Tom 2026-10-27 23:27Z: grants may be approved on the requesting agent's attestation that it obtained user or coordinator approval, only through a GrantPolicy that names `spec.attested`, behind two default-off flags; an unverified claim, not human identity; fail closed on a broker rollback. Amended 2026-10-31 (ADR-013): also maintenance grants from a top-level requester, through an attested policy with an exact `spec.maintenance` scope, behind a third flag that is false in code; the human route runs first and wins while the grant is Pending | 6.12 |
| D-89 | ACCEPTED 2026-10-28 (Tom 01:37:41Z, "Approved."; departs from Q-07's CA certificate; installed in v2.52.0, pilot passed; also cited in README for Q-35): hw-ssh credential grants lease the existing static shared key into the pod, default off, keeper exec of a fixed script into a tmpfs lease dir; Revoked means only "lease removed from the pod"; not revocable, not contained; no entry in the shared proxmox journal; CA certificates are the follow-up | 6.12 |
