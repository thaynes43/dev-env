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
  are still checked. A stale entry with a path still on disk refuses if its
  admin directory or backlink cannot be proved.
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

This changes the rescue guard by turning a refusal into a possible pass for the
proved shape above. Foreign, unregistered and unverifiable nested repositories
still refuse. The controller reads the existing worktree refusals and bundle
proof. A passing report can satisfy its existing volume-removal guard.

## Live use requires a separate decision

No live use is authorized by this design or its source PR. A retained volume
already past its archive window can be archived soon after its first passing
rescue (`archiveDue`). Set up the archive hold in DESIGN-080 (OP222), obtain Tom's
separate decision, and obtain release and pin approval before any live use. An
existing hold pod keeps its original image. The proposed route after approval
is a pin followed by a controlled resume and suspend on the same HOME, with
the archive hold in effect through acceptance.

## Test plan

- Verify clean proof with pushed parent and child. Restore two dirty snapshots
  from a verified bundle into a disposable clone and compare staged, unstaged
  and untracked file contents. Check for duplicate refs, parent gitlinks and
  changes to source indexes, HEADs or files.
- Restore clean and dirty detached child commits. Check the local-only child
  branch inventory and rescue a locked child with its lock intact.
- Refuse foreign Git directories and gitfiles, forged or symlinked backlinks,
  missing admin directories, duplicate registrations, unreadable locked roots,
  overlaps and replaced roots. Exercise unusual names and the 50 MiB limit and
  its next byte.
- Keep the merge, rebase and submodule refusal cases. Check that a child
  refusal fails the overall report even when another ref is bundled.
