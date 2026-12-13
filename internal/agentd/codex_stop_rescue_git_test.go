package agentd

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type codexStopGitFixtureRunner struct {
	ExecRunner
	t     *testing.T
	verbs map[string]int
}

func (r codexStopGitFixtureRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	r.t.Helper()
	if c.Name != "/usr/bin/git" || !c.ReplaceEnv {
		r.t.Fatalf("rescue Git invocation = %q, replacement environment=%t", c.Name, c.ReplaceEnv)
	}
	for _, required := range []string{"core.hooksPath=/dev/null", "core.fsmonitor=false"} {
		if !slices.Contains(c.Args, required) {
			r.t.Errorf("Git call lacks %s", required)
		}
	}
	for _, env := range []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "PATH=/usr/bin:/bin"} {
		if !slices.Contains(c.Env, env) {
			r.t.Errorf("Git call lacks %s", env)
		}
	}
	for _, env := range c.Env {
		for _, forbidden := range []string{"KUBERNETES_", "KUBECONFIG=", "GIT_SSH=", "GIT_EXEC_PATH=", "GIT_CONFIG_PARAMETERS=", "GIT_ASKPASS=", "GIT_PAGER="} {
			if strings.HasPrefix(env, forbidden) {
				r.t.Errorf("Git call received %s", forbidden)
			}
		}
	}
	args := c.Args[2:]
	for len(args) > 2 && args[0] == "-c" {
		args = args[2:]
	}
	verb := args[0]
	r.verbs[verb]++
	if verb == "fetch" {
		// Existing origin refs came from the local fixture origin at clone.
		// No network, credential helper, or live GitHub repo is needed here.
		return Result{}, nil
	}
	return r.ExecRunner.Run(ctx, c)
}

func newCodexStopGitFixture(t *testing.T) (gitFixture, *remoteStopRig, string, string) {
	t.Helper()
	git := newGitFixture(t, "demo")
	rig := newRemoteStopRig(t)
	rig.install(t)
	repo, worktree := rig.s.ClonePath("demo"), rig.s.WorktreePath("demo")
	gitRun(t, git.env, rig.s.Home, "clone", "-q", git.remote, repo)
	gitRun(t, git.env, repo, "remote", "set-url", "origin", "https://github.com/fixture/demo")
	gitRun(t, git.env, repo, "worktree", "add", "-q", "-b", "agent/demo", worktree)
	return git, rig, repo, worktree
}

func TestCodexStopGitPreservesSnapshotAndVerifiedBundle(t *testing.T) {
	g, r, repo, worktree := newCodexStopGitFixture(t)
	rescueRig{s: r.s}.sharedVolume(t)
	writeFile(t, filepath.Join(worktree, "untracked.txt"), "text the writer left\n")
	gitRun(t, g.env, worktree, "commit", "--allow-empty", "-m", "unpublished")
	head := gitRun(t, g.env, worktree, "rev-parse", "HEAD")
	verbed := make(map[string]int)
	runner := codexStopGitFixtureRunner{
		t: t, verbs: verbed,
		ExecRunner: ExecRunner{BaseEnv: []string{"GIT_CONFIG_COUNT=100", "GIT_EXEC_PATH=/invalid-fixture", "GIT_SSH=/invalid-fixture"}},
	}
	rep, err := Rescue(t.Context(), runner, r.s, r.sess.Name, rescueNow, RescueOptions{
		StopAgent: true, CodexStop: codexStopTestBinding(r.s, r.sess),
	})
	if err != nil || !rep.OK || rep.CleanAndPushed || rep.Agent == nil || rep.Agent.CodexRemoteStop == nil || rep.Bundle == nil ||
		len(rep.Repos) != 1 || rep.Repos[0].Bundle == nil || !rep.Repos[0].Bundle.Verified {
		t.Fatalf("snapshot not verified: %+v %v", rep, err)
	}
	if got := gitRun(t, g.env, worktree, "rev-parse", "HEAD"); got != head {
		t.Fatalf("rescue moved worktree: got %s, want %s", got, head)
	}
	if got := gitRun(t, g.env, worktree, "status", "--porcelain", "--untracked-files=all"); got != "?? untracked.txt" {
		t.Fatalf("rescue changed the index: %q", got)
	}
	foundSnapshot := false
	for _, br := range rep.Repos[0].Bundle.Refs {
		if strings.HasPrefix(br.Source, "refs/heads/rescue/") {
			if got := gitRun(t, g.env, repo, "show", br.Commit+":untracked.txt"); got != "text the writer left" {
				t.Fatalf("rescue preserved %q", got)
			}
			foundSnapshot = true
		}
	}
	if !foundSnapshot {
		t.Fatal("rescue snapshot ref missing from the verified bundle")
	}
	for _, verb := range []string{"fetch", "config", "worktree", "ls-files", "check-attr", "add", "commit-tree", "update-ref", "bundle"} {
		if verbed[verb] == 0 {
			t.Errorf("fixture missed %s", verb)
		}
	}
}

