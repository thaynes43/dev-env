# DESIGN-035: Session temporary storage

Date: 2026-10-29. Source-only work orders DEVENV251-TMP-SIZING-20261029-01
and DEVENV251-TMP-SIZING-20261029-02,
[OpenProject #251](https://work.haynesnetwork.com/work_packages/251), Epic #103.
Merge and rollout remain held; this PR stops when ready with CI started.

## Problem and observed facts

The size-S coordinator session was evicted on October 29 with `Usage of
EmptyDir volume tmp exceeds the limit 8Gi`. The work order initially reported
about 16:41Z; #251 journal 2503 corrects the observed PodReady/PodEnded transition
to 17:09:09Z. These are reported incident facts, not a new runtime measurement.

The controller currently gives every session an 8Gi disk-backed `/tmp` EmptyDir.
HOME is a separate persistent volume (20–40Gi in the incident context). Go's
build and module caches already default to HOME (`~/.cache/go-build` and
`~/go/pkg/mod`); pip, npm and Playwright also normally cache there. Go build
work directories default to `/tmp` without GOTMPDIR, alongside test temporary
directories and other tools' scratch files. The incident did not establish a
breakdown of which files consumed the 8Gi.

## Changes and defaults

1. Each template size class accepts optional `tmpSizeLimit`, a Kubernetes
   `resource.Quantity`, inclusively between 1Gi and 64Gi. For example, a later
   templates change could select S=8Gi, M=16Gi and L=32Gi. This source change
   selects none of those new values. Missing or null means exactly the existing
   8Gi EmptyDir. Hold pods use their existing size-S selection.
   Keep the field a pointer with `omitempty`; do not materialize its default in
   parsed templates. Existing serialized templates, revision hashes and generated
   pods remain identical when it is absent. An explicit value participates in the
   existing global template revision and therefore the existing Outdated/drain
   logic; this does not introduce per-size revisions or mutate existing pods.
2. The agent image sets `GOTMPDIR=/home/dev/.cache/go-tmp`. Agentd creates the
   directory during boot rendering after HOME is mounted, before repository
   preparation or agent launch. Rendering honors an explicit GOTMPDIR override
   and is idempotent. After creating the default directory, boot removes only
   its `go-build*` entries left by interrupted Go builds/tests. Cleanup skips
   symlink entries and a GOTMPDIR with any symlinked path component, stays
   confined to that directory, and never cleans a user-selected override.
   Nested symlinks are not followed.
   This is safe only at boot: HOME has one writer and no Go process has started.
   Persistent HOME avoids `/tmp` eviction but retains scratch after a killed
   build; boot cleanup bounds accumulation across restarts, not within one long
   session. Other contents and Go caches are kept. No global TMPDIR change or
   cache migration is included. Tests using os.TempDir can still use `/tmp`.
   HOME capacity still needs monitoring at adoption. If an agent clears
   `~/.cache`, recreate the work directory with `mkdir -p "$GOTMPDIR"` before
   running Go again; otherwise Go fails until the next boot with
   `creating work dir: stat /home/dev/.cache/go-tmp: no such file or directory`.
3. Agentd samples `statfs(/tmp)` at most once every five minutes and logs one
   warning line on crossing above 75%, including used bytes and filesystem
   capacity and available bytes. Use the fragment size (falling back to block
   size) and `Bavail` for available space; the percentage is used divided by
   used plus available, as in df, so reserved blocks are not available space.
   It suppresses repeats while high, and rearms after recovery. A
   failed measurement is not a zero-usage observation. No status protocol,
   API or CRD field is added. **This observes backing-filesystem pressure:**
   disk-backed EmptyDir sizeLimit is a kubelet eviction threshold, not a
   filesystem quota visible to statfs. The warning cannot predict the incident's
   per-directory 8Gi eviction or attribute other pods' filesystem use to `/tmp`.
   Measuring EmptyDir-specific consumption and transporting its configured
   threshold is separate work; do not label filesystem capacity as that limit.

No dependency or third-party component changes, so THIRD_PARTY.md needs no change.

## Rollout and acceptance boundaries

This work changes dev-env source only. No local image build, merge, release,
haynes-ops edit, dev-env-templates edit or cluster write is authorized here.
After Tom approves adoption, deliver the operator and signed agent image through
the normal GitOps path, then explicitly select any per-size limits in templates.
Template/image changes drain eligible sessions at idle under existing rules;
never restart busy sessions or manually delete volumes or temporary contents to
adopt it.
Roll back desired image/template values through GitOps under the same hold.

Source/test acceptance is distinct from image build/publication, deployment and
usable acceptance. A later approved fresh session must show GOTMPDIR exists on
HOME, a Go build places work there, and `/tmp` has the selected sizeLimit. Check
HOME headroom and node ephemeral-storage capacity before increasing limits;
an EmptyDir sizeLimit alone reserves no node disk.

## Verification

- Template parsing: omission, null, valid values and inclusive bounds; reject
  invalid quantities and out-of-range values. Pin the pre-change example
  revision and confirm an explicit value changes it.
- Controller: compare the pre-change pod bytes for omitted values; exercise
  S/M/L/default-M and size-S hold pods with overrides. Existing envtest tests
  cover Outdated marking and safe idle drains; run that suite too.
- Agentd: fresh HOME, override and repeated directory creation; stale
  `go-build*` cleanup with unrelated entries and symlink targets preserved;
  fake statfs and clock for fragment/block sizes, reserved blocks, threshold,
  rate limiting, warning suppression/recovery and errors.
  No capacity-filling test or load loop.
- Go 1.27.2; focused templates, controller (including envtest) and agentd suites
  serially under `nice -n 19`, `GOMAXPROCS=2`, `-p 1`, with GOCACHE and GOTMPDIR
  under HOME. For local Unix socket fixtures, use a short HOME path for both
  GOTMPDIR and TMPDIR so paths fit and socket renames stay on one filesystem.
  This is a test-process setting, not an image TMPDIR change. Then `make lint`
  and `make check-layout`. No generated files are
  intended; run `make check-generated` if that changes. CI builds/smokes the image.

The PR and #251 handoff record actual checks and independent native review.

## Note 2026-11-10: `make test` scratch on `/tmp` (OP690)

Decided by the coordinator session, not by Tom. Item 2 above (GOTMPDIR under
HOME) stays the image default and is unchanged, as is TMPDIR. One exception: the
Makefile's `test` and `test-portal-localtest` targets point GOTMPDIR (and so
`t.TempDir()`) at a fresh directory under `/tmp`, removed when the target exits.

