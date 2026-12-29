# Publish from a confined session

Run `agent-run publish --title "PR title" --body-file /path/to/body.md` from
the session's worktree. Commit the changes first. The body file should stay
outside the worktree or in a Git-ignored location. The CLI previews the
committed paths and sends the complete change from the worktree's common
ancestor with origin's default branch. It prints the pull request link and the
commit that the operator published.

The operator takes the repository from the Session's project snapshot. Only
the calling confined session can publish. The operator checks the live
session, coordinator, deadline and CallerPolicy before starting and again
before each branch or pull request write. The branch is `duet/<session>`.
The first commit starts from the submitted base. Later commits have the
current branch head as first parent and include the submitted base as a
second parent when needed. Each commit uses the base tree plus the complete
submitted change. Remove a file from the submitted change to restore its
state in the base. Send an explicit deletion to remove a file in the base.

The base must be on the default branch's history, at or after the last
published base, with the same `.github` tree as the live default tip. If the
workflows moved, update the worktree from the default branch. A moved publish
branch causes a conflict. GitHub enforces the fast-forward check. Its REST
API has no expected-old ref or expected-head precondition for a PR edit.
Keep other writers off the `duet/` branch namespace while publishing is
enabled. The operator checks the head around PR writes and reports an
unconfirmed result as unknown. [GitHub ref updates](https://docs.github.com/en/rest/git/refs#update-a-reference)

A request accepts up to 128 file changes, 512 bytes per path, 2 MiB of file
content and 3 MiB on the wire. The title and body can be up to 256 bytes and
16 KiB. The intent key is derived from the base, files, title and body. Repeat an unknown request with
the same inputs. The operator recognizes the current intent from the
published commit and can confirm or finish its pull request. An intent
already superseded by a later publish returns a conflict. If an operator
replica stopped or lost a GitHub reply, allow up to two minutes for the
Session's publish reservation to clear. A closed or
differently targeted pull request also returns a conflict. Mentions in the
title, body and commit message are defused. Closing keywords keep their
meaning. Recognized token shapes in the request are refused by kind. An
unlabeled OpenProject token has the same shape as a SHA-256 checksum. The
check recognizes it in a credential context, such as an API-key assignment.

## Protected files

Name checks use Unicode normalization and case folding and reject ambiguous
names, overlapping paths and symlinks whose targets cannot be verified.
Git metadata, any submodule, and all of these names are refused at any depth.

- `.github`, `.claude`, `.codex`, `.cursor`, `.cursorrules` and `.agents/skills`
- `AGENTS.md`, `AGENTS.override.md`, `CLAUDE.md`, `CLAUDE.local.md` and `REPO_RULES.md`
- `.mcp.json` and `.gitmodules`

The instruction generators and their inputs protected by dev-env's publisher
are `internal/commonrules/` and these files in `internal/agentd/`.

- `codex_host_config.go`, `codex_host_private.go`, `common_rules.go`
- `cursor_launch.go`, `launch.go`, `managed_codex.go`
- `private_project_roots.go`, `projects.go`, `render.go`

Each published path is checked against the base tree. A file cannot be added
under an existing symlink. A symlink cannot point outside the tree, reach a
protected path, or stand in for one. These rules also protect the workflow
files and agent instructions read by the credentialed Claude workflows.

## Operator and keeper configuration

The operator's `--session-publish-token-file` and
`--session-publish-repositories` flags enable publishing. The repository list
is comma-separated GitHub `owner/repository` names. Start with dev-env only.
Absent flags leave publishing disabled.

The keeper can mint two credentials from the existing dev GitHub App. Both
are off by default. Each enabled mint needs an explicit list from the App's
installation owner. The keeper checks the returned repository names and
permissions before writing the token. GitHub's mandatory metadata permission
is read-only.

| Keeper flags | Secret and scope |
| --- | --- |
| `--enable-duet-gh-token` and `--duet-gh-token-repositories` | `dev-env-duet-gh-token` in the session namespace. Contents, pull requests, issues, checks and actions are read-only. |
| `--enable-session-publish-token` and `--session-publish-repositories` | `dev-env-session-publish-token` in the keeper's private namespace. Contents and pull requests are writable within the operator's publish list. |

Both credentials omit the workflows permission. GitOps pre-creates the two
Secrets with types `dev-env.haynesops.com/duet-github-token` and
`dev-env.haynesops.com/session-publish-token`, respectively. The keeper patches
only the named Secret and key `gh_token`. Its patch also checks the immutable
Secret type. It refuses destinations shared with other configured credentials.
Mount only the read Secret in profile `duet` and only the write Secret in the
operator. Use the same publish repository list for the keeper and operator.

Before a repository joins the list, audit both PR and push workflows for
permissions, secrets, cache scope and artifact consumers. For dev-env, both
`.github/workflows/claude-code-review.yml` and `.github/workflows/claude.yml`
must have the Duet guards on `main` before enabling the route. The guards keep
the Claude login and write-capable App exchange away from these branches,
including when a trusted user mentions Claude on the PR.

## dev-env workflow audit

An App can trigger PR workflows for a same-repository branch. These runs can
receive secrets the workflow references. The jobs below run on GitHub-hosted
runners. Unless stated otherwise, their only GitHub token permission is
`contents: read`, checkout discards credentials and the job references no
repository secrets.

| Workflow and job | Reach from a Duet PR |
| --- | --- |
| `ci.yml` · `changes` | Runs with additional `pull-requests: read` for the pinned path filter. No cache or artifact writes. |
| `ci.yml` · `lint`, `test`, `test-ubuntu-2604`, `check-generated` | Runs PR code. Writes Go caches and, for lint, test and generated checks, pinned-tool caches. The test jobs use local test credentials and runner-local privileges where needed. The job that checks the shared admission guard pins its external checkout. |
| `ci.yml` · `memory-guard` | Conditional on the memory guard paths. Builds and runs the fixture on the ephemeral runner with local systemd privileges. Writes Go caches. |
| `ci.yml` · `cursor-interactive` | Runs Python tests. No cache or artifact writes. |
| `ci.yml` · `build` | Writes Go caches and uploads the portal local-test bundle for that run. |
| `ci.yml` · `image-operator`, `image-portal`, `image-frontdoor`, `image-codex-login` | Builds PR images locally and writes BuildKit caches. No registry login, pushes, or OIDC. |
| `ci.yml` · `image-agent`, `image-git-wait` | Conditional image builds and local smoke tests. Writes BuildKit caches. The agent job also writes Go caches. No registry login, pushes, or OIDC. |
| `ci.yml` · `portal-postgres` and `portal-session-postgres.yml` · `postgres` | Calls the local reusable workflow without passing secrets. Writes Go caches. Postgres and TLS credentials are local test fixtures. |
| `ci.yml` · `success` | Runs the required aggregate check. Reads job results and uploads no artifacts. |
| `h7-metadata-checker.yml` · `offline-checker` | Path-gated build and checks. Writes Go caches and uploads checker binaries. |
| `h7-native-continuation-diagnostic.yml` · `diagnostic` | Path-gated Go tests and Go cache writes. No artifact uploads. |
| `h7-retain-action.yml` · `offline-action` | Path-gated tests and build. Writes Go caches and uploads the Retain action fixture. |
| `portal-attention-fixtures.yml` · `offline-preview` | Path-gated tests and offline preview artifact. No cache writes. |
| `claude-code-review.yml` · `claude-advisory-review` | Would expose the Claude login, PR-write token and OIDC to the review job that reads the branch. The job skips Duet heads. |
| `claude.yml` · `claude-assistant` | A publish emits none of its triggers. For later review and review comments, the job skips Duet heads. For a PR issue comment, a first step looks up the head using the read token. A Duet head or lookup failure stops before checkout and the Claude login. Ordinary issues bypass the lookup. |

The privileged publishing and release jobs in `publish.yml`, `publish-agent.yml`,
`publish-git-wait.yml` and `release-please.yml` require a push to `main` or
a release tag, or manual dispatch where supported. Their package, OIDC,
release and PR write rights are outside a Duet publish. The other push
workflows also require `main`. There is no `workflow_run` or
`pull_request_target` trigger. No privileged workflow downloads a PR
artifact. PR jobs can write caches and artifacts for their run. GitHub scopes
PR caches, including the BuildKit caches, to the PR merge ref so the main
and release jobs cannot restore them. Workflow source cannot establish the
configuration of external App listeners or what other workflows may have
put in existing readable caches. [GitHub cache scope](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching#restrictions-for-accessing-a-cache)
