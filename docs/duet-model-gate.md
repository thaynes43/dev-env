# Duet model gate

[DESIGN-081 section 6](../.agents/sagas/distributed-dev-env/designs/081-claude-duet-remote-mcp.md#6-identity-and-limits) defines the confined model boundary. This is the deployment checklist for haynes-ops. The source and disposable tests precede approval to install it.

A confined Claude task uses its projected operator-audience pod token. Claude Code reads the file through `apiKeyHelper` and refreshes its cached value after five seconds. Its background model, ordinarily the Haiku choice, is pinned to the session’s admitted model with `ANTHROPIC_DEFAULT_HAIKU_MODEL`. The CLI receives the gate’s HTTPS base URL from the operator, a CA bundle, settings to disable its WebFetch preflight and nonessential traffic, and settings that disable tool search and experimental betas. The network is the enforcement boundary for those client settings. [Claude Code gateway setup](https://code.claude.com/docs/en/llm-gateway-connect) · [Gateway protocol](https://code.claude.com/docs/en/llm-gateway-protocol)

The gate forwards Messages and token-count calls to the Claude Console API. It attaches the workspace key and checks the workspace response header. Each authorization uses the operator’s live pod, session and CallerPolicy reads. Stream authorization is refreshed every five seconds with a three-second operator timeout. Each positive authorization expires after eleven seconds if it cannot be renewed. A stopped pod, suspended session, expired deadline, disabled switch or unavailable authorization closes the stream. The gate emits one JSON audit record per call with the authenticated session, recognized model, HTTP status, token counts and elapsed milliseconds. Caller-supplied attribution headers and user IDs do not reach Anthropic. [Claude API workspace header](https://platform.claude.com/docs/en/manage-claude/workspaces)

## Spend and rate limits

The operator applies dollar caps at UTC midnight and at Monday 00:00 UTC. Each call reserves against both periods at admission. Rates include base input, output, five-minute and one-hour cache writes, and cache reads. The reservation uses the model’s one-million-token input bound at its one-hour cache-write rate, plus the requested maximum output. That means an Opus 5.6 call requesting up to 128,000 output tokens may need $10.56 available, and a Sonnet 5.6 call of that size may need $5.28. The token-count endpoint is free and still consumes request and token capacity. Fast mode, geographic pricing overrides, server tools and unpriced features are refused. The initial price table covers Opus 5.6 and Sonnet 5.6. [Claude API pricing](https://platform.claude.com/docs/en/about-claude/pricing) · [Token counting](https://platform.claude.com/docs/en/build-with-claude/token-counting)

A completed call refunds the difference using reported usage. An incomplete call or unreadable usage keeps its full reservation. Two replicas share the same ledger and its limit of two in-flight calls, 60 starts per minute, and 2,256,000 reserved or recently settled tokens per session. Request bodies are capped at 4 MiB and calls at five minutes. Claude starts, worker starts and resumes check spend before taking capacity. The weekly subscription cutoff is reserved for a future confined Codex lane.

## Haynes-ops prerequisites

- Run the front-door image as a separate `dev-env-system` Deployment with command `/usr/local/bin/dev-env-model-gate`. Use `dev-env-system/dev-env-model-gate` as its dedicated ServiceAccount. Disable automount and project only a pod-bound `dev-env-operator` audience token. Give the account zero Kubernetes RBAC grants. Run non-root with a read-only root, dropped capabilities and RuntimeDefault seccomp. Set CPU and memory limits. Probes can use TCP on 8443.
- Add an internal HTTPS Service and a certificate for its exact DNS name. Use the CA that confined agents already get in `/opt/dev-env/api-ca/ca.crt`, or add the gate issuer to that bundle. Mount the operator API CA in the gate. Mount the TLS certificate and private key with access for the gate’s non-root user.
- Put a workspace-scoped Console developer API key in a Secret mounted only in the gate. Use a dedicated standard-tier workspace with a monthly cap. Set the expected workspace ID. Remove order H’s separate model Secret from the planned rollout.
- Mount the Duet front door’s `enabled.txt` in the gate and in both operator replicas. Use a projected volume mount so updates reach all three workloads. Only the exact value `true` with an optional final newline opens the switch.
- Give the existing operator writer access to read and update the Duet start-ledger ConfigMap `dev-env-system/dev-env-duet-starts`. Seed `data.model-gate` once alongside the start ledger. Keep it through restart and rollback, and configure GitOps to preserve the operator’s live writes.
- Allow gate ingress from confined executor pods only. Give those pods destination-restricted egress to the model gate, operator, DNS, GitHub and Go module proxy where required by DESIGN-081. Deny direct Anthropic, general Internet access and all other gateways. Enforce the named TLS destinations in the egress policy where endpoints share IPs. Give the gate egress to DNS, the operator and `api.anthropic.com:443` only. The gate has no public ingress or Kubernetes API access.
- Qualify the installed agent image with the Claude smoke test before enabling starts. Run disposable network-policy checks for direct API calls and a substituted base URL. Retain the original Meatball deployment and its network policy.

Initial `data.model-gate` for a workspace with no prior gate spend:

```json
{"schema":"dev-env.duet-models.v1","clock":"1970-01-01T00:00:00Z","spend":{"daily":0,"weekly":0},"calls":[]}
```

The gate needs `--enabled-file`, `--api-key-file`, `--workspace-id`, `--tls-cert-file`, `--tls-key-file`, `--operator-url`, `--operator-ca-file` and `--operator-token-file`. Its default HTTPS listen port is 8443. The operator needs `--model-gate-url`, `--model-gate-enabled-file`, `--model-budget-daily-dollars` and `--model-budget-weekly-dollars`. The dollar flags have no defaults. Use the same amounts on every operator replica.

A mismatched workspace response trips the gate and persists a latch in the ledger. Recover by turning off the shared switch, checking the key and workspace binding, and clearing the latch after review while preserving spending and outstanding reservations. Restore the switch only after the corrected configuration is in place.
