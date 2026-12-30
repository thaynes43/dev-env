package agentd

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func cloneSession(name string) protocol.Session {
	return protocol.Session{Name: name, Repo: "demo", Agent: protocol.AgentClaude, Mode: protocol.ModeTask, Model: "claude-opus-5-5", Prompt: "p"}
}

// failOriginFetch keeps local git operations real while origin is unavailable.
func failOriginFetch(r ExecRunner) *fakeRunner {
	return &fakeRunner{handle: func(c Cmd) (Result, error) {
		if c.Name == "git" && len(c.Args) > 2 && slices.Equal(c.Args[2:], originFetchArgs("--prune")) {
			return Result{}, &CmdError{Name: "git", Sub: "fetch", ExitCode: 128, Stderr: "fatal: origin unavailable"}
		}
		return r.Run(context.Background(), c)
	}}
}

func TestPrepareRepoRefusesNewBranchAfterFailedFetch(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1009-100000")
	// First boot stopped after cloning, before either the branch or worktree
	// existed. The next boot must not use that clone's stale origin/main.
	if _, err := cloneRepo(context.Background(), r, s, sess.Repo, s.ClonePath(sess.Repo)); err != nil {
		t.Fatal(err)
	}
	f := failOriginFetch(r)
	for _, base := range []string{"", "origin/main", "refs/remotes/origin/main"} {
		sess.Base = base
		ws, step := PrepareRepo(context.Background(), f, s, sess)
		if step.State != StepFail || !strings.Contains(strings.Join(step.Notes, "\n"), "refusing a new session branch from") {
			t.Fatalf("base %q: %s %q", base, step.State, step.Notes)
		}
		if exists(ws.Worktree) {
			t.Error("failed fetch created a worktree")
		}
		if refs := gitRun(t, g.env, ws.Clone, "for-each-ref", "--format=%(refname)", "refs/heads/"+ws.Branch); refs != "" {
			t.Errorf("failed fetch created a branch: %s", refs)
		}
	}
	for _, c := range f.calls {
		if len(c.Args) > 3 && c.Args[2] == "worktree" {
			t.Errorf("failed fresh boot changed worktree metadata: %v", c.Args)
		}
	}
}

func TestPrepareRepoFreshReusedCloneFetchesAndPinsBase(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1009-100001")
	if _, err := cloneRepo(context.Background(), r, s, sess.Repo, s.ClonePath(sess.Repo)); err != nil {
		t.Fatal(err)
	}
	old := gitRun(t, g.env, g.seed, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(g.seed, "new.txt"), "new\n")
	gitRun(t, g.env, g.seed, "add", "new.txt")
	gitRun(t, g.env, g.seed, "commit", "-q", "-m", "new origin tip")
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
	tip := gitRun(t, g.env, g.seed, "rev-parse", "HEAD")
	added := false
	f := &fakeRunner{handle: func(c Cmd) (Result, error) {
		if c.Name == "git" && len(c.Args) > 4 && c.Args[2] == "worktree" && c.Args[3] == "add" {
			added = true
			if base := c.Args[len(c.Args)-1]; base != tip {
				t.Errorf("worktree add base = %q, want fetched commit %s", base, tip)
			}
			// A moving ref cannot change the commit selected for this task.
			gitRun(t, g.env, s.ClonePath(sess.Repo), "update-ref", "refs/remotes/origin/main", old)
		}
		return r.Run(context.Background(), c)
	}}
	ws, step := PrepareRepo(context.Background(), f, s, sess)
	if step.State != StepOK || ws.Head != tip || !added {
		t.Fatalf("head %s, want %s; added %v, %s %q", ws.Head, tip, added, step.State, step.Notes)
	}
}

