package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
	rep, err := Rescue(context.Background(), rig.r, rig.s, "demo-1006-170000", rescueNow, RescueOptions{})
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

func TestRescueUsesImageGitWithSessionToolsOnPath(t *testing.T) {
	if _, err := os.Stat(imageGitPath); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("image Git is unavailable at %s", imageGitPath)
	} else if err != nil {
		t.Fatal(err)
	}
	rig := newRescueRig(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nprintf invoked > \"$0.invoked\"\nexit 125\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	rig.r.BaseEnv = gitTestEnv(rig.s.Home)

	clean := rig.strictRescue(t)
	if !clean.OK || !clean.CleanAndPushed || clean.Bundle != nil || clean.StrictHome == nil || clean.StrictHome.Refused != "" {
		t.Fatalf("clean rescue: %+v", clean)
	}
	writeFile(t, filepath.Join(rig.ws.Worktree, "notes.md"), "unsaved work\n")
	dirty := rig.strictRescue(t)
	if !dirty.OK || dirty.CleanAndPushed || dirty.Bundle == nil || len(dirty.Repos) != 1 {
		t.Fatalf("dirty rescue: %+v", dirty)
	}
	if b := dirty.Repos[0].Bundle; b == nil || !b.Verified || len(b.Refs) != 1 {
		t.Fatalf("rescue bundle: %+v", b)
	}
	if _, err := os.Stat(filepath.Join(bin, "git.invoked")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("PATH fixture git was invoked or could not be checked: %v", err)
	}
}

func TestRescueIgnoresConfiguredFSMonitorAndHooks(t *testing.T) {
	rig := newRescueRig(t)
	wt, env := rig.ws.Worktree, rig.g.env
	fixture := t.TempDir()
	monitor := filepath.Join(fixture, "fsmonitor")
	// This monitor claims there have been no changes since its last token.
	if err := os.WriteFile(monitor, []byte("#!/bin/sh\nprintf 'fixture-token\\000'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, env, wt, "config", "--local", "core.fsmonitor", monitor)
	gitRun(t, env, wt, "config", "--local", "core.fsmonitorHookVersion", "2")
	gitRun(t, env, wt, "status", "--porcelain=v1") // Prime the clean index.

	hook := filepath.Join(fixture, "reference-transaction")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nprintf invoked > \"$0.invoked\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, env, wt, "config", "--local", "core.hooksPath", fixture)
	writeFile(t, filepath.Join(wt, "README.md"), "edited despite fsmonitor\n")

	rep := rig.rescue(t)
	if _, err := os.Stat(hook + ".invoked"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("reference-transaction hook was invoked or could not be checked: %v", err)
	}
	w := rig.worktree(t, rep, wt)
	if !rep.OK || rep.CleanAndPushed || !w.Dirty || w.RescueBranch == "" {
		t.Fatalf("rescue did not capture the tracked edit: report %+v, worktree %+v", rep, w)
	}
	if got := gitRun(t, env, wt, "show", "refs/heads/"+w.RescueBranch+":README.md"); got != "edited despite fsmonitor" {
		t.Errorf("rescued README.md = %q", got)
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
