package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// rescueRig is a session volume with a clone and its worktree, as boot step 2
// leaves them.
type rescueRig struct {
	g  gitFixture
	s  Settings
	r  ExecRunner
	ws protocol.Workspace
}

func newRescueRig(t *testing.T) rescueRig {
	t.Helper()
	g := newGitFixture(t, "demo")
	writeFile(t, filepath.Join(g.seed, ".gitignore"), "node_modules/\n*.log\n")
	gitRun(t, g.env, g.seed, "add", ".gitignore")
	gitRun(t, g.env, g.seed, "commit", "-q", "-m", "ignore")
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
	s, r := g.settings(t)
	ws, step := PrepareRepo(context.Background(), r, s, cloneSession("demo-1006-170000"))
	if step.State != StepOK {
		t.Fatalf("prepare: %q", step.Notes)
	}
	rig := rescueRig{g: g, s: s, r: r, ws: ws}
	rig.sharedVolume(t)
	return rig
}

var rescueNow = time.Date(2026, 10, 6, 17, 30, 0, 0, time.UTC)

func (rig rescueRig) rescue(t *testing.T) protocol.RescueReport {
	t.Helper()
	return rig.rescueWithRunner(t, rig.r)
}

func (rig rescueRig) rescueWithRunner(t *testing.T, runner Runner) protocol.RescueReport {
	t.Helper()
	rep, err := Rescue(t.Context(), runner, rig.s, "demo-1006-170000", rescueNow, RescueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func (rig rescueRig) worktree(t *testing.T, rep protocol.RescueReport, path string) protocol.WorktreeRescue {
	t.Helper()
	for _, repo := range rep.Repos {
		for _, w := range repo.Worktrees {
			if w.Path == path {
				return w
			}
		}
	}
	t.Fatalf("no worktree %s in %+v", path, rep)
	return protocol.WorktreeRescue{}
}

func refNames(refs []protocol.Ref) string {
	var out []string
	for _, r := range refs {
		out = append(out, r.Name)
	}
	return strings.Join(out, " ")
}

func TestRescueCleanAndPushed(t *testing.T) {
	rig := newRescueRig(t)
	// Ignored files never count.
	writeFile(t, filepath.Join(rig.ws.Worktree, "node_modules", "x.js"), "x")
	rep := rig.rescue(t)
	if !rep.OK || !rep.CleanAndPushed || rep.Stamp != "20261006-1730" || rep.Session != "demo-1006-170000" {
		t.Fatalf("report %+v", rep)
	}
	if len(rep.Repos) != 1 || len(rep.Repos[0].Worktrees) != 2 || len(rep.Repos[0].UnpushedRefs) != 0 || !rep.Repos[0].Fetched {
		t.Errorf("repo %+v", rep.Repos[0])
	}
	if w := rig.worktree(t, rep, rig.ws.Worktree); w.Dirty || w.RescueBranch != "" || w.Branch != rig.ws.Branch {
		t.Errorf("worktree %+v", w)
	}
}

func TestRescueDirtyWorktreeIsCommittedAndLeftAlone(t *testing.T) {
	rig := newRescueRig(t)
	wt := rig.ws.Worktree
	env := rig.g.env
	writeFile(t, filepath.Join(wt, "README.md"), "edited\n")  // tracked, unstaged
	writeFile(t, filepath.Join(wt, "staged.txt"), "staged\n") // new, staged
	gitRun(t, env, wt, "add", "staged.txt")
	writeFile(t, filepath.Join(wt, "scratch", "new.sh"), "echo\n") // untracked
	writeFile(t, filepath.Join(wt, "build.log"), "ignored\n")      // ignored
	before := gitRun(t, env, wt, "status", "--porcelain=v1", "--untracked-files=all")
	head := gitRun(t, env, wt, "rev-parse", "HEAD")

	rep := rig.rescue(t)
	w := rig.worktree(t, rep, wt)
	if !rep.OK || rep.CleanAndPushed || !w.Dirty || w.RescueBranch != "rescue/demo-1006-170000-20261006-1730" {
		t.Fatalf("report %+v, worktree %+v", rep, w)
	}
	// The worktree, its index and its branch are as they were.
	if after := gitRun(t, env, wt, "status", "--porcelain=v1", "--untracked-files=all"); after != before {
		t.Errorf("status changed:\n%s\nwas:\n%s", after, before)
	}
	if b := gitRun(t, env, wt, "rev-parse", "--abbrev-ref", "HEAD"); b != rig.ws.Branch {
		t.Errorf("branch changed to %s", b)
	}
	// The rescue commit holds the work, on top of HEAD, without the ignored file.
	ref := "refs/heads/" + w.RescueBranch
	if p := gitRun(t, env, wt, "rev-parse", ref+"^"); p != head {
		t.Errorf("rescue parent %s, want %s", p, head)
	}
	files := gitRun(t, env, wt, "ls-tree", "-r", "--name-only", ref)
	for _, want := range []string{"README.md", "staged.txt", "scratch/new.sh"} {
		if !strings.Contains(files, want) {
			t.Errorf("rescue commit lacks %s:\n%s", want, files)
		}
	}
	if strings.Contains(files, "build.log") {
		t.Error("an ignored file was rescued")
	}
	if got := gitRun(t, env, wt, "show", ref+":README.md"); got != "edited" {
		t.Errorf("README.md in the rescue = %q", got)
	}
	if !strings.Contains(gitRun(t, env, wt, "log", "-1", "--format=%s", ref), "wip: rescued by agentd from "+wt+" (was on "+rig.ws.Branch) {
		t.Error("rescue commit message")
	}
	if !strings.Contains(refNames(rep.Repos[0].UnpushedRefs), "refs/heads/"+w.RescueBranch) {
		t.Errorf("unpushed refs lack the rescue branch: %+v", rep.Repos[0].UnpushedRefs)
	}
	if left, _ := filepath.Glob(filepath.Join(rig.s.StateDir, "rescue-index-*")); len(left) != 0 {
		t.Errorf("temporary index left: %q", left)
	}

	// A second rescue in the same minute gets its own branch.
	rep2 := rig.rescue(t)
	if w2 := rig.worktree(t, rep2, wt); w2.RescueBranch != w.RescueBranch+"-2" {
		t.Errorf("second rescue branch %q", w2.RescueBranch)
	}
}

func TestRescueReportsUnpushedCommitsAndStash(t *testing.T) {
	rig := newRescueRig(t)
	wt, env := rig.ws.Worktree, rig.g.env
	writeFile(t, filepath.Join(wt, "done.txt"), "done\n")
	gitRun(t, env, wt, "add", "done.txt")
	gitRun(t, env, wt, "commit", "-q", "-m", "work")
	writeFile(t, filepath.Join(wt, "README.md"), "stashed\n")
	gitRun(t, env, wt, "stash", "push", "-q", "-m", "older")
	writeFile(t, filepath.Join(wt, "README.md"), "stashed again\n")
	gitRun(t, env, wt, "stash", "push", "-q", "-m", "newer")
	older := gitRun(t, env, wt, "rev-parse", "stash@{1}")

	rep := rig.rescue(t)
	if !rep.OK || rep.CleanAndPushed {
		t.Fatalf("report %+v", rep)
	}
	refs := rep.Repos[0].UnpushedRefs
	if got := refNames(refs); got != "refs/heads/"+rig.ws.Branch+" stash@{0} stash@{1}" {
		t.Errorf("unpushed = %q", got)
	}
	// The older entry has no ref of its own; the report still names it.
	if len(refs) == 3 && refs[2].Commit != older {
		t.Errorf("stash@{1} = %s, want %s", refs[2].Commit, older)
	}
	if w := rig.worktree(t, rep, wt); w.Dirty || w.RescueBranch != "" {
		t.Errorf("worktree %+v", w)
	}

	// Once pushed, the branch is no longer listed.
	gitRun(t, env, wt, "stash", "clear")
	gitRun(t, env, wt, "push", "-q", "origin", rig.ws.Branch)
	rep = rig.rescue(t)
	if !rep.CleanAndPushed || len(rep.Repos[0].UnpushedRefs) != 0 {
		t.Errorf("after push: %+v", rep.Repos[0])
	}
}

// refAt is the commit at exactly ref, or "" when the ref is absent.
func refAt(t *testing.T, env []string, dir, ref string) string {
	t.Helper()
	for _, line := range strings.Split(gitRun(t, env, dir, "for-each-ref", "--format=%(objectname) %(refname)", ref), "\n") {
		if sha, name, ok := strings.Cut(line, " "); ok && name == ref {
			return sha
		}
	}
	return ""
}

// The rescue's fetch never applies the clone's configured refspecs: with a
// mirroring remote.origin.fetch and fetch.pruneTags, --prune would delete the
// local branches and tags origin lacks before they were reported or bundled.
func TestRescueFetchKeepsLocalRefsUnderAMirroringRefspec(t *testing.T) {
	rig := newRescueRig(t)
	wt, env, clone := rig.ws.Worktree, rig.g.env, rig.ws.Clone
	writeFile(t, filepath.Join(wt, "done.txt"), "done\n")
	gitRun(t, env, wt, "add", "done.txt")
	gitRun(t, env, wt, "commit", "-q", "-m", "work")
	work := gitRun(t, env, wt, "rev-parse", "HEAD")
	gitRun(t, env, clone, "branch", "local-only", work)
	gitRun(t, env, clone, "tag", "local-tag", work)
	main := gitRun(t, env, clone, "rev-parse", "refs/heads/main")
	gitRun(t, env, clone, "update-ref", "refs/remotes/origin/gone", main)
	gitRun(t, env, clone, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/heads/*")
	gitRun(t, env, clone, "config", "fetch.pruneTags", "true")
	check := func(stage, originMain string) {
		t.Helper()
		rep := rig.rescue(t)
		if !rep.Repos[0].Fetched {
			t.Fatalf("%s: fetch failed: %+v", stage, rep.Repos[0])
		}
		for ref, want := range map[string]string{
			"refs/heads/" + rig.ws.Branch: work, "refs/heads/local-only": work, "refs/tags/local-tag": work,
			"refs/heads/main": main, "refs/remotes/origin/main": originMain, "refs/remotes/origin/gone": "",
		} {
			if got := refAt(t, env, clone, ref); got != want {
				t.Errorf("%s: %s = %q, want %q", stage, ref, got, want)
			}
		}
		if got := refNames(rep.Repos[0].UnpushedRefs); got != "refs/heads/"+rig.ws.Branch+" refs/heads/local-only refs/tags/local-tag" {
			t.Errorf("%s: unpushed = %q", stage, got)
		}
	}
	// With the clone's HEAD off main, the configured refspec plus --prune
	// deleted every local branch and tag except main.
	gitRun(t, env, clone, "switch", "-q", "--detach")
	check("clone detached", main)
	// With main checked out and origin moved on, the configured refspec made
	// Git refuse the whole fetch; now origin/main moves and main stays.
	gitRun(t, env, clone, "switch", "-q", "main")
	writeFile(t, filepath.Join(rig.g.seed, "b.txt"), "b\n")
	gitRun(t, env, rig.g.seed, "add", "b.txt")
	gitRun(t, env, rig.g.seed, "commit", "-q", "-m", "second")
	gitRun(t, env, rig.g.seed, "push", "-q", "origin", "HEAD:main")
	check("origin moved", gitRun(t, env, rig.g.seed, "rev-parse", "HEAD"))
}

func TestRescueWithoutAnIndexFile(t *testing.T) {
	rig := newRescueRig(t)
	wt, env := rig.ws.Worktree, rig.g.env
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	gd := gitRun(t, env, wt, "rev-parse", "--absolute-git-dir")
	if err := os.Remove(filepath.Join(gd, "index")); err != nil {
		t.Fatal(err)
	}
	rep := rig.rescue(t)
	w := rig.worktree(t, rep, wt)
	if !rep.OK || w.Refused != "" || w.RescueBranch == "" {
		t.Fatalf("worktree %+v", w)
	}
	files := gitRun(t, env, wt, "ls-tree", "-r", "--name-only", "refs/heads/"+w.RescueBranch)
	if !strings.Contains(files, "new.txt") || !strings.Contains(files, "README.md") {
		t.Errorf("rescue tree:\n%s", files)
	}
	if exists(filepath.Join(gd, "index")) {
		t.Error("the rescue wrote the worktree's own index")
	}
}

func TestRescueAnchorsADetachedHead(t *testing.T) {
	rig := newRescueRig(t)
	wt, env := rig.ws.Worktree, rig.g.env
	gitRun(t, env, wt, "switch", "-q", "--detach")
	writeFile(t, filepath.Join(wt, "lost.txt"), "lost\n")
	gitRun(t, env, wt, "add", "lost.txt")
	gitRun(t, env, wt, "commit", "-q", "-m", "on no branch")
	head := gitRun(t, env, wt, "rev-parse", "HEAD")
	gitRun(t, env, wt, "branch", "-q", "-D", rig.ws.Branch)

	rep := rig.rescue(t)
	w := rig.worktree(t, rep, wt)
	if w.Branch != "" || w.RescueBranch == "" || w.Dirty {
		t.Fatalf("worktree %+v", w)
	}
	if got := gitRun(t, env, wt, "rev-parse", "refs/heads/"+w.RescueBranch); got != head {
		t.Errorf("anchor %s, want %s", got, head)
	}
	if rep.CleanAndPushed {
		t.Error("an anchored HEAD counted as clean and pushed")
	}
}

func (rig rescueRig) addNestedWorktree(t *testing.T, parent, name, branch string) string {
	t.Helper()
	child := filepath.Join(parent, ".claude", "worktrees", name)
	gitRun(t, rig.g.env, rig.ws.Clone, "worktree", "add", "-q", "-b", branch, child)
	return child
}

func (rig rescueRig) restoreNestedBundle(t *testing.T, rep protocol.RescueReport) string {
	t.Helper()
	if len(rep.Repos) != 1 || rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified {
		t.Fatalf("no verified clone bundle in %+v", rep)
	}
	return rig.restore(t, filepath.Join(rig.s.SharedDir, rep.Repos[0].Bundle.File))
}

func rescueTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newNestedRescueRig(t *testing.T) rescueRig {
	t.Helper()
	rig := newRescueRig(t)
	rig.s.RescueNestedWorktrees = true
	return rig
}

func TestRescueNestedWorktreeSwitch(t *testing.T) {
	rig := newRescueRig(t)
	parent := rig.ws.Clone
	child := rig.addNestedWorktree(t, parent, "child", "child")
	gitRun(t, rig.g.env, parent, "push", "-q", "origin", "child")
	for _, value := range []string{"", "false", "TRUE", "true"} {
		t.Run("value="+value, func(t *testing.T) {
			s, err := LoadSettings(func(key string) string {
				if key == "AGENTD_ENABLE_RESCUE_NESTED_WORKTREES" {
					return value
				}
				return rig.s.Getenv(key)
			})
			if err != nil {
				t.Fatal(err)
			}
			configured := rig
			configured.s = s
			rep := configured.rescue(t)
			p := rig.worktree(t, rep, parent)
			w := rig.worktree(t, rep, child)
			if w.Refused != "" || w.Dirty || w.RescueBranch != "" || rep.Bundle != nil {
				t.Fatalf("child %+v, report %+v", w, rep)
			}
			if value == "true" {
				if !rep.OK || !rep.CleanAndPushed || p.Refused != "" || p.Dirty || p.RescueBranch != "" {
					t.Fatalf("enabled: parent %+v, report %+v", p, rep)
				}
			} else if rep.OK || rep.CleanAndPushed || p.Refused != "an untracked nested git repo: .claude/worktrees/child/" || !p.Dirty || p.RescueBranch != "" {
				t.Fatalf("disabled: parent %+v, report %+v", p, rep)
			}
		})
	}
}

func TestRescueCleanNestedWorktrees(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent := rig.ws.Clone
	child := rig.addNestedWorktree(t, parent, "child", "child")
	grandchild := rig.addNestedWorktree(t, child, "grandchild", "grandchild")
	gitRun(t, rig.g.env, parent, "push", "-q", "origin", "child", "grandchild")
	// A malformed gitfile in an ignored directory is out of rescue's scope.
	writeFile(t, filepath.Join(parent, ".claude", "node_modules", "ignored", ".git"), "gitdir: /missing\n")
	rep := rig.rescue(t)
	if !rep.OK || !rep.CleanAndPushed || len(rep.Repos) != 1 || len(rep.Repos[0].Worktrees) != 4 || rep.Bundle != nil {
		t.Fatalf("report %+v", rep)
	}
	for _, path := range []string{parent, child, grandchild} {
		if w := rig.worktree(t, rep, path); w.Dirty || w.Refused != "" || w.RescueBranch != "" {
			t.Errorf("worktree %+v", w)
		}
	}
}

func TestRescueRestoresNestedWorktreeSnapshots(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent := rig.ws.Worktree
	child := rig.addNestedWorktree(t, parent, ":(exclude)[child] \n ", "child-local")
	env := rig.g.env
	writeFile(t, filepath.Join(child, "committed.txt"), "local branch content\n")
	gitRun(t, env, child, "add", "committed.txt")
	gitRun(t, env, child, "commit", "-qm", "local work")
	gitRun(t, env, rig.ws.Clone, "worktree", "lock", "--reason", "keep the worktree", child)
	lockPath := filepath.Join(gitRun(t, env, child, "rev-parse", "--absolute-git-dir"), "locked")
	lock := rescueTestFile(t, lockPath)

	type snapshot struct {
		path, indexPath, status, branch, head string
		index                                 []byte
		files                                 map[string]string
	}
	var snapshots []snapshot
	for i, wt := range []string{parent, child} {
		label := []string{"parent", "child"}[i]
		files := map[string]string{
			"README.md": "unstaged in " + label, "staged.txt": "staged in " + label,
			"scratch/:(exclude)[literal]\n.txt": "untracked in " + label,
		}
		if wt == parent {
			// A sibling name that shares the child's prefix must still be staged.
			sibling := filepath.Join(".claude", "worktrees", filepath.Base(child)+"2.txt")
			files[sibling] = "parent sibling"
		}
		for name, content := range files {
			writeFile(t, filepath.Join(wt, name), content)
		}
		gitRun(t, env, wt, "add", "--", "staged.txt")
		status := gitRun(t, env, wt, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all")
		index := filepath.Join(gitRun(t, env, wt, "rev-parse", "--absolute-git-dir"), "index")
		snapshots = append(snapshots, snapshot{
			path: wt, indexPath: index, status: status, files: files, index: rescueTestFile(t, index),
			head: gitRun(t, env, wt, "rev-parse", "HEAD"), branch: gitRun(t, env, wt, "symbolic-ref", "HEAD"),
		})
	}

	rep := rig.rescue(t)
	if !rep.OK || rep.CleanAndPushed || len(rep.Repos) != 1 || len(rep.Repos[0].Worktrees) != 3 {
		t.Fatalf("report %+v", rep)
	}
	restored := rig.restoreNestedBundle(t, rep)
	if !bytes.Equal(lock, rescueTestFile(t, lockPath)) {
		t.Error("the child worktree lock changed")
	}
	wantRefs := []string{"refs/heads/child-local"}
	for _, before := range snapshots {
		w := rig.worktree(t, rep, before.path)
		if !w.Dirty || w.Refused != "" || w.RescueBranch == "" {
			t.Fatalf("worktree %+v", w)
		}
		wantRefs = append(wantRefs, "refs/heads/"+w.RescueBranch)
		ref := "refs/rescued/heads/" + w.RescueBranch
		if p := gitRun(t, env, restored, "rev-parse", ref+"^"); p != before.head {
			t.Errorf("%s has restored parent %s, want %s", w.Path, p, before.head)
		}
		if tree := gitRun(t, env, restored, "ls-tree", "-r", ref); strings.HasPrefix(tree, "160000 ") || strings.Contains(tree, "\n160000 ") {
			t.Errorf("%s contains a gitlink:\n%s", ref, tree)
		}
		for name, content := range before.files {
			if got := gitRun(t, env, restored, "show", ref+":"+name); got != content {
				t.Errorf("restored %q = %q, want %q", name, got, content)
			}
			if got := rescueTestFile(t, filepath.Join(before.path, name)); string(got) != content {
				t.Errorf("source %q changed to %q", name, got)
			}
		}
		if !bytes.Equal(rescueTestFile(t, before.indexPath), before.index) ||
			gitRun(t, env, before.path, "rev-parse", "HEAD") != before.head ||
			gitRun(t, env, before.path, "symbolic-ref", "HEAD") != before.branch ||
			gitRun(t, env, before.path, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all") != before.status {
			t.Errorf("rescue changed the source checkout %q", before.path)
		}
	}
	slices.Sort(wantRefs)
	if got := refNames(rep.Repos[0].UnpushedRefs); got != strings.Join(wantRefs, " ") {
		t.Errorf("unpushed refs %q, want %q", got, wantRefs)
	}
	if got := gitRun(t, env, restored, "show", "refs/rescued/heads/child-local:committed.txt"); got != "local branch content" {
		t.Errorf("restored child branch has %q", got)
	}
}

func TestRescueRestoresDetachedNestedHeads(t *testing.T) {
	rig := newNestedRescueRig(t)
	env := rig.g.env
	clean := rig.addNestedWorktree(t, rig.ws.Clone, "clean", "temp-clean")
	dirty := rig.addNestedWorktree(t, rig.ws.Clone, "dirty", "temp-dirty")
	heads := make(map[string]string)
	for _, child := range []string{clean, dirty} {
		gitRun(t, env, child, "switch", "-q", "--detach")
		gitRun(t, env, child, "branch", "-D", "temp-"+filepath.Base(child))
		writeFile(t, filepath.Join(child, "detached.txt"), filepath.Base(child))
		gitRun(t, env, child, "add", "detached.txt")
		gitRun(t, env, child, "commit", "-qm", "unreachable")
		heads[child] = gitRun(t, env, child, "rev-parse", "HEAD")
	}
	writeFile(t, filepath.Join(dirty, "untracked.txt"), "dirty snapshot")
	rep := rig.rescue(t)
	if !rep.OK || rep.CleanAndPushed || len(rep.Repos[0].UnpushedRefs) != 2 {
		t.Fatalf("report %+v", rep)
	}
	restored := rig.restoreNestedBundle(t, rep)
	for _, child := range []string{clean, dirty} {
		w := rig.worktree(t, rep, child)
		if w.Head != heads[child] || w.Branch != "" || w.Dirty != (child == dirty) || w.RescueBranch == "" {
			t.Fatalf("worktree %+v", w)
		}
		ref := "refs/rescued/heads/" + w.RescueBranch
		if w.Dirty {
			if got := gitRun(t, env, restored, "show", ref+":untracked.txt"); got != "dirty snapshot" {
				t.Errorf("restored WIP file = %q", got)
			}
			ref += "^"
		}
		if got := gitRun(t, env, restored, "rev-parse", ref); got != heads[child] {
			t.Errorf("restored detached HEAD = %s, want %s", got, heads[child])
		}
		if got := gitRun(t, env, restored, "show", ref+":detached.txt"); got != filepath.Base(child) {
			t.Errorf("restored detached file = %q", got)
		}
	}
}

func TestRescueRefusesUnprovedNestedWorktrees(t *testing.T) {
	for _, name := range []string{"foreign Git directory", "foreign gitfile", "unregistered gitfile"} {
		t.Run(name, func(t *testing.T) {
			rig := newNestedRescueRig(t)
			parent, env := rig.ws.Clone, rig.g.env
			switch name {
			case "foreign Git directory":
				gitRun(t, env, parent, "init", "-q", "foreign")
			case "foreign gitfile":
				gitRun(t, env, parent, "init", "-q", "--separate-git-dir", filepath.Join(rig.g.root, "external"), "foreign")
			case "unregistered gitfile":
				child := rig.addNestedWorktree(t, parent, "child", "child")
				writeFile(t, filepath.Join(parent, "unregistered", ".git"), string(rescueTestFile(t, filepath.Join(child, ".git"))))
			}
			rep := rig.rescue(t)
			w := rig.worktree(t, rep, parent)
			if rep.OK || rep.CleanAndPushed || !strings.Contains(w.Refused, "untracked nested git repo") || w.RescueBranch != "" {
				t.Fatalf("parent %+v, report %+v", w, rep)
			}
		})
	}
}

func TestRescueRefusesRegisteredNestedWorktreeProof(t *testing.T) {
	for _, tc := range []struct{ name, refusal string }{
		{"foreign commondir", "the nested worktree does not share this clone's Git directory"},
		{"config.worktree redirect", "cannot verify Git's nested worktree top level"},
		{"sibling admin directory", "cannot verify the nested worktree gitdir backlink"},
		{"copied admin directory outside clone", "the nested worktree admin directory is outside this clone"},
		{"symlinked backlink", "cannot verify the nested worktree gitdir backlink"},
		{"symlinked gitfile", "the nested worktree needs a regular gitfile"},
		{"missing admin directory", "the nested worktree admin directory is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newNestedRescueRig(t)
			parent, env := rig.ws.Clone, rig.g.env
			child := rig.addNestedWorktree(t, parent, "child", "child")
			gitfile := filepath.Join(child, ".git")
			admin := gitRun(t, env, child, "rev-parse", "--absolute-git-dir")
			var link string
			switch tc.name {
			case "foreign commondir":
				foreign := filepath.Join(rig.g.root, "foreign.git")
				gitRun(t, env, rig.g.root, "clone", "-q", "--bare", parent, foreign)
				// Git must resolve a top level here so the common-directory check
				// is what distinguishes the otherwise readable checkout.
				gitRun(t, env, foreign, "config", "core.bare", "false")
				writeFile(t, filepath.Join(admin, "commondir"), foreign+"\n")
			case "config.worktree redirect":
				gitRun(t, env, parent, "config", "extensions.worktreeConfig", "true")
				gitRun(t, env, child, "config", "--worktree", "core.worktree", parent)
			case "sibling admin directory":
				sibling := rig.addNestedWorktree(t, parent, "sibling", "sibling")
				writeFile(t, gitfile, string(rescueTestFile(t, filepath.Join(sibling, ".git"))))
			case "copied admin directory outside clone":
				copiedAdmin := filepath.Join(rig.g.root, "copied-admin")
				if err := os.CopyFS(copiedAdmin, os.DirFS(admin)); err != nil {
					t.Fatal(err)
				}
				// The copy retains the backlink. Its common directory still
				// needs to resolve to the clone from the new location.
				writeFile(t, filepath.Join(copiedAdmin, "commondir"), filepath.Join(parent, ".git")+"\n")
				writeFile(t, gitfile, "gitdir: "+copiedAdmin+"\n")
			case "symlinked backlink":
				link = filepath.Join(admin, "gitdir")
			case "symlinked gitfile":
				link = gitfile
			case "missing admin directory":
				writeFile(t, gitfile, "gitdir: "+filepath.Join(filepath.Dir(admin), "missing")+"\n")
			}
			if link != "" {
				target := filepath.Join(rig.g.root, "link-target")
				if err := os.Rename(link, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			checkNestedProofRefusal(t, rig, rig.r, child, tc.refusal)
		})
	}
}

// Rescue can prepend Git configuration overrides before -C.
func rescueTestGitArgs(args []string) []string {
	for len(args) >= 2 && args[0] == "-c" && strings.Contains(args[1], "=") {
		args = args[2:]
	}
	return args
}

// Run real Git for every command except the selected proof query. The changed
// answer models Git seeing different paths than the filesystem proof did.
type rescueProofRunner struct {
	Runner
	worktree, option, path string
}

func (r rescueProofRunner) Run(ctx context.Context, cmd Cmd) (Result, error) {
	args := rescueTestGitArgs(cmd.Args)
	if slices.Equal(args, []string{"-C", r.worktree, "rev-parse", r.option}) {
		return Result{Stdout: []byte(r.path + "\n")}, nil
	}
	return r.Runner.Run(ctx, cmd)
}

func TestRescueRefusesRegisteredNestedWorktreeGitPaths(t *testing.T) {
	for _, tc := range []struct{ option, refusal string }{
		{"--show-toplevel", "cannot verify Git's nested worktree top level"},
		{"--absolute-git-dir", "cannot verify Git's nested worktree admin directory"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			rig := newNestedRescueRig(t)
			child := rig.addNestedWorktree(t, rig.ws.Clone, "child", "child")
			runner := rescueProofRunner{Runner: rig.r, worktree: child, option: tc.option, path: rig.ws.Clone}
			checkNestedProofRefusal(t, rig, runner, child, tc.refusal)
		})
	}
}

func checkNestedProofRefusal(t *testing.T, rig rescueRig, runner Runner, child, refusal string) {
	t.Helper()
	entries, err := worktreeEntries(t.Context(), rig.r, rig.s, rig.ws.Clone)
	if err != nil || !slices.Contains(entries, worktreeEntry{path: child}) {
		t.Fatalf("expected a non-prunable child registration at %s, got %+v, %v", child, entries, err)
	}
	rep := rig.rescueWithRunner(t, runner)
	w := rig.worktree(t, rep, child)
	if rep.OK || rep.CleanAndPushed || w.Refused != refusal || w.RescueBranch != "" {
		t.Fatalf("wanted %q: child %+v, report %+v", refusal, w, rep)
	}
}

func TestRescueRefusesLockedNestedWorktreeWithUnreadableIndex(t *testing.T) {
	rig := newNestedRescueRig(t)
	child := rig.addNestedWorktree(t, rig.ws.Clone, "child", "child")
	env := rig.g.env
	gitRun(t, env, rig.ws.Clone, "worktree", "lock", child)
	admin := gitRun(t, env, child, "rev-parse", "--absolute-git-dir")
	index := filepath.Join(admin, "index")
	if err := os.Rename(index, filepath.Join(rig.g.root, "saved-index")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(index, 0o700); err != nil {
		t.Fatal(err)
	}
	rep := rig.rescue(t)
	w := rig.worktree(t, rep, child)
	if rep.OK || rep.CleanAndPushed || w.Refused == "" || w.RescueBranch != "" || !exists(filepath.Join(admin, "locked")) {
		t.Fatalf("child %+v, report %+v", w, rep)
	}
}

func TestRescueRefusesAliasedNestedWorktreeRegistrations(t *testing.T) {
	rig := newNestedRescueRig(t)
	child := rig.addNestedWorktree(t, rig.ws.Clone, "child", "child")
	admin := gitRun(t, rig.g.env, child, "rev-parse", "--absolute-git-dir")
	alias := filepath.Join(filepath.Dir(admin), "alias")
	// Two list entries with different spellings of the same root cannot both
	// correspond to the gitfile there.
	aliasPath := filepath.Dir(child) + "/./" + filepath.Base(child)
	writeFile(t, filepath.Join(alias, "gitdir"), aliasPath+"/.git\n")
	for _, name := range []string{"HEAD", "commondir"} {
		writeFile(t, filepath.Join(alias, name), string(rescueTestFile(t, filepath.Join(admin, name))))
	}
	writeFile(t, filepath.Join(child, "unsaved.txt"), "work")
	rep := rig.rescue(t)
	w := rig.worktree(t, rep, child)
	if rep.OK || rep.CleanAndPushed || !strings.Contains(w.Refused, "multiple registrations") || w.RescueBranch != "" {
		t.Fatalf("child %+v, report %+v", w, rep)
	}
}

func TestRescueOmitsAnAbsentPrunableNestedWorktree(t *testing.T) {
	rig := newNestedRescueRig(t)
	child := rig.addNestedWorktree(t, rig.ws.Clone, "child", "child")
	gitRun(t, rig.g.env, child, "commit", "--allow-empty", "-qm", "local branch")
	if err := os.Rename(child, filepath.Join(rig.g.root, "moved-child")); err != nil {
		t.Fatal(err)
	}
	rep := rig.rescue(t)
	if !rep.OK || rep.CleanAndPushed || len(rep.Repos[0].Worktrees) != 2 || refNames(rep.Repos[0].UnpushedRefs) != "refs/heads/child" {
		t.Fatalf("report %+v", rep)
	}
}

func TestRescueRefusesPrunableNestedWorktreeWithRemainingPath(t *testing.T) {
	rig := newNestedRescueRig(t)
	child := rig.addNestedWorktree(t, rig.ws.Clone, "child", "child")
	if err := os.Remove(filepath.Join(child, ".git")); err != nil {
		t.Fatal(err)
	}
	rep := rig.rescue(t)
	w := rig.worktree(t, rep, child)
	if rep.OK || rep.CleanAndPushed || w.Refused != "a prunable nested worktree still has a path" {
		t.Fatalf("child %+v, report %+v", w, rep)
	}
}

func TestRescueNestedWorktreeLeavesOrdinaryUntrackedPathsToGit(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent, env := rig.ws.Clone, rig.g.env
	_ = rig.addNestedWorktree(t, parent, "child", "child")
	want := map[string]string{
		"scratch/bare-looking/HEAD":          "plain file",
		"scratch/bare-looking/objects/notes": "objects notes",
		"scratch/bare-looking/refs/notes":    "refs notes",
		"scratch/stale-gitfile/payload.txt":  "ordinary untracked work",
	}
	for name, contents := range want {
		writeFile(t, filepath.Join(parent, name), contents)
	}
	writeFile(t, filepath.Join(parent, "scratch/stale-gitfile/.git"), "gitdir: ../missing-admin\n")
	unreadable := filepath.Join(parent, "scratch", "unreadable")
	writeFile(t, filepath.Join(unreadable, "notes.txt"), "Git skips this directory when it cannot read it")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })

	rep := rig.rescue(t)
	p := rig.worktree(t, rep, parent)
	if !rep.OK || rep.CleanAndPushed || p.Refused != "" || !p.Dirty || p.RescueBranch == "" {
		t.Fatalf("parent %+v, report %+v", p, rep)
	}
	restored := rig.restoreNestedBundle(t, rep)
	ref := "refs/rescued/heads/" + p.RescueBranch
	for name, contents := range want {
		if got := gitRun(t, env, restored, "show", ref+":"+name); got != contents {
			t.Errorf("restored %q = %q, want %q", name, got, contents)
		}
	}
}

func TestRescueRefusesNestedWorktreeOverlappingTrackedPath(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent, env := rig.ws.Clone, rig.g.env
	name := ".claude/worktrees/child/old.txt"
	writeFile(t, filepath.Join(parent, name), "tracked in the parent")
	gitRun(t, env, parent, "add", name)
	gitRun(t, env, parent, "commit", "-qm", "track a path below the future child")
	gitRun(t, env, parent, "rm", "-q", name)
	// The path is absent from the index but still tracked in HEAD.
	_ = rig.addNestedWorktree(t, parent, "child", "child")
	rep := rig.rescue(t)
	w := rig.worktree(t, rep, parent)
	if rep.OK || rep.CleanAndPushed || !strings.Contains(w.Refused, "overlaps tracked path") || w.RescueBranch != "" {
		t.Fatalf("parent %+v, report %+v", w, rep)
	}
}

func TestRescueRefusesNestedRootReplacedAfterDiscovery(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent := rig.ws.Worktree
	child := rig.addNestedWorktree(t, parent, "child", "child")
	gitfile := rescueTestFile(t, filepath.Join(child, ".git"))
	writeFile(t, filepath.Join(parent, "parent.txt"), "parent snapshot")
	swapped := false
	runner := &hookRunner{Runner: rig.r, hook: func(_ context.Context, cmd Cmd) (bool, error) {
		args := rescueTestGitArgs(cmd.Args)
		if !swapped && len(args) > 2 && args[0] == "-C" && args[1] == parent && slices.Contains(args[2:], "status") {
			swapped = true
			if err := os.Rename(child, filepath.Join(rig.g.root, "original-child")); err != nil {
				t.Fatal(err)
			}
			// The new inode has the same gitfile and admin backlink as before.
			writeFile(t, filepath.Join(child, ".git"), string(gitfile))
			writeFile(t, filepath.Join(child, "replacement.txt"), "replacement files")
		}
		return false, nil
	}}
	rep := rig.rescueWithRunner(t, runner)
	w := rig.worktree(t, rep, child)
	if !swapped || rep.OK || rep.CleanAndPushed || !strings.Contains(w.Refused, "changed during rescue") || w.RescueBranch != "" {
		t.Fatalf("child %+v, report %+v", w, rep)
	}
	if p := rig.worktree(t, rep, parent); p.Refused != "" || p.RescueBranch == "" || rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified {
		t.Fatalf("parent %+v, report %+v", p, rep)
	}
}

func TestRescueRechecksNestedAdminDirectoryAfterChildSnapshot(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent, env := rig.ws.Clone, rig.g.env
	child := rig.addNestedWorktree(t, parent, "child", "child")
	gitRun(t, env, parent, "push", "-q", "origin", "child")
	admin := gitRun(t, env, child, "rev-parse", "--absolute-git-dir")
	swapped := false
	runner := &hookRunner{Runner: rig.r, hook: func(_ context.Context, cmd Cmd) (bool, error) {
		args := rescueTestGitArgs(cmd.Args)
		if !swapped && len(args) > 2 && args[0] == "-C" && args[1] == child && slices.Contains(args[2:], "status") {
			swapped = true
			original := filepath.Join(rig.g.root, "original-admin")
			if err := os.Rename(admin, original); err != nil {
				t.Fatal(err)
			}
			// Preserve the path and contents. The original directory inode
			// stays alive at its new path until the fixture is cleaned up.
			if err := os.CopyFS(admin, os.DirFS(original)); err != nil {
				t.Fatal(err)
			}
		}
		return false, nil
	}}
	rep := rig.rescueWithRunner(t, runner)
	w := rig.worktree(t, rep, child)
	if !swapped || rep.OK || rep.CleanAndPushed || w.Refused != "the nested worktree changed during rescue" || w.Dirty || w.RescueBranch != "" {
		t.Fatalf("child %+v, report %+v", w, rep)
	}
}

func TestRescueCapsNestedWorktreeUntrackedBytes(t *testing.T) {
	rig := newNestedRescueRig(t)
	parent := rig.ws.Clone
	child := rig.addNestedWorktree(t, parent, "child", "child")
	writeFile(t, filepath.Join(parent, "parent.txt"), "parent's own untracked bytes")
	big := filepath.Join(child, "big.bin")
	writeFile(t, big, "")
	const limit = 50 << 20
	if err := os.Truncate(big, limit); err != nil {
		t.Fatal(err)
	}
	rep := rig.rescue(t)
	w := rig.worktree(t, rep, child)
	if !rep.OK || rep.CleanAndPushed || w.Refused != "" || w.RescueBranch == "" {
		t.Fatalf("at the cap: child %+v, report %+v", w, rep)
	}
	restored := rig.restoreNestedBundle(t, rep)
	if size := gitRun(t, rig.g.env, restored, "cat-file", "-s", "refs/rescued/heads/"+w.RescueBranch+":big.bin"); size != strconv.Itoa(limit) {
		t.Errorf("restored blob size %s, want %d", size, limit)
	}
	if err := os.Truncate(big, limit+1); err != nil {
		t.Fatal(err)
	}
	rep = rig.rescue(t)
	w = rig.worktree(t, rep, child)
	if rep.OK || rep.CleanAndPushed || !strings.Contains(w.Refused, "untracked files (cap 50 MiB)") || w.RescueBranch != "" {
		t.Fatalf("over the cap: child %+v, report %+v", w, rep)
	}
	if p := rig.worktree(t, rep, parent); p.Refused != "" || p.RescueBranch == "" || rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified {
		t.Fatalf("parent %+v, report %+v", p, rep)
	}
}

func TestRescueRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, rig rescueRig)
		want  string
	}{
		{"nested repo", func(t *testing.T, rig rescueRig) {
			gitRun(t, rig.g.env, rig.ws.Worktree, "init", "-q", "inner")
			writeFile(t, filepath.Join(rig.ws.Worktree, "inner", "f"), "f")
		}, "untracked nested git repo"},
		{"too big", func(t *testing.T, rig rescueRig) {
			old := rescueUntrackedCap
			rescueUntrackedCap = 10
			t.Cleanup(func() { rescueUntrackedCap = old })
			writeFile(t, filepath.Join(rig.ws.Worktree, "big.bin"), strings.Repeat("x", 100))
		}, "untracked files (cap"},
		{"merge in progress", func(t *testing.T, rig rescueRig) {
			writeFile(t, filepath.Join(rig.ws.Worktree, "README.md"), "conflict\n")
			gd := gitRun(t, rig.g.env, rig.ws.Worktree, "rev-parse", "--absolute-git-dir")
			writeFile(t, filepath.Join(gd, "MERGE_HEAD"), gitRun(t, rig.g.env, rig.ws.Worktree, "rev-parse", "HEAD")+"\n")
		}, "merge or rebase is in progress"},
		{"rebase in progress", func(t *testing.T, rig rescueRig) {
			gd := gitRun(t, rig.g.env, rig.ws.Worktree, "rev-parse", "--absolute-git-dir")
			writeFile(t, filepath.Join(gd, "rebase-merge", "head-name"), rig.ws.Branch)
		}, "merge or rebase is in progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRescueRig(t)
			tc.setup(t, rig)
			rep := rig.rescue(t)
			w := rig.worktree(t, rep, rig.ws.Worktree)
			if rep.OK || rep.CleanAndPushed || !strings.Contains(w.Refused, tc.want) || w.RescueBranch != "" {
				t.Errorf("report ok=%v, worktree %+v, want refused %q", rep.OK, w, tc.want)
			}
		})
	}
}

func TestRescueAndSubmodules(t *testing.T) {
	rig := newRescueRig(t)
	env := append(append([]string(nil), rig.g.env...), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=protocol.file.allow", "GIT_CONFIG_VALUE_0=always")
	lib := filepath.Join(rig.g.root, "remote", "lib")
	gitRun(t, env, rig.g.root, "init", "-q", "-b", "main", lib)
	writeFile(t, filepath.Join(lib, "lib.txt"), "lib\n")
	gitRun(t, env, lib, "add", "lib.txt")
	gitRun(t, env, lib, "commit", "-q", "-m", "lib")
	wt := rig.ws.Worktree
	gitRun(t, env, wt, "submodule", "add", "-q", "file://"+lib, "lib")
	gitRun(t, env, wt, "commit", "-q", "-m", "add lib")
	gitRun(t, env, wt, "push", "-q", "origin", rig.ws.Branch)
	sub := filepath.Join(wt, "lib")
	refused := func(t *testing.T, want string) {
		t.Helper()
		rep := rig.rescue(t)
		w := rig.worktree(t, rep, wt)
		switch {
		case want == "" && (!rep.OK || w.Refused != ""):
			t.Errorf("a clean submodule was refused: %q", w.Refused)
		case want != "" && (rep.OK || !strings.Contains(w.Refused, want) || w.RescueBranch != ""):
			t.Errorf("ok=%v refused=%q, want %q", rep.OK, w.Refused, want)
		}
		// The clone's main checkout never initialized it.
		if m := rig.worktree(t, rep, rig.ws.Clone); m.Refused != "" {
			t.Errorf("main checkout refused: %q", m.Refused)
		}
	}

	t.Run("clean", func(t *testing.T) { refused(t, "") })
	t.Run("dirty", func(t *testing.T) {
		writeFile(t, filepath.Join(sub, "lib.txt"), "edited inside the submodule\n")
		refused(t, "submodule lib has uncommitted changes")
		gitRun(t, env, sub, "checkout", "-q", "--", "lib.txt")
	})
	t.Run("stash", func(t *testing.T) {
		writeFile(t, filepath.Join(sub, "lib.txt"), "stashed\n")
		gitRun(t, env, sub, "stash", "push", "-q")
		refused(t, "submodule lib has a stash")
		gitRun(t, env, sub, "stash", "clear")
	})
	t.Run("drifted", func(t *testing.T) {
		writeFile(t, filepath.Join(sub, "more.txt"), "more\n")
		gitRun(t, env, sub, "add", "more.txt")
		gitRun(t, env, sub, "commit", "-q", "-m", "local only")
		refused(t, "submodule lib is not at its recorded commit")
	})
	t.Run("unpushed at the recorded commit", func(t *testing.T) {
		gitRun(t, env, wt, "add", "lib")
		gitRun(t, env, wt, "commit", "-q", "-m", "bump lib")
		refused(t, "submodule lib has commits its origin lacks")
	})
}

func TestRescueWithoutOrigin(t *testing.T) {
	rig := newRescueRig(t)
	if err := os.RemoveAll(rig.g.remote); err != nil {
		t.Fatal(err)
	}
	rep := rig.rescue(t)
	if !rep.OK || rep.CleanAndPushed || rep.Repos[0].Fetched || rep.Repos[0].FetchError == "" {
		t.Errorf("report %+v", rep.Repos[0])
	}
}

func TestRescueLock(t *testing.T) {
	s := testSettings(t, t.TempDir())
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(s.statePath(rescueLockFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Rescue(context.Background(), &fakeRunner{}, s, "s", rescueNow, RescueOptions{}); err == nil || !strings.Contains(err.Error(), "another rescue") {
		t.Errorf("err = %v", err)
	}
	unlock()
	rep, err := Rescue(context.Background(), &fakeRunner{}, s, "s", rescueNow, RescueOptions{})
	if err != nil || !rep.OK || len(rep.Repos) != 0 {
		t.Errorf("no repos: %+v %v", rep, err)
	}
}

// A volume no pod wrote to holds an empty lost+found and the shared volume's
// mount point, and nothing else. The rescue proves that, and writes nothing
// (D-55). Anything more is not empty.
func TestRescueOfAnEmptyVolume(t *testing.T) {
	mounted := true
	old := sharedIsMounted
	sharedIsMounted = func(string, string) error {
		if !mounted {
			return os.ErrNotExist
		}
		return nil
	}
	t.Cleanup(func() { sharedIsMounted = old })

	fresh := func(t *testing.T) Settings {
		t.Helper()
		home := t.TempDir()
		s := testSettings(t, home)
		for _, d := range []string{filepath.Join(home, lostAndFound), s.SharedDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// The shared volume's own content is not the session volume's.
		writeFile(t, filepath.Join(s.SharedDir, "rescue", "other", "x"), "x")
		return s
	}
	rescue := func(t *testing.T, s Settings) protocol.RescueReport {
		t.Helper()
		rep, err := Rescue(context.Background(), &fakeRunner{}, s, "s-1", rescueNow, RescueOptions{StopAgent: true})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}

	s := fresh(t)
	rep := rescue(t, s)
	if !rep.VolumeEmpty || !rep.OK || !rep.CleanAndPushed || len(rep.Repos) != 0 || rep.Session != "s-1" || rep.Stamp != "20261006-1730" {
		t.Errorf("report %+v", rep)
	}
	if rep.Agent == nil || rep.Agent.WasRunning || rep.Agent.Running {
		t.Errorf("agent %+v", rep.Agent)
	}
	if _, err := os.Stat(s.StateDir); !os.IsNotExist(err) {
		t.Errorf("the rescue wrote its state dir to an empty volume: %v", err)
	}
	if rep2 := rescue(t, s); !rep2.VolumeEmpty {
		t.Error("a second rescue of the empty volume did not find it empty")
	}

	for name, edit := range map[string]func(*testing.T, Settings){
		"a file":                  func(t *testing.T, s Settings) { writeFile(t, filepath.Join(s.Home, ".bash_history"), "ls\n") },
		"agentd's state":          func(t *testing.T, s Settings) { _ = os.MkdirAll(s.StateDir, 0o700) },
		"lost+found holds a file": func(t *testing.T, s Settings) { writeFile(t, filepath.Join(s.Home, lostAndFound, "#1234"), "x") },
		"lost+found is a file": func(t *testing.T, s Settings) {
			_ = os.Remove(filepath.Join(s.Home, lostAndFound))
			writeFile(t, filepath.Join(s.Home, lostAndFound), "x")
		},
		"the shared dir is not mounted": func(*testing.T, Settings) { mounted = false },
	} {
		t.Run(name, func(t *testing.T) {
			mounted = true
			t.Cleanup(func() { mounted = true })
			s := fresh(t)
			edit(t, s)
			if rep := rescue(t, s); rep.VolumeEmpty {
				t.Errorf("found empty: %+v", rep)
			}
		})
	}
}

// A remote session's pod-owned login lives in $HOME/.claude/.credentials.json.
// The rescue copies repositories only, so nothing of it reaches the report or
// anything under the shared volume the bundle is written to (Story110 T03).
func TestRescueNeverCarriesThePodsClaudeLogin(t *testing.T) {
	rig := newRescueRig(t)
	writeCredentials(t, rig.s, 0)
	writeFile(t, filepath.Join(rig.s.ClaudeConfigDir, ".credentials.json.tmp.abc123"), canaryAccess+canaryRefresh)
	rep := rig.rescue(t)
	if !rep.OK {
		t.Fatalf("report %+v", rep)
	}
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "canary") {
		t.Error("the rescue report carries a token")
	}
	err = filepath.WalkDir(rig.s.SharedDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(b), "canary") || strings.HasSuffix(path, ".credentials.json") {
			t.Errorf("%s carries the pod's login", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