func TestPrepareRepoOfflineWorktreePreservesWIP(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1009-100002")
	ws, step := PrepareRepo(context.Background(), r, s, sess)
	if step.State != StepOK {
		t.Fatal(step.Notes)
	}
	writeFile(t, filepath.Join(ws.Worktree, "README.md"), "staged\n")
	gitRun(t, g.env, ws.Worktree, "add", "README.md")
	writeFile(t, filepath.Join(ws.Worktree, "README.md"), "unstaged\n")
	writeFile(t, filepath.Join(ws.Worktree, "untracked.txt"), "untracked\n")
	before := gitRun(t, g.env, ws.Worktree, "status", "--porcelain=v1")
	index := gitRun(t, g.env, ws.Worktree, "show", ":README.md")
	// A resumed workspace never needs its original base or rescue again.
	sess.Base = "origin/no-longer-present"
	sess.Restore = "old-session/20261008-0024"
	ws2, step := PrepareRepo(context.Background(), failOriginFetch(r), s, sess)
	if step.State != StepWarn || ws2.Head != ws.Head || !strings.Contains(strings.Join(step.Notes, "\n"), "WARN fetch failed; preserving the existing worktree") {
		t.Fatalf("head %s, want %s; %s %q", ws2.Head, ws.Head, step.State, step.Notes)
	}
	if got := gitRun(t, g.env, ws.Worktree, "status", "--porcelain=v1"); got != before {
		t.Errorf("WIP changed: %q, want %q", got, before)
	}
	if got := gitRun(t, g.env, ws.Worktree, "show", ":README.md"); got != index {
		t.Errorf("index changed: %q, want %q", got, index)
	}
	for file, want := range map[string]string{"README.md": "unstaged\n", "untracked.txt": "untracked\n"} {
		if data, err := os.ReadFile(filepath.Join(ws.Worktree, file)); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", file, data, err, want)
		}
	}
}

func TestPrepareRepoOfflineBranchRecoveryIgnoresOldBaseAndRescue(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1009-100003")
	ws, step := PrepareRepo(context.Background(), r, s, sess)
	if step.State != StepOK {
		t.Fatal(step.Notes)
	}
	writeFile(t, filepath.Join(ws.Worktree, "work.txt"), "retained\n")
	gitRun(t, g.env, ws.Worktree, "add", "work.txt")
	gitRun(t, g.env, ws.Worktree, "commit", "-q", "-m", "retained work")
	tip := gitRun(t, g.env, ws.Worktree, "rev-parse", "HEAD")
	if err := os.RemoveAll(ws.Worktree); err != nil {
		t.Fatal(err)
	}
	sess.Base = "origin/no-longer-present"
	sess.Restore = "old-session/20261008-0024"
	ws, step = PrepareRepo(context.Background(), failOriginFetch(r), s, sess)
	if step.State != StepWarn || ws.Head != tip || !strings.Contains(strings.Join(step.Notes, "\n"), "WARN fetch failed; recovering the existing session branch") {
		t.Fatalf("head %s, want %s; %s %q", ws.Head, tip, step.State, step.Notes)
	}
	if got := gitRun(t, g.env, ws.Worktree, "show", "HEAD:work.txt"); got != "retained" {
		t.Errorf("recovered work = %q", got)
	}
}

func TestPrepareRepoFreshThenReuse(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1006-120000")
	ctx := context.Background()

	ws, step := PrepareRepo(ctx, r, s, sess)
	if step.State != StepOK {
		t.Fatalf("first boot: %s %q", step.State, step.Notes)
	}
	if !strings.Contains(strings.Join(step.Notes, "\n"), "no GitHub token") {
		t.Errorf("notes lack the missing-token note: %q", step.Notes)
	}
	if ws.Clone != filepath.Join(s.Home, "repos", "demo") || ws.Worktree != filepath.Join(s.Home, "work", sess.Name) || ws.Branch != "agent/"+sess.Name {
		t.Errorf("workspace = %+v", ws)
	}
	main := gitRun(t, g.env, g.remote, "rev-parse", "main")
	if ws.Head != main {
		t.Errorf("head %s, want origin main %s", ws.Head, main)
	}
	if got := gitRun(t, g.env, ws.Worktree, "rev-parse", "--abbrev-ref", "HEAD"); got != ws.Branch {
		t.Errorf("worktree branch = %s", got)
	}
	if got := gitRun(t, g.env, ws.Clone, "config", "remote.origin.partialclonefilter"); got != "blob:none" {
		t.Errorf("partial clone filter = %q", got)
	}
	if _, err := os.Stat(filepath.Join(s.Home, "repos", ".demo.agentd-clone")); !isNotExist(err) {
		t.Errorf("temporary clone dir left: %v", err)
	}

	// A resume on the same volume: the origin moved on; agentd fetches and
	// reuses the worktree as it is.
	writeFile(t, filepath.Join(g.seed, "b.txt"), "b\n")
	gitRun(t, g.env, g.seed, "add", "b.txt")
	gitRun(t, g.env, g.seed, "commit", "-q", "-m", "second")
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
	ws2, step := PrepareRepo(ctx, r, s, sess)
	if step.State != StepOK || !strings.Contains(strings.Join(step.Notes, "\n"), "reused the worktree") {
		t.Fatalf("second boot: %s %q", step.State, step.Notes)
	}
	if ws2.Head != main {
		t.Errorf("the reused worktree moved: %s", ws2.Head)
	}
	if got := gitRun(t, g.env, ws.Clone, "rev-parse", "origin/main"); got == main {
		t.Error("the clone was not fetched")
	}
}