Why: on the HOME network volume, fsync-heavy `internal/agentd` tests ran about
12 times slower (2695 s against 232 s over 859 tests) and the package did not
finish in 45 minutes; on `/tmp` it passes in about 234 s.

Bound: `GO_TEST_TMP_MAX_KB` (default 4194304, 4 GiB, half the pod's 8Gi cap, the
rest is reserve). If `/tmp` already holds more, or `du` cannot measure it (a
non-zero exit counts as failure whatever it printed; `du` runs at most twice), the
target keeps the caller's GOTMPDIR, the image's HOME directory, and prints one
line to stderr. Observed
peaks: `internal/agentd` alone about 55 MB; one full `make test` under 300 MiB
(one observation, PR 1054). Go enforces no quota: the guard is a start-time check, not
a quota. `GO_TEST_TMP_ROOT=` (empty) turns the redirect off.

## 2027-01-01: Warn before the session EmptyDir fills (OP251 part 2)

The January 1 eviction reported the same EmptyDir threshold. Keep the earlier
backing-filesystem warning and measure the session's own mount separately.
The pod builder passes `AGENTD_TMP_LIMIT_BYTES` from the same resolved quantity
as the EmptyDir sizeLimit. Explicit environment takes precedence over envFrom.
Templates and profiles reserve the name. A missing or invalid limit yields
Unknown and disables the session's scan and notices.

