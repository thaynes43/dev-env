package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

type confinedGitFixtureRunner struct {
	Runner
	t           *testing.T
	fetches     int
	refuseClone bool
}

func (r *confinedGitFixtureRunner) Run(ctx context.Context, cmd Cmd) (Result, error) {
	r.t.Helper()
	if slices.Contains(cmd.Args, "fetch") || slices.Contains(cmd.Args, "clone") {
		if cmd.Name != "/usr/bin/git" || !cmd.ReplaceEnv ||
			!slices.Contains(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null") ||
			!slices.Contains(cmd.Env, "GIT_CONFIG_SYSTEM=/dev/null") ||
			!slices.Contains(cmd.Env, "GIT_TERMINAL_PROMPT=0") ||
			!slices.Contains(cmd.Args, "credential.helper=") ||
			!slices.Contains(cmd.Args, "protocol.allow=never") ||
			!slices.Contains(cmd.Args, "protocol.https.allow=always") {
			r.t.Fatalf("Git was not isolated for anonymous HTTPS")
		}
		r.fetches++
		if r.refuseClone {
			return Result{}, &CmdError{Name: "git", ExitCode: 128, Stderr: "could not read Username: terminal prompts disabled"}
		}
		// Supply no remote refs. This exercises the self-contained bundle
		// path without talking to a real service or using a file transport.
		return Result{}, nil
	}
	return r.Runner.Run(ctx, cmd)
}

func confinedRescueFixtureSettings(t *testing.T, s Settings) Settings {
	t.Helper()
	s.RuntimeDir = t.TempDir()
	s.RemoteBase = "https://github.com/example"
	s.Confined = true
	s.Getenv = envOf(map[string]string{protocol.ConfinedEnv: "true"})
	return s
}

func TestConfinedRescueIgnoresRepositoryAndGlobalGitPrograms(t *testing.T) {
	rig := newRescueRig(t)
	rig.s = confinedRescueFixtureSettings(t, rig.s)
	const session = "duet-00000000000040008000000000000082"
	if err := os.MkdirAll(filepath.Join(rig.s.SharedDir, "rescue", session), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
	hook, marker := filepath.Join(t.TempDir(), "monitor"), filepath.Join(t.TempDir(), "ran")
	// This free-standing fixture records a launch and would start a short
	// background task. No test needs to execute it.
	writeFile(t, hook, "#!/bin/sh\nprintf launched > "+shellQuote(marker)+"\n/bin/sleep 1 &\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ key, value string }{
		{"core.fsmonitor", hook}, {"core.sshCommand", hook}, {"core.gitProxy", hook},
		{"core.hooksPath", rig.s.Home}, {"credential.helper", "!" + hook},
		{"remote.origin.uploadpack", hook}, {"filter.fixture.clean", hook},
		{"diff.fixture.textconv", hook}, {"merge.fixture.driver", hook},
		{"pager.status", hook}, {"include.path", filepath.Join(rig.s.Home, "extra-config")},
		{"url.https://example.invalid/.insteadOf", "https://github.com/"},
	} {
		gitRun(t, rig.g.env, rig.ws.Clone, "config", "--local", item.key, item.value)
	}
	writeFile(t, filepath.Join(rig.s.Home, "extra-config"), "[core]\n\tfsmonitor = "+hook+"\n")
	writeFile(t, filepath.Join(rig.s.Home, ".gitconfig"), "[core]\n\tfsmonitor = "+hook+"\n")
	writeFile(t, filepath.Join(rig.ws.Worktree, "local-work.txt"), "fixture changes\n")

	rep, err := Rescue(t.Context(), runner, rig.s, session, rescueNow, RescueOptions{StrictHome: true})
	if err != nil || !rep.OK || rep.Bundle == nil || runner.fetches != 1 {
		if len(rep.Repos) != 0 && rep.Repos[0].Bundle != nil {
			t.Fatalf("safe rescue bundle: %+v", rep.Repos[0].Bundle)
		}
		t.Fatalf("safe rescue did not preserve the work: %+v, %v", rep, err)
	}
	requireAbsent(t, marker)
	if got := rig.worktree(t, rep, rig.ws.Worktree); !got.Dirty || got.RescueBranch == "" {
		t.Fatalf("the linked worktree was not saved: %+v", got)
	}
	writeFile(t, filepath.Join(rig.ws.Worktree, ".gitattributes"), "*.txt filter=fixture\n")
	rep, err = Rescue(t.Context(), runner, rig.s, session, rescueNow, RescueOptions{})
	if err != nil || rep.OK || !strings.Contains(rig.worktree(t, rep, rig.ws.Worktree).Refused, "active .gitattributes filter") {
		t.Fatalf("rescue accepted a tree that requires a filter: %+v, %v", rep, err)
	}
	requireAbsent(t, marker)
}

func TestConfinedAnonymousCloneRefusesPrivateRepositoryOnce(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, runner := g.settings(t)
	s = confinedRescueFixtureSettings(t, s)
	fake := &confinedGitFixtureRunner{Runner: runner, t: t, refuseClone: true}
	_, step := PrepareRepo(t.Context(), fake, s, cloneSession("fixture"))
	if step.State == StepOK || !strings.Contains(strings.Join(step.Notes, " "), "public repository accessible over anonymous HTTPS") ||
		fake.fetches != 1 {
		t.Fatalf("anonymous clone should fail immediately with a clear reason: %+v, attempts=%d", step, fake.fetches)
	}
}

func TestConfinedPruneChmodsPinnedDirectoryOnOlderKernel(t *testing.T) {
	root := t.TempDir()
	original := filepath.Join(root, "original")
	if err := os.Mkdir(original, 0); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(original, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	moved := filepath.Join(root, "moved")
	if err := os.Rename(original, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(original, 0); err != nil {
		t.Fatal(err)
	}
	if err := chmodConfinedDir(fd, func(int, string, uint32, int) error { return unix.EOPNOTSUPP }); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{original: 0, moved: 0o700} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("unexpected permissions for %s: %v %v", filepath.Base(path), st, err)
		}
	}
	if err := chmodConfinedDir(fd, func(int, string, uint32, int) error { return unix.EPERM }); !errors.Is(err, unix.EPERM) {
		t.Fatalf("chmod fallback ignored a permission refusal: %v", err)
	}
}

func TestConfinedRepoResumeKeepsExistingWorkWithoutReadingGitSettings(t *testing.T) {
	rig := newRescueRig(t)
	rig.s = confinedRescueFixtureSettings(t, rig.s)
	marker := filepath.Join(t.TempDir(), "called")
	hook := filepath.Join(t.TempDir(), "check")
	writeFile(t, hook, "#!/bin/sh\ntouch "+shellQuote(marker)+"\n")
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, rig.g.env, rig.ws.Clone, "config", "core.fsmonitor", hook)
	writeFile(t, filepath.Join(rig.ws.Worktree, "draft.txt"), "keep this fixture")
	ws, step := PrepareRepo(t.Context(), rig.r, rig.s, cloneSession("demo-1006-170000"))
	if step.State == StepFail || ws.Head == "" || ws.Worktree != rig.ws.Worktree {
		t.Fatalf("safe confined resume did not reuse its worktree: %+v, %+v", ws, step)
	}
	requireAbsent(t, marker)
}

func confinedFixtureSession(t *testing.T, s Settings, name, repo string) Settings {
	t.Helper()
	s = confinedRescueFixtureSettings(t, s)
	sess := cloneSession(name)
	sess.Repo = repo
	doc, err := json.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	s.Getenv = envOf(map[string]string{protocol.ConfinedEnv: "true", protocol.SessionEnv: string(doc)})
	if err := os.MkdirAll(filepath.Join(s.SharedDir, "rescue", name), 0o700); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConfinedRescueKeepsRealSessionWorktreeAndMissingDetachedHead(t *testing.T) {
	const name, repo = "duet-00000000000040008000000000000091", "dev-env"
	g := newGitFixture(t, repo)
	// Serve a local snapshot of this repository. archiving HEAD reads the
	// checked-out commit without fetching from the source clone.
	tarball := filepath.Join(t.TempDir(), "source.tar")
	archive := exec.CommandContext(t.Context(), "git", "-C", "../..", "archive", "--output="+tarball, "HEAD")
	archive.Env = append(g.env, "GIT_NO_LAZY_FETCH=1")
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("archive repository fixture: %v\n%s", err, out)
	}
	unpack := exec.CommandContext(t.Context(), "tar", "-xf", tarball, "-C", g.seed)
	unpack.Env = g.env
	if out, err := unpack.CombinedOutput(); err != nil {
		t.Fatalf("unpack repository fixture: %v\n%s", err, out)
	}
	gitRun(t, g.env, g.seed, "add", "-A")
	gitRun(t, g.env, g.seed, "commit", "-qm", "dev-env source")
	gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
	s, r := g.settings(t)
	// PrepareRepo for an ordinary session uses a partial clone. Give it a
	// complete reference as confined boot does, without contacting HTTPS.
	clone := s.ClonePath(repo)
	gitRun(t, g.env, g.root, "clone", "-q", g.remote, clone)
	sess := cloneSession(name)
	sess.Repo = repo
	ws, step := PrepareRepo(t.Context(), r, s, sess)
	if step.State != StepOK {
		t.Fatalf("prepare session worktree: %+v", step)
	}
	rig := rescueRig{g: g, s: s, r: r, ws: ws}
	rig.sharedVolume(t)
	s = confinedFixtureSession(t, s, name, repo)
	writeFile(t, filepath.Join(ws.Worktree, "fixture-commit.txt"), "session commit\n")
	gitRun(t, g.env, ws.Worktree, "add", "fixture-commit.txt")
	gitRun(t, g.env, ws.Worktree, "commit", "-qm", "a session commit")
	writeFile(t, filepath.Join(ws.Worktree, "README.md"), "edited README\n")
	writeFile(t, filepath.Join(ws.Worktree, "fixture-untracked.txt"), "new file\n")
	ignore := filepath.Join(ws.Clone, ".git", "info", "exclude")
	writeFile(t, ignore, "node_modules/\n.venv/\n.cache/go-build/\ngo/pkg/mod/\n.gitmodules\n")
	for _, ignored := range []string{"node_modules/pkg", ".venv/lib", ".cache/go-build/ab", "go/pkg/mod/cache"} {
		dir := filepath.Join(ws.Worktree, ignored)
		writeFile(t, filepath.Join(dir, ".git", "HEAD"), "ignored metadata\n")
		writeFile(t, filepath.Join(dir, ".gitmodules"), "ignored submodule file\n")
		if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(ws.Worktree, ".gitmodules"), "ignored at the root\n")

	missing := s.WorktreePath("gone")
	gitRun(t, g.env, clone, "worktree", "add", "--detach", missing, "HEAD")
	writeFile(t, filepath.Join(missing, "gone-work.txt"), "detached commit\n")
	gitRun(t, g.env, missing, "add", "gone-work.txt")
	gitRun(t, g.env, missing, "commit", "-qm", "detached work")
	detached := gitRun(t, g.env, missing, "rev-parse", "HEAD")
	admin := filepath.Join(clone, ".git", "worktrees", filepath.Base(missing))
	relative, err := filepath.Rel(admin, filepath.Join(missing, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(admin, "gitdir"), relative+"\n")
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	}

	runner := &confinedGitFixtureRunner{Runner: r, t: t}
	rep, err := Rescue(t.Context(), runner, s, name, rescueNow, RescueOptions{StopAgent: true})
	if err != nil || !rep.OK || len(rep.Repos) != 1 || rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified {
		t.Fatalf("rescue real session work: %+v, %v", rep, err)
	}
	work := rig.worktree(t, rep, ws.Worktree)
	out := filepath.Join(t.TempDir(), "restore")
	gitRun(t, g.env, g.root, "init", "-q", out)
	bundle := filepath.Join(s.SharedDir, rep.Repos[0].Bundle.File)
	gitRun(t, g.env, out, "fetch", "-q", bundle, "refs/heads/*:refs/heads/*")
	for file, want := range map[string]string{"README.md": "edited README", "fixture-untracked.txt": "new file"} {
		if got := gitRun(t, g.env, out, "show", work.RescueBranch+":"+file); got != want {
			t.Fatalf("restored %s = %q, want %q", file, got, want)
		}
	}
	if got := gitRun(t, g.env, out, "show", detached+":gone-work.txt"); got != "detached commit" {
		t.Fatalf("missing worktree lost its detached commit: %s", got)
	}
	if got := gitRun(t, g.env, out, "ls-tree", "-r", "--name-only", work.RescueBranch, "node_modules", ".venv", ".cache", "go/pkg", ".gitmodules"); got != "" {
		t.Fatalf("bundle captured ignored files: %s", got)
	}
}

func TestConfinedRescueExtraClonesAndPartialManifest(t *testing.T) {
	rig := newRescueRig(t)
	const name = "demo-1006-170000"
	s := confinedFixtureSession(t, rig.s, name, "demo")
	runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
	writeFile(t, filepath.Join(rig.ws.Worktree, "first-work.txt"), "primary work")
	badWorktree := s.WorktreePath("bad-checkout")
	gitRun(t, rig.g.env, rig.ws.Clone, "worktree", "add", "-b", "bad-checkout", badWorktree)
	writeFile(t, filepath.Join(badWorktree, "visible-nested", ".git", "HEAD"), "unignored metadata")
	for i, remote := range []string{
		"https://github.com/thaynes43/extra-0",
		"https://github.com/thaynes43/extra-1.git",
		"https://example.invalid/extra-2",
		"https://github.com/thaynes43/extra-3",
		"https://github.com/thaynes43/extra-4",
	} {
		extra := s.ClonePath(fmt.Sprintf("extra-%d", i))
		gitRun(t, rig.g.env, rig.g.root, "clone", "-q", rig.g.remote, extra)
		gitRun(t, rig.g.env, extra, "remote", "set-url", "origin", remote)
		writeFile(t, filepath.Join(extra, "extra-work.txt"), fmt.Sprintf("extra change %d", i))
		if i == 3 {
			writeFile(t, filepath.Join(extra, ".git", "info", "attributes"), "* filter=unsupported")
		}
	}
	rep, err := Rescue(t.Context(), runner, s, name, rescueNow, RescueOptions{StopAgent: true})
	if err != nil || rep.OK || rep.Bundle == nil || runner.fetches != 3 {
		t.Fatalf("expected partial rescue and three allowed fetches: %+v, fetches=%d, %v", rep, runner.fetches, err)
	}
	if got := rig.worktree(t, rep, badWorktree); !strings.Contains(got.Refused, "nested Git metadata") {
		t.Fatalf("an unignored nested checkout was accepted: %+v", got)
	}
	for _, rr := range rep.Repos {
		switch filepath.Base(rr.Path) {
		case "extra-3", "extra-4":
			if rr.Error == "" || rr.Bundle != nil {
				t.Fatalf("missing repository was reported as preserved: %+v", rr)
			}
		default:
			if rr.Bundle == nil || !rr.Bundle.Verified {
				t.Fatalf("repository was lost: %+v", rr)
			}
		}
		if filepath.Base(rr.Path) == "extra-2" {
			if rr.Fetched || !rr.FullBundle || rr.Bundle.Base != "" {
				t.Fatalf("unexpected network dependency for extra repository: %+v", rr)
			}
			out := filepath.Join(t.TempDir(), "restored")
			gitRun(t, rig.g.env, rig.g.root, "init", "-q", out)
			gitRun(t, rig.g.env, out, "bundle", "verify", filepath.Join(s.SharedDir, rr.Bundle.File))
		}
	}
	data, err := os.ReadFile(filepath.Join(s.SharedDir, rep.Bundle.Manifest))
	if err != nil {
		t.Fatal(err)
	}
	var manifest protocol.RescueManifest
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.Complete ||
		!strings.Contains(strings.Join(manifest.Refused, " "), "extra-3") ||
		!strings.Contains(strings.Join(manifest.Refused, " "), "extra-4") {
		t.Fatalf("partial manifest does not name omitted work: %+v, %v", manifest, err)
	}
	_, step := PrepareRepo(t.Context(), runner, s, cloneSession(name))
	if step.State != StepOK {
		t.Fatalf("extra repositories blocked session resume: %+v", step)
	}
}

func TestConfinedExtraPartialCloneAcceptsOnlyTheAllowedOrigin(t *testing.T) {
	rig := newRescueRig(t)
	s := confinedRescueFixtureSettings(t, rig.s)
	for _, fixture := range []struct {
		name, origin string
		offline      bool
	}{
		{"with-suffix", "https://github.com/thaynes43/with-suffix.git", false},
		{"with-slash", "https://github.com/thaynes43/with-slash/", false},
		{"with-both", "https://github.com/thaynes43/with-both.git/", false},
		{"offline", "https://example.invalid/offline.git", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			repo := s.ClonePath(fixture.name)
			gitRun(t, rig.g.env, rig.g.root, "clone", "--filter=blob:none", "--no-checkout", "file://"+rig.g.remote, repo)
			gitRun(t, rig.g.env, repo, "remote", "set-url", "origin", fixture.origin)
			if missing := gitRun(t, rig.g.env, repo, "rev-list", "--objects", "--all", "--missing=print"); !strings.Contains(missing, "\n?") {
				t.Fatal("the fixture clone has no missing blobs")
			}
			if fixture.offline {
				// Promisor packs explain the refusal even when an earlier
				// loose object would also exceed the offline size limit.
				loose := filepath.Join(repo, ".git", "objects", "00", strings.Repeat("1", 38))
				writeFile(t, loose, "")
				if err := os.Truncate(loose, confinedOfflineBundleLimit+1); err != nil {
					t.Fatal(err)
				}
			}
			runner := &confinedGitFixtureRunner{Runner: rig.r, t: t}
			g, err := newConfinedRescueGit(runner, s)
			if err != nil {
				t.Fatal(err)
			}
			defer g.close()
			g.prepareRepo(t.Context(), repo, false, protocol.Session{}, "20261006-1730")
			plan := g.repos[repo]
			if fixture.offline {
				if !plan.offline || plan.err == nil || !strings.Contains(plan.err.Error(), "offline partial clone") || g.trees[repo].gitDir != "" {
					t.Fatalf("offline partial clone was not refused during preparation: %+v", plan)
				}
			} else if plan.offline || plan.err != nil {
				t.Fatalf("an allowed partial clone was refused: %+v", plan)
			}
			if runner.fetches != 0 {
				t.Fatal("preparation contacted an origin")
			}
		})
	}
}

