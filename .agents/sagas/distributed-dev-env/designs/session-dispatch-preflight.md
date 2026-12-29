# Session dispatch preflight (OP831)

An interactive session is meant to be able to start workers. Before creating
one, agent-run compares its prospective worker's level with the ordinary depth
limit. A level-one caller can create a level-two session, but that session's
worker would be at level three. The CLI warns and requires
`--allow-no-workers` to proceed. An ordinary task still uses the existing
create path. When the caller cannot create at its next level, the operator
still decides the create and returns its existing refusal.

The CLI can read its own level from the existing
`GET /v1/sessions/{name}/raise` response. That response is restricted to the
session itself and raise authorities. It cannot supply the level for every
session the caller may already see with `agent-run show`. A parent may also
have been removed, so the parent name cannot reliably establish the level.

Add an opt-in `dispatch=v1` query to the existing
`GET /v1/sessions/{name}` detail view. Its response includes
`"dispatch":{"level":2,"mayStartSessions":false}` when requested. Use the
existing session depth label and the operator's current raise check,
including the dispatch switch and verified active record. The result
describes depth and dispatch eligibility at read time. Individual creates
still pass all existing admission checks.

Only text `agent-run show` and interactive-create preflight request this
view. Plain details, JSON show (including `--json --once`), lists, usage
export, and create receipts preserve their wire shapes. There is no new
route, write, or authority. When paired with an older operator, text show
reports Unknown and preflight can still use the existing self depth read.
