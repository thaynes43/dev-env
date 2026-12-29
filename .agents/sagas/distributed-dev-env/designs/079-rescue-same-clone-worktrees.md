# DESIGN-079. Rescue registered same-clone worktrees

Proposed 2026-12-28 for OP683. Source-only draft under OP950 #14711.

## Problem

Git reports an untracked nested checkout as a directory. The parent rescue
refuses it because a gitlink would leave the nested checkout's work behind.
This also refuses a linked worktree whose objects already belong to the same
clone. The child may get a rescue ref of its own, but the parent's refusal still
fails the rescue.

## Proof rule

The clone's `git worktree list --porcelain -z` must list the nested path. The
root must resolve to its place under the parent without a symlink redirect.
There must be a regular `.git` file at the root. Git must report that root as
the worktree top level and the clone's canonical `.git` as the common directory.
The gitfile and Git must name the same existing administrative directory, a
direct child of the canonical `.git/worktrees` directory. The admin directory's
regular `gitdir` file must point back to the child's `.git` file. The parent must
have no overlapping path in HEAD or the index. Multiple registrations for the
same root also fail proof. If any check fails, rescue refuses the boundary.

## Snapshots and bundles

Each parent excludes its proved child roots from the dirty check and untracked
byte count. The temporary index stages the parent's tracked changes and its
remaining untracked paths. Git receives the latter as literal, NUL-delimited
names. The parent records no gitlink for the child.

The normal rescue path visits each child once. Each dirty child gets its own
rescue ref and its own 50 MiB untracked cap. The clone's unpushed-ref inventory
includes the child's unpushed branches and rescue refs. The existing bundle
verification checks that inventory. A refused child fails the whole rescue even
if a bundle verifies for other refs.

## Edge cases

- A detached child keeps its HEAD as the parent of a WIP commit. A clean,
  otherwise unreachable HEAD gets its own rescue ref.
- A readable locked worktree is eligible and keeps its lock. An unreadable
  entry refuses. An absent prunable worktree is omitted and the clone's refs
  are still checked. A prunable nested entry with a path still on disk always
  refuses.
- Outside the worktree list, the existing nested-repo refusal follows Git's
  untracked directory markers. Git can report files under an unregistered
  directory with a stale gitfile or a bare-looking layout as ordinary files.
  Rescue keeps Git's treatment of those paths and unreadable directories.
- Git lists paths with NUL delimiters. Filesystem names with spaces or pathspec
  characters are literal. A worktree basename that Git cannot use in a ref
  gets a safe rescue ref name.
- A tracked path at, above or beneath a nested root prevents the exemption.
- Recheck the validated roots around the snapshot. A replaced root or changed
  linkage fails the report. As with the existing rescue, the snapshot assumes
  writers have stopped. These checks do not make concurrent edits atomic.

Rescue leaves the source indexes, HEADs and files in place. It never prunes,
repairs, unlocks or moves a worktree.

## Guard semantics

By default, rescue uses the existing untracked nested-repository refusal.
`AGENTD_ENABLE_RESCUE_NESTED_WORKTREES=true` turns that refusal into a possible
pass for the proved shape above. Git-reported nested repositories without a
proof still refuse. The controller reads the existing worktree refusals and
bundle proof. A passing report can satisfy its existing volume-removal guard.

The switch is off unless its value is `true`. The templates' top-level `env`
reaches new session and hold pods. A profile's `env` or a Secret or ConfigMap
referenced by its `envFrom` can also set the switch in a session pod because the
variable is absent from `ReservedEnv`. A profile's `remote.env` can set the
switch in a remote agent pod. Only haynes-ops can change those
templates and sources. Turning on the switch is a haynes-ops change subject to
the live-use approvals below.

## Live use requires a separate decision

No live use is authorized by this design or its source PR. A retained volume
already past its archive window can be archived soon after its first passing
rescue (`archiveDue`). Set up the archive hold in DESIGN-080 (OP222), obtain Tom's
separate decision, and obtain release, pin and switch approval before any live
use. The rescue must also invoke the image's agentd and Git by absolute path.
The controller's ordinary rescue command calls `agentd` by name and agentd calls
`git` by name. The image puts `/home/dev/.local/bin` first on PATH, so either name
can resolve to a program on the session volume. The code change for those paths
requires a separate scope decision.

`agentd ctl rescue` reads the pod environment when it starts. An existing hold
pod keeps its creation image and environment. The proposed route after
approval is a pin and a template switch followed by a controlled resume and
suspend on the same HOME, with the archive hold in effect through acceptance.

## Test plan

- Check the exact existing parent refusal with the switch unset. Enable the
  switch and verify clean proof with pushed parent and child. Restore two dirty
  snapshots from a verified bundle into a disposable clone and compare staged,
  unstaged and untracked file contents. Check for duplicate refs, parent gitlinks and
  changes to source indexes, HEADs or files. Check that a sibling file whose
  name starts with the child name stays in the parent snapshot.
- Restore clean and dirty detached child commits. Check the local-only child
  branch inventory and rescue a locked child with its lock intact.
- Exercise the Git-reported refusal for foreign Git directories and unregistered
  gitfiles.
  Exercise proof failures for listed children with foreign common storage,
  redirected or inconsistent Git top levels, a gitfile that points to a peer's
  admin directory, a copied admin directory outside the clone's worktree admin
  root, a missing admin directory, inconsistent Git admin paths and symlinked
  backlinks or gitfiles. Check duplicate registrations, tracked overlap,
  prunable registrations with and without roots on disk, and a locked child
  whose index cannot be read. Exercise unusual names and the 50 MiB limit and
  its next byte.
- Check that Git's ordinary untracked paths still stage while the switch is on.
  Replace a nested root or admin directory after discovery and check the refusal,
  including a change during the child's snapshot window.
- Keep the merge, rebase and submodule refusal cases. Check that a child
  refusal fails the overall report even when another ref is bundled.