type timedExtraCloneRunner struct {
	Runner
	t                   *testing.T
	primaryBundle, slow string
}

type confinedLocalOrigin struct {
	Runner
	t          *testing.T
	clone, url string
	fetched    bool
}

func (r *confinedLocalOrigin) Run(ctx context.Context, cmd Cmd) (Result, error) {
	if i := slices.Index(cmd.Args, "fetch"); i >= 0 {
		if !cmd.ReplaceEnv || !slices.Contains(cmd.Args, r.clone) || !slices.Contains(cmd.Args, "protocol.https.allow=always") {
			r.t.Fatal("rescue tried to fetch outside its bound primary clone")
		}
		j := slices.Index(cmd.Args[i:], "origin")
		if j < 0 {
			r.t.Fatal("rescue fetch was not bound to origin")
		}
		args := slices.Clone(cmd.Args)
		args[i+j] = r.url
		cmd.Args = slices.Insert(args, i, "-c", "protocol.file.allow=always")
		r.fetched = true
	}
	return r.Runner.Run(ctx, cmd)
}

func TestConfinedRescueBundlesCleanPrimaryBeforeAnExtraClone(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "full"
		if partial {
			name = "blobless"
		}
		t.Run(name, func(t *testing.T) {
			const session = "duet-00000000000040008000000000000085"
			g := newGitFixture(t, "demo")
			writeFile(t, filepath.Join(g.seed, "history.txt"), "historical blob")
			gitRun(t, g.env, g.seed, "add", "history.txt")
			gitRun(t, g.env, g.seed, "commit", "-qm", "historical blob")
			history := gitRun(t, g.env, g.seed, "rev-parse", "HEAD")
			gitRun(t, g.env, g.seed, "rm", "-q", "history.txt")
			gitRun(t, g.env, g.seed, "commit", "-qm", "remove historical file")
			gitRun(t, g.env, g.seed, "push", "-q", "origin", "HEAD:main")
			s, runner := g.settings(t)
			s = confinedFixtureSession(t, s, session, "demo")
			rescueRig{s: s}.sharedVolume(t)
			primary, extra := s.ClonePath("demo"), s.ClonePath("extra")
			clone := []string{"clone", "-q"}
			if partial {
				clone = append(clone, "--filter=blob:none", "--no-checkout")
			}
			origin := "file://" + g.remote
			gitRun(t, g.env, g.root, append(clone, origin, primary)...)
			if partial {
				gitRun(t, g.env, primary, "reset", "--hard", "HEAD")
			}
			gitRun(t, g.env, primary, "remote", "set-url", "origin", "https://example.invalid/untrusted-origin")
			missing := gitRun(t, g.env, primary, "rev-list", "--objects", "--all", "--missing=print")
			if strings.Contains(missing, "\n?") != partial || gitRun(t, g.env, primary, "status", "--porcelain") != "" {
				t.Fatal("primary fixture did not have the expected object coverage and clean worktree")
			}
			gitRun(t, g.env, g.root, "clone", "-q", origin, extra)
			writeFile(t, filepath.Join(extra, "extra.txt"), "extra work")
			local := &confinedLocalOrigin{Runner: runner, t: t, clone: primary, url: origin}
			rep, err := Rescue(t.Context(), local, s, session, rescueNow, RescueOptions{})
			if err != nil || !rep.OK || !local.fetched || len(rep.Repos) != 2 || !rep.Repos[0].FullBundle ||
				rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified || rep.Repos[0].Bundle.Base != "" ||
				rep.Repos[1].Bundle == nil || !rep.Repos[1].Bundle.Verified {
				t.Fatalf("clean primary and extra did not both get verified bundles: %+v, %v", rep, err)
			}
			out := t.TempDir()
			gitRun(t, g.env, g.root, "init", "-q", out)
			bundle := filepath.Join(s.SharedDir, rep.Repos[0].Bundle.File)
			gitRun(t, g.env, out, "bundle", "verify", bundle)
			gitRun(t, g.env, out, "fetch", "-q", bundle, "refs/heads/main")
			if got := gitRun(t, g.env, out, "show", history+":history.txt"); got != "historical blob" {
				t.Fatal("restoring the primary bundle did not recover the historical blob")
			}
			if got := gitRun(t, g.env, primary, "rev-list", "--objects", "--all", "--missing=print"); got != missing {
				t.Fatal("rescue changed the original clone's objects or refs")
			}
		})
	}
}

