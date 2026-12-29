# Codex 0.177.3 protocol fixtures

These are the exact `v2/` exports from the user-local `@openai/codex@0.177.3`
binary, generated offline on 2026-12-12 with an empty HOME.

```sh
codex app-server generate-json-schema --experimental --out <scratch>
```

The source is upstream tag `rust-v0.177.3`, commit
`58a34cdec07973026e933ce8ee6d436df11d22b9`. The embedded experimental archive
has SHA-256 `e1bcb9e0dcd6034d2f05b342c34033b10728124f2d1b0d9ef029c668fcc148b0`.
The agent image smoke test compares the installed standalone binary's output
with these bytes. Go tests check the schema hashes and consumed fields.

- `ConfigValueWriteParams.json`
- `ConfigWriteResponse.json`
- `ThreadItemsListParams.json`
- `ThreadItemsListResponse.json`
- `ThreadListParams.json`
- `ThreadListResponse.json`
- `ThreadSetNameParams.json`
- `ThreadSetNameResponse.json`
- `ThreadTurnsListParams.json`
- `ThreadTurnsListResponse.json`

These fixtures describe protocol contracts. Live rollout, model entitlement,
phone pairing and acceptance require separate evidence.
[Upgrade audit](../../../../docs/codex-177-upgrade-audit.md)