Agentd walks /tmp immediately, then every 30 seconds. An 8 GiB EmptyDir can
fill in minutes, so a five-minute interval can miss both warning marks. One
worker counts Linux st_blocks in 512-byte units, including directories, and
counts each hard-linked inode once. The first name encountered owns the
allocation for folder ranking. Directory handles anchor the walk, symlinks
stay untraversed and device boundaries end a subtree. A disappearing entry
is expected. An unreadable entry makes the reading incomplete.

Each walk gets two seconds, 250,000 entries and at most 128 open directory
levels. Batched reads and bounded bookkeeping keep the cost proportional to
entries visited. The deadline publishes the blocks already observed as a
lower bound. A stalled syscall retains the single worker slot until it
returns. Heartbeats and the supervisor read a completed snapshot without
waiting for a walk. In the worker pod, one scan of 200,000 empty files under
HOME completed in 259 ms and measured 5,828,608 allocated bytes, all directory
storage. In a separate /tmp check, the scanner and `du -sx --block-size=1 /tmp`
both read 200,011,776 bytes within 1.2 ms. A synthetic limit of 220,000,000
bytes produced both notices. The walk is best-effort during concurrent file changes and
cannot see open, unlinked files or predict an arbitrarily fast write.

Claude Code gets a notice at or above 70% and at or above 90%, once per
armed mark. Both rearm on a complete reading below 60%. Partial readings
can trigger a mark. If every reading is incomplete, the marks never rearm.
The notice includes used and limit bytes and labels the three largest observed
direct subdirectories as quoted folder names from /tmp, with their sizes.
A jump through both marks can deliver them together.
Interactive Claude launches, including Remote Control and resumed TUI
launches, get the notice at the next prompt or tool batch through
[Claude Code hook additionalContext](https://code.claude.com/docs/en/hooks#add-context-for-claude).
The launch gets its notice location from agentd's resolved pod settings.
Agentd atomically writes the waiting notices to a mode-0600 file in the pod's
mode-0700 runtime directory. The shell checks for that file before starting
the hook command. A nonblocking lock serializes delivery and publication.
The hook removes the file only after writing the complete output to stdout.
An interrupted or failed write leaves it available for the next hook. An
interruption after stdout succeeds and before removal can produce a duplicate.
If publication is busy or fails, agentd retains the crossing for the next scan.
Undelivered marks survive idle time and recovery. They carry the time of the
latest at-or-above-mark observation and coalesce to one notice per mark while
waiting. The hook allows one second for the command and leaves tools and prompts
open on failure. Folder names stay in the session's notice and Claude
conversation. Agentd keeps them out of status, heartbeats, operational logs and
metrics. Headless Claude, Codex, Cursor and rescue holds have no interactive notice.

The operator stores one optional, bounded reading under status.agent, tied
to the authenticated reporting Pod UID. It accepts lower bounds with the
complete flag set to false. Invalid evidence clears just this reading.
The existing three-minute freshness window applies to show and the used
and limit gauges. Gauges are emitted for live sessions with a fresh
reading from their current pod and disappear when that evidence expires
or the session goes away. Text show prints the values or Unknown. JSON
exposes the reading through the existing resource option. Fleet and the
portal keep their current contracts.

A new agentd in a pod built by an older operator has no limit and reports
Unknown. An older agentd ignores the new variable and sends no reading.
An older operator ignores a new agentd's optional heartbeat field. A new
operator with an older structural CRD still accepts the heartbeat and the
CRD prunes the unknown status field. An older CLI keeps its old output.
Install the CRD copy first, followed by the operator, agent image and
alert rule, each under separate rollout approval. Rollback reverses that
order. Existing pods keep their own limit and boot environment.