func TestCodexStopGitRefusesUntrustedProducers(t *testing.T) {
	for _, test := range []struct{ key, value string }{
		{"core.hooksPath", "fixture-hooks"},
		{"core.fsmonitor", "fixture-monitor"},
		{"filter.fixture.clean", "fixture-clean"},
		{"filter.fixture.required", "true"},
		{"credential.helper", "fixture-helper"},
		{"credential.https://github.com.helper", "fixture-helper"},
		{"include.path", "fixture-include"},
		{"includeIf.gitdir:fixture.path", "fixture-include"},
		{"alias.status", "fixture-alias"},
		{"core.sshCommand", "fixture-ssh"},
		{"core.editor", "fixture-editor"},
		{"sequence.editor", "fixture-editor"},
		{"core.pager", "fixture-pager"},
		{"pager.status", "fixture-pager"},
		{"url.https://example.invalid.insteadOf", "https://github.com"},
		{"url.https://example.invalid.pushInsteadOf", "https://github.com"},
		{"remote.origin.url", "unsupported::fixture"},
		{"remote.origin.uploadpack", "fixture-transport"},
	} {
		t.Run(test.key, func(t *testing.T) {
			g, r, repo, worktree := newCodexStopGitFixture(t)
			gitRun(t, g.env, repo, "config", "--local", "--replace-all", test.key, test.value)
			runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
			safe := newCodexStopGitRunner(runner, r.s)
			_, err := r.s.git(t.Context(), safe, worktree, "status", "--porcelain")
			if !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["status"] != 0 {
				t.Fatalf("configuration crossed preflight: %v, commands %v", err, runner.verbs)
			}
		})
	}
	t.Run("filter attributes", func(t *testing.T) {
		_, r, _, worktree := newCodexStopGitFixture(t)
		writeFile(t, filepath.Join(worktree, ".gitattributes"), "*.txt filter=fixture\n")
		writeFile(t, filepath.Join(worktree, "file.txt"), "untracked work")
		runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
		safe := newCodexStopGitRunner(runner, r.s)
		_, err := r.s.git(t.Context(), safe, worktree, "status", "--porcelain")
		if !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["status"] != 0 {
			t.Fatalf("filter attribute was silently discarded: %v, commands %v", err, runner.verbs)
		}
	})
}

func TestCodexStopGitEnvironmentNeverInherits(t *testing.T) {
	res, err := (ExecRunner{BaseEnv: []string{"DEV_ENV_TEST_PARENT=old", "GIT_CONFIG_COUNT=50", "KUBECONFIG=/invalid-fixture"}}).Run(t.Context(),
		Cmd{Name: "/usr/bin/env", Env: []string{"DEV_ENV_TEST_CHILD=new"}, ReplaceEnv: true})
	if err != nil || string(res.Stdout) != "DEV_ENV_TEST_CHILD=new\n" {
		t.Fatalf("child environment escaped its allowlist: %q, %v", res.Stdout, err)
	}
}