func (r timedExtraCloneRunner) Run(ctx context.Context, cmd Cmd) (Result, error) {
	if slices.Contains(cmd.Args, "remote.origin.url") {
		if info, err := os.Stat(r.primaryBundle); err != nil || info.Size() == 0 {
			r.t.Fatal("extra clone preparation started before the primary bundle was saved")
		}
	}
	if slices.Contains(cmd.Args, r.slow) && slices.Contains(cmd.Args, "fetch") {
		<-ctx.Done()
		return Result{}, ctx.Err()
	}
	return r.Runner.Run(ctx, cmd)
}

func TestConfinedRescueExtraTimeoutKeepsPrimaryAndOtherBundles(t *testing.T) {
	rig := newRescueRig(t)
	const session = "duet-00000000000040008000000000000083"
	s := confinedFixtureSession(t, rig.s, session, "demo")
	for _, name := range []string{"a-slow", "z-ready"} {
		extra := s.ClonePath(name)
		gitRun(t, rig.g.env, rig.g.root, "clone", "-q", rig.g.remote, extra)
		gitRun(t, rig.g.env, extra, "remote", "set-url", "origin", "https://github.com/thaynes43/"+name)
		writeFile(t, filepath.Join(extra, "work.txt"), "extra work")
	}
	work := filepath.Join(rig.ws.Worktree, "work.txt")
	writeFile(t, work, "primary work")
	stamp := confinedRescueStamp(rescueNow, s.PodUID)
	primary := filepath.Join(s.SharedDir, protocol.RescueDir(session, stamp), "demo.bundle")
	runner := timedExtraCloneRunner{Runner: &confinedGitFixtureRunner{Runner: rig.r, t: t}, t: t, primaryBundle: primary, slow: s.ClonePath("a-slow")}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rep, err := Rescue(ctx, runner, s, session, rescueNow, RescueOptions{})
	if err != nil || rep.OK || rep.Bundle == nil || len(rep.Repos) != 3 ||
		rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified ||
		!strings.Contains(rep.Repos[1].Error, "exceeded its share") ||
		rep.Repos[2].Bundle == nil || !rep.Repos[2].Bundle.Verified {
		t.Fatalf("expected the primary and ready bundles and a named timeout: %+v, %v", rep, err)
	}
	m, _, err := readConfinedManifest(s.SharedDir, session, stamp)
	if err != nil || m.Complete || len(m.Repos) != 2 || !strings.Contains(strings.Join(m.Refused, " "), "a-slow: extra clone exceeded its share") {
		t.Fatalf("unexpected manifest after a timeout: %+v, %v", m, err)
	}
	out := t.TempDir()
	gitRun(t, rig.g.env, rig.g.root, "init", "-q", out)
	gitRun(t, rig.g.env, out, "bundle", "verify", primary)
	branch := rig.worktree(t, rep, rig.ws.Worktree).RescueBranch
	gitRun(t, rig.g.env, out, "fetch", "-q", primary, branch)
	if got := gitRun(t, rig.g.env, out, "show", "FETCH_HEAD:work.txt"); got != "primary work" {
		t.Fatalf("primary bundle lost work: %q", got)
	}
	if got, err := os.ReadFile(work); err != nil || string(got) != "primary work" {
		t.Fatalf("rescue changed the retained HOME: %q, %v", got, err)
	}
}