// The boot fetch of a reused clone never applies its configured refspecs: a
// mirroring remote.origin.fetch with --prune deleted the session branch and
// every local branch origin lacks.
func TestPrepareRepoReuseFetchKeepsLocalBranches(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1006-120000")
	ctx := context.Background()
	ws, step := PrepareRepo(ctx, r, s, sess)
	if step.State != StepOK {
		t.Fatalf("first boot: %s %q", step.State, step.Notes)
	}
	writeFile(t, filepath.Join(ws.Worktree, "work.txt"), "work\n")
	gitRun(t, g.env, ws.Worktree, "add", "work.txt")
	gitRun(t, g.env, ws.Worktree, "commit", "-q", "-m", "work")
	work := gitRun(t, g.env, ws.Worktree, "rev-parse", "HEAD")
	gitRun(t, g.env, ws.Clone, "branch", "local-only", work)
	gitRun(t, g.env, ws.Clone, "update-ref", "refs/remotes/origin/gone", work)
	gitRun(t, g.env, ws.Clone, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/heads/*")
	gitRun(t, g.env, ws.Clone, "switch", "-q", "--detach")
	writeFile(t, filepath.Join(g.seed, "b.txt"), "b\n")
	gitRun(t, g.env, g.seed, "add", "b.txt")
	gitRun(t, g.env, g.seed, "commit", "-q", "-m", "second")
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
	moved := gitRun(t, g.env, g.seed, "rev-parse", "HEAD")

	ws2, step := PrepareRepo(ctx, r, s, sess)
	if step.State != StepOK || !strings.Contains(strings.Join(step.Notes, "\n"), "reused the clone and fetched origin") {
		t.Fatalf("second boot: %s %q", step.State, step.Notes)
	}
	if ws2.Head != work {
		t.Errorf("head %s, want the session's work %s", ws2.Head, work)
	}
	for ref, want := range map[string]string{
		"refs/heads/" + ws.Branch: work, "refs/heads/local-only": work,
		"refs/remotes/origin/main": moved, "refs/remotes/origin/gone": "",
	} {
		if got := refAt(t, g.env, ws.Clone, ref); got != want {
			t.Errorf("%s = %q, want %q", ref, got, want)
		}
	}
}

func TestPrepareRepoRecreatesWorktreeOnItsBranch(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1006-130000")
	ws, step := PrepareRepo(context.Background(), r, s, sess)
	if step.State != StepOK {
		t.Fatal(step.Notes)
	}
	writeFile(t, filepath.Join(ws.Worktree, "wip.txt"), "wip\n")
	gitRun(t, g.env, ws.Worktree, "add", "wip.txt")
	gitRun(t, g.env, ws.Worktree, "commit", "-q", "-m", "wip")
	tip := gitRun(t, g.env, ws.Worktree, "rev-parse", "HEAD")
	if err := os.RemoveAll(ws.Worktree); err != nil {
		t.Fatal(err)
	}

	ws2, step := PrepareRepo(context.Background(), r, s, sess)
	if step.State != StepOK || !strings.Contains(strings.Join(step.Notes, "\n"), "existing branch") {
		t.Fatalf("%s %q", step.State, step.Notes)
	}
	if ws2.Head != tip {
		t.Errorf("head %s, want the branch tip %s", ws2.Head, tip)
	}
}

func TestPrepareRepoLeavesAStrangerDirectory(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, r := g.settings(t)
	sess := cloneSession("demo-1006-140000")
	worktree := s.WorktreePath(sess.Name)
	writeFile(t, filepath.Join(worktree, "keep.txt"), "mine")
	_, step := PrepareRepo(context.Background(), r, s, sess)
	want := worktree + " was made before this task's first start (not a git worktree). Agentd left it as is and started nothing. Copy files after agent-run show lists its branch at a commit"
	if step.State != StepFail || len(step.Notes) == 0 || step.Notes[len(step.Notes)-1] != want {
		t.Fatalf("%s %q, want failure with %q", step.State, step.Notes, want)
	}
	if data := mustRead(t, filepath.Join(worktree, "keep.txt")); string(data) != "mine" {
		t.Error("the directory was touched")
	}
}

func TestEnsureWorktreeGenericRefusal(t *testing.T) {
	for _, guard := range []string{"launch record", "session branch", "git file", "git symlink", "local mode", "remote mode"} {
		t.Run(guard, func(t *testing.T) {
			ctx := context.Background()
			g := newGitFixture(t, "demo")
			s, r := g.settings(t)
			sess := cloneSession("demo-1006-140000")
			ws := protocol.Workspace{
				Clone:    s.ClonePath(sess.Repo),
				Worktree: s.WorktreePath(sess.Name),
				Branch:   "agent/" + sess.Name,
			}
			if _, err := cloneRepo(ctx, r, s, sess.Repo, ws.Clone); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(ws.Worktree, "keep.txt"), "mine\n")
			writeFile(t, filepath.Join(ws.Worktree, "sample.bin"), "\x00\xff\x05")
			gitPath := filepath.Join(ws.Worktree, ".git")
			switch guard {
			case "launch record":
				writeFile(t, s.statePath(launchFile), "{}\n")
			case "session branch":
				gitRun(t, g.env, ws.Clone, "branch", ws.Branch, "origin/main")
			case "git file":
				writeFile(t, gitPath, "gitdir: missing\n")
			case "git symlink":
				if err := os.Symlink("missing", gitPath); err != nil {
					t.Fatal(err)
				}
			case "local mode":
				sess.Mode = protocol.ModeLocal
			case "remote mode":
				sess.Mode = protocol.ModeRemote
			}

			entries, err := os.ReadDir(ws.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			paths := []string{ws.Worktree}
			for _, entry := range entries {
				paths = append(paths, filepath.Join(ws.Worktree, entry.Name()))
			}
			contents := func(path string, mode os.FileMode) string {
				t.Helper()
				if mode&os.ModeSymlink != 0 {
					target, err := os.Readlink(path)
					if err != nil {
						t.Fatal(err)
					}
					return target
				}
				if mode.IsRegular() {
					return string(mustRead(t, path))
				}
				return ""
			}
			type entryState struct {
				info os.FileInfo
				data string
			}
			before := make(map[string]entryState, len(paths))
			for _, path := range paths {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				before[path] = entryState{info, contents(path, info.Mode())}
			}

			_, err = ensureWorktree(ctx, r, s, ws, sess, nil)
			want := ws.Worktree + " exists and is not a git worktree; left as it is"
			if err == nil || err.Error() != want {
				t.Errorf("ensureWorktree: %v, want %q", err, want)
			}
			if after, err := os.ReadDir(ws.Worktree); err != nil || len(after) != len(entries) {
				t.Fatalf("worktree entries after refusal: %v, error: %v", after, err)
			}
			for path, old := range before {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				if !os.SameFile(old.info, info) || old.info.Mode() != info.Mode() {
					t.Errorf("%s was replaced or changed mode from %s to %s", path, old.info.Mode(), info.Mode())
				}
				if got := contents(path, info.Mode()); got != old.data {
					t.Errorf("%s changed from %q to %q", path, old.data, got)
				}
			}
		})
	}
}

// gitResumeSnapshot captures work and transient operation state using the
// current worktree's Git paths. A resume may fetch, but must change none of it.
func gitResumeSnapshot(t *testing.T, g gitFixture, ws protocol.Workspace) map[string]string {
	t.Helper()
	snapshot := map[string]string{
		"status":     gitRun(t, g.env, ws.Worktree, "status", "--porcelain=v1"),
		"HEAD":       gitRun(t, g.env, ws.Worktree, "rev-parse", "HEAD"),
		"branch tip": gitRun(t, g.env, ws.Worktree, "rev-parse", "refs/heads/"+ws.Branch),
		"conflicts":  gitRun(t, g.env, ws.Worktree, "ls-files", "--unmerged"),
	}
	for _, file := range []string{"README.md", "staged.txt", "untracked.txt", "chain.txt"} {
		data, err := os.ReadFile(filepath.Join(ws.Worktree, file))
		if !isNotExist(err) {
			if err != nil {
				t.Fatal(err)
			}
			snapshot["worktree/"+file] = string(data)
		}
	}
	for _, file := range []string{
		"HEAD", "index", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD",
		"rebase-merge/head-name", "rebase-merge/orig-head", "rebase-merge/onto", "rebase-merge/git-rebase-todo", "rebase-merge/done",
		"rebase-apply/head-name", "rebase-apply/orig-head", "rebase-apply/onto", "rebase-apply/next", "rebase-apply/last", "rebase-apply/patch",
		"BISECT_START", "BISECT_LOG", "BISECT_NAMES",
	} {
		path := gitRun(t, g.env, ws.Worktree, "rev-parse", "--path-format=absolute", "--git-path", file)
		data, err := os.ReadFile(path)
		if !isNotExist(err) {
			if err != nil {
				t.Fatal(err)
			}
			snapshot["git/"+file] = string(data)
		}
	}
	return snapshot
}

func TestPrepareRepoPreservesPendingOperationsAndCheckouts(t *testing.T) {
	for _, operation := range []string{"rebase", "rebase-apply", "bisect", "other branch", "detached", "merge", "cherry-pick", "revert", "am"} {
		t.Run(operation, func(t *testing.T) {
			g := newGitFixture(t, "demo")
			s, r := g.settings(t)
			sess := cloneSession("demo-1009-operation")
			ws, step := PrepareRepo(context.Background(), r, s, sess)
			if step.State != StepOK {
				t.Fatal(step.Notes)
			}
			base := ws.Head
			writeFile(t, filepath.Join(ws.Worktree, "README.md"), "local\n")
			gitRun(t, g.env, ws.Worktree, "commit", "-qam", "local work")
			warnCheckout := true
			switch operation {
			case "bisect":
				for i := 0; i < 2; i++ {
					writeFile(t, filepath.Join(ws.Worktree, "chain.txt"), fmt.Sprintf("%d\n", i))
					gitRun(t, g.env, ws.Worktree, "add", "chain.txt")
					gitRun(t, g.env, ws.Worktree, "commit", "-qm", "chain")
				}
				gitRun(t, g.env, ws.Worktree, "bisect", "start", "HEAD", base)
			case "other branch":
				gitRun(t, g.env, ws.Worktree, "checkout", "-qb", "owner-requested")
			case "detached":
				gitRun(t, g.env, ws.Worktree, "checkout", "-q", "--detach", base)
			default:
				writeFile(t, filepath.Join(g.seed, "README.md"), "upstream\n")
				gitRun(t, g.env, g.seed, "commit", "-qam", "upstream")
				gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
				gitRun(t, g.env, ws.Clone, "fetch", "-q", "origin")
				c := Cmd{Name: "git", Args: []string{"-C", ws.Worktree}}
				switch operation {
				case "rebase":
					c.Args = append(c.Args, "rebase", "origin/main")
				case "rebase-apply":
					c.Args = append(c.Args, "rebase", "--apply", "origin/main")
				case "merge", "cherry-pick", "revert":
					c.Args = append(c.Args, operation, "origin/main")
					warnCheckout = false
				case "am":
					patch := gitRun(t, g.env, g.seed, "format-patch", "-1", "--stdout")
					c.Args = append(c.Args, "am", "--quiet")
					c.Stdin = strings.NewReader(patch + "\n")
					warnCheckout = false
				}
				if _, err := r.Run(context.Background(), c); err == nil {
					t.Fatal("the fixture operation did not stop at a conflict")
				}
			}
			// Record real detached states, rather than only synthetic markers.
			if operation != "other branch" {
				_, err := r.Run(context.Background(), Cmd{Name: "git", Args: []string{"-C", ws.Worktree, "symbolic-ref", "--quiet", "HEAD"}})
				if warnCheckout && ExitCodeOf(err) != 1 || !warnCheckout && err != nil {
					t.Fatalf("unexpected fixture branch state: %v", err)
				}
			}
			writeFile(t, filepath.Join(ws.Worktree, "staged.txt"), "staged\n")
			gitRun(t, g.env, ws.Worktree, "add", "staged.txt")
			writeFile(t, filepath.Join(ws.Worktree, "untracked.txt"), "untracked\n")
			before := gitResumeSnapshot(t, g, ws)
			for _, offline := range []bool{false, true} {
				var runner Runner = r
				wantState := StepOK
				if offline {
					runner = failOriginFetch(r)
				}
				if warnCheckout || offline {
					wantState = StepWarn
				}
				resumed, step := PrepareRepo(context.Background(), runner, s, sess)
				if step.State != wantState || resumed.Head != before["HEAD"] {
					t.Fatalf("offline %v: head %s, want %s; %s %q", offline, resumed.Head, before["HEAD"], step.State, step.Notes)
				}
				if warnCheckout && !strings.Contains(strings.Join(step.Notes, "\n"), "expected session branch "+ws.Branch) {
					t.Errorf("offline %v: no branch warning: %q", offline, step.Notes)
				}
				if after := gitResumeSnapshot(t, g, ws); !maps.Equal(before, after) {
					for path, data := range before {
						if after[path] != data {
							t.Errorf("offline %v: resume changed %s", offline, path)
						}
					}
					if len(after) != len(before) {
						t.Errorf("offline %v: resume changed the set of worktree or operation files", offline)
					}
				}
			}
		})
	}
}

func TestPrepareRepoRejectsMismatchedWorktrees(t *testing.T) {
	for _, mismatch := range []string{"other clone", "broken git file", "missing branch ref", "symlink"} {
		t.Run(mismatch, func(t *testing.T) {
			g := newGitFixture(t, "demo")
			s, r := g.settings(t)
			sess := cloneSession("demo-1009-100004")
			ws, step := PrepareRepo(context.Background(), r, s, sess)
			if step.State != StepOK {
				t.Fatal(step.Notes)
			}
			var want string
			switch mismatch {
			case "other clone":
				if err := os.RemoveAll(ws.Worktree); err != nil {
					t.Fatal(err)
				}
				gitRun(t, g.env, g.root, "clone", "-q", g.remote, ws.Worktree)
				gitRun(t, g.env, ws.Worktree, "checkout", "-q", "-b", ws.Branch)
				want = ws.Worktree + " does not belong to the session's clone; left as it is"
			case "broken git file":
				writeFile(t, filepath.Join(ws.Worktree, ".git"), "gitdir: /missing-fixture-git\n")
				want = ws.Worktree + " exists and is not a git worktree; left as it is"
			case "missing branch ref":
				gitRun(t, g.env, ws.Clone, "update-ref", "-d", "refs/heads/"+ws.Branch)
				want = "verify the workspace HEAD: git rev-parse: exit status 128: fatal: Needed a single revision"
			case "symlink":
				if err := os.RemoveAll(ws.Worktree); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(ws.Clone, ws.Worktree); err != nil {
					t.Fatal(err)
				}
				want = ws.Worktree + " exists and is not a directory; left as it is"
			}
			writeFile(t, filepath.Join(ws.Worktree, "keep.txt"), "untouched\n")
			_, step = PrepareRepo(context.Background(), failOriginFetch(r), s, sess)
			if step.State != StepFail || len(step.Notes) == 0 || step.Notes[len(step.Notes)-1] != want {
				t.Fatalf("%s %q, want failure with %q", step.State, step.Notes, want)
			}
			if data, err := os.ReadFile(filepath.Join(ws.Worktree, "keep.txt")); err != nil || string(data) != "untouched\n" {
				t.Errorf("worktree content changed: %q, %v", data, err)
			}
		})
	}
}

func TestPrepareRepoBaseAndDefaultBranch(t *testing.T) {
	g := newGitFixture(t, "demo")
	gitRun(t, g.env, g.seed, "checkout", "-q", "-b", "feature")
	writeFile(t, filepath.Join(g.seed, "f.txt"), "f\n")
	gitRun(t, g.env, g.seed, "add", "f.txt")
	gitRun(t, g.env, g.seed, "commit", "-q", "-m", "feature")
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "feature")
	feature := gitRun(t, g.env, g.seed, "rev-parse", "HEAD")
	main := gitRun(t, g.env, g.remote, "rev-parse", "main")
	gitRun(t, g.env, g.seed, "tag", "-a", "fixture-tag", "-m", "fixture", feature)
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "refs/tags/fixture-tag")
	s, r := g.settings(t)

	sess := cloneSession("demo-1006-150000")
	sess.Base = "origin/feature"
	ws, step := PrepareRepo(context.Background(), r, s, sess)
	if step.State != StepOK || ws.Head != feature {
		t.Fatalf("base origin/feature: head %s, %s %q", ws.Head, step.State, step.Notes)
	}
	if b, _ := resolveBase(context.Background(), r, s, ws.Clone, ""); b != "origin/main" {
		t.Errorf("default base = %q", b)
	}
	for i, tc := range []struct{ base, want string }{
		{"refs/tags/fixture-tag", feature},
		{main, main},
		{"origin/feature~1", main},
		{"main", main},
		{"origin/not-a-ref", ""},
		{gitRun(t, g.env, ws.Clone, "rev-parse", "main:README.md"), ""},
	} {
		t.Run(tc.base, func(t *testing.T) {
			sess := cloneSession(fmt.Sprintf("demo-1009-base-%d", i))
			sess.Base = tc.base
			ws, step := PrepareRepo(context.Background(), r, s, sess)
			if tc.want == "" {
				if step.State != StepFail || exists(ws.Worktree) || !strings.Contains(strings.Join(step.Notes, "\n"), "resolve base") {
					t.Fatalf("non-commit base: head %s, %s %q", ws.Head, step.State, step.Notes)
				}
			} else if step.State != StepOK || ws.Head != tc.want {
				t.Fatalf("head %s, want %s; %s %q", ws.Head, tc.want, step.State, step.Notes)
			}
		})
	}
}

// A checkout that keeps failing has run its own retries: one clone, no clone
// retry, and the unpreserved staging is removed.
func TestCloneCheckoutFailureDoesNotMultiplyRetries(t *testing.T) {
	noSleep(t)
	home := t.TempDir()
	s := testSettings(t, home)
	s.TokenWait = 0
	clones, checkouts := 0, 0
	f := &fakeRunner{handle: func(c Cmd) (Result, error) {
		switch {
		case c.Name == "git" && slices.Contains(c.Args, "clone"):
			clones++
			if !slices.Contains(c.Args, "--no-checkout") {
				t.Errorf("clone is not --no-checkout: %q", c.Args)
			}
			writeFile(t, filepath.Join(c.Args[len(c.Args)-1], "partial"), "x")
		case c.Name == "git" && slices.Contains(c.Args, "checkout"):
			checkouts++
			return Result{}, &CmdError{Name: "git", Sub: "checkout", ExitCode: 128, Stderr: "fatal: Operation too slow"}
		}
		return Result{}, nil
	}}
	_, step := PrepareRepo(context.Background(), f, s, cloneSession("x-1"))
	if step.State != StepFail || clones != 1 || checkouts != cloneAttempts {
		t.Fatalf("clones %d, checkouts %d, step %s %q", clones, checkouts, step.State, step.Notes)
	}
	if left, _ := filepath.Glob(filepath.Join(s.ReposDir(), ".*")); len(left) != 0 || exists(s.ClonePath("x")) {
		t.Errorf("left behind: %q", left)
	}
}

// An empty repository has an unborn HEAD: nothing to check out, and a plain
// clone of it succeeded before --no-checkout, so the checkout step skips it.
func TestCheckoutStagingSkipsUnbornHead(t *testing.T) {
	noSleep(t)
	checkouts := 0
	f := &fakeRunner{handle: func(c Cmd) (Result, error) {
		switch {
		case slices.Contains(c.Args, "rev-parse"):
			return Result{}, &CmdError{Name: "git", Sub: "rev-parse", ExitCode: 1}
		case slices.Contains(c.Args, "checkout"):
			checkouts++
		}
		return Result{}, nil
	}}
	if err := checkoutStaging(context.Background(), f, testSettings(t, t.TempDir()), t.TempDir()); err != nil || checkouts != 0 {
		t.Fatalf("err %v, checkouts %d", err, checkouts)
	}
}

// An rev-parse failure that is not "no such commit" is no proof of an empty
// repository: the checkout still runs and its failures still retry.
func TestCheckoutStagingRevParseErrorStillChecksOut(t *testing.T) {
	noSleep(t)
	checkouts := 0
	f := &fakeRunner{handle: func(c Cmd) (Result, error) {
		switch {
		case slices.Contains(c.Args, "rev-parse"):
			return Result{}, &CmdError{Name: "git", Sub: "rev-parse", ExitCode: 128}
		case slices.Contains(c.Args, "checkout"):
			checkouts++
			return Result{}, &CmdError{Name: "git", Sub: "checkout", ExitCode: 128}
		}
		return Result{}, nil
	}}
	if err := checkoutStaging(context.Background(), f, testSettings(t, t.TempDir()), t.TempDir()); err == nil || checkouts != cloneAttempts {
		t.Fatalf("err %v, checkouts %d", err, checkouts)
	}
}

// The real thing: --no-checkout clone of an empty bare repository, then the
// checkout step, with Git's own exit codes.
func TestCheckoutStagingEmptyRepositoryWithRealGit(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, execRunner := g.settings(t)
	empty := filepath.Join(t.TempDir(), "empty.git")
	gitRun(t, g.env, g.root, "init", "-q", "--bare", empty)
	tmp := filepath.Join(t.TempDir(), "clone")
	if _, err := execRunner.Run(context.Background(), Cmd{Name: "git", Args: []string{"clone", "--no-checkout", "--quiet", "file://" + empty, tmp}, Env: gitEnv}); err != nil {
		t.Fatalf("clone of an empty repository: %v", err)
	}
	if err := checkoutStaging(context.Background(), execRunner, s, tmp); err != nil {
		t.Fatalf("checkout of an empty repository: %v", err)
	}
}

func TestCloneRetriesAndCleansUp(t *testing.T) {
	noSleep(t)
	home := t.TempDir()
	s := testSettings(t, home)
	s.TokenWait = 0
	attempts := 0
	f := &fakeRunner{handle: func(c Cmd) (Result, error) {
		if c.Name == "git" && slices.Contains(c.Args, "clone") {
			attempts++
			if !slices.Contains(c.Args, "http.lowSpeedLimit="+cloneLowSpeedLimit) || !slices.Contains(c.Args, "http.lowSpeedTime="+cloneLowSpeedTime) {
				t.Errorf("clone does not bound a stalled transfer: %q", c.Args)
			}
			// A clone that dies half way leaves its directory behind.
			writeFile(t, filepath.Join(c.Args[len(c.Args)-1], "partial"), "x")
			return Result{}, &CmdError{Name: "git", Sub: "clone", ExitCode: 128, Stderr: "fatal: unable to access"}
		}
		return Result{}, nil
	}}
	_, step := PrepareRepo(context.Background(), f, s, cloneSession("x-1"))
	if step.State != StepFail || attempts != cloneAttempts {
		t.Fatalf("attempts %d, step %s %q", attempts, step.State, step.Notes)
	}
	if !strings.Contains(strings.Join(step.Notes, "\n"), "fatal: unable to access") {
		t.Errorf("notes lack git's reason: %q", step.Notes)
	}
	left, _ := filepath.Glob(filepath.Join(s.ReposDir(), ".*"))
	if len(left) != 0 || exists(s.ClonePath("x")) {
		t.Errorf("left behind: %q", left)
	}
}

func TestWaitForFile(t *testing.T) {
	noSleep(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "tok")
	if waitForFile(context.Background(), p, 0) {
		t.Error("missing file reported present")
	}
	writeFile(t, p, "")
	if waitForFile(context.Background(), p, 0) {
		t.Error("empty file reported present")
	}
	writeFile(t, p, "t")
	if !waitForFile(context.Background(), p, 0) {
		t.Error("present file not seen")
	}
}