func TestCodexStopGitChecksInitializedSubmoduleBeforeInspection(t *testing.T) {
	g, r, _, worktree := newCodexStopGitFixture(t)
	gitRun(t, g.env, worktree, "-c", "protocol.file.allow=always", "submodule", "add", "--", g.remote, "vendor/demo")
	sub := filepath.Join(worktree, "vendor/demo")
	gitRun(t, g.env, sub, "remote", "set-url", "origin", "https://github.com/fixture/demo")
	runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
	safe := newCodexStopGitRunner(runner, r.s)
	if _, err := submoduleProblem(t.Context(), safe, worktree); err != nil || runner.verbs["submodule"] == 0 {
		t.Fatalf("safe recursive submodule inspection failed: %v; commands=%v", err, runner.verbs)
	}
	gitRun(t, g.env, sub, "config", "core.fsmonitor", "fixture-monitor")
	runner.verbs = make(map[string]int)
	safe = newCodexStopGitRunner(runner, r.s)
	if _, err := submoduleProblem(t.Context(), safe, worktree); !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["submodule"] != 0 {
		t.Fatalf("untrusted submodule reached recursive Git: %v; commands=%v", err, runner.verbs)
	}
}

func TestCodexStopGitGlobalConfigurationPreservesIgnoreBoundary(t *testing.T) {
	g, r, _, worktree := newCodexStopGitFixture(t)
	writeFile(t, filepath.Join(r.s.Home, ".config/git/ignore"), "*.local\n")
	writeFile(t, filepath.Join(worktree, "fixture.local"), "ignored fixture content")
	global := filepath.Join(r.s.Home, ".gitconfig")
	gitRun(t, g.env, worktree, "config", "--file", global, "alias.status", "fixture-alias")
	runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
	safe := newCodexStopGitRunner(runner, r.s)
	if status, err := r.s.git(t.Context(), safe, worktree, "status", "--porcelain"); err != nil || status != "" {
		t.Fatalf("standard ignore file changed: %q, %v", status, err)
	}
	gitRun(t, g.env, worktree, "config", "--file", global, "core.excludesFile", "another-ignore")
	runner.verbs = make(map[string]int)
	safe = newCodexStopGitRunner(runner, r.s)
	if _, err := r.s.git(t.Context(), safe, worktree, "status", "--porcelain"); !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["status"] != 0 {
		t.Fatalf("alternate ignore file was silently dropped: %v, commands=%v", err, runner.verbs)
	}
}

func TestCodexStopGitRefusesNondefaultXDGConfig(t *testing.T) {
	for _, change := range []struct{ key, value string }{
		{"core.excludesFile", "fixture-ignore"},
		{"core.attributesFile", "fixture-attributes"},
		{"core.autocrlf", "true"},
	} {
		t.Run(change.key, func(t *testing.T) {
			g, r, _, worktree := newCodexStopGitFixture(t)
			xdg := filepath.Join(r.s.Home, "nondefault-config")
			writeFile(t, filepath.Join(xdg, "git", "config"), "")
			gitRun(t, g.env, worktree, "config", "--file", filepath.Join(xdg, "git", "config"), change.key, change.value)
			original := r.s.Getenv
			r.s.Getenv = func(name string) string {
				if name == "XDG_CONFIG_HOME" {
					return xdg
				}
				return original(name)
			}
			runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
			safe := newCodexStopGitRunner(runner, r.s)
			if _, err := r.s.git(t.Context(), safe, worktree, "status", "--porcelain"); !errors.Is(err, errCodexStopGitPolicy) || len(runner.verbs) != 0 {
				t.Fatalf("nondefault config was silently dropped: %v, commands=%v", err, runner.verbs)
			}
		})
	}
}
