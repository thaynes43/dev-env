package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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
	for _, required := range []string{
		"core.hooksPath=/dev/null", "core.fsmonitor=false", "core.askPass=",
		"credential.helper=", "protocol.allow=never", "protocol.https.allow=always",
		"http.followRedirects=false", "fetch.recurseSubmodules=false",
	} {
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
	for len(args) > 1 && strings.HasPrefix(args[0], "-") {
		if args[0] == "-c" {
			args = args[2:]
		} else {
			args = args[1:]
		}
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
	g, r, repo, _ := newCodexStopGitFixture(t)
	worktree := filepath.Join(t.TempDir(), "linked")
	gitRun(t, g.env, repo, "worktree", "add", "-q", "-b", "agent/external", worktree)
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

func TestCodexStopGitRefusesLegacyRemoteFilesBeforeFetch(t *testing.T) {
	const remote = "ssh://git@example.invalid/fixture.git"
	for _, tc := range []struct{ dir, definition string }{
		{"remotes", "URL: " + remote + "\n"},
		{"branches", remote + "\n"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			g, r, repo, worktree := newCodexStopGitFixture(t)
			gitRun(t, g.env, repo, "remote", "remove", "origin")
			writeFile(t, filepath.Join(repo, ".git", tc.dir, "origin"), tc.definition)
			writeFile(t, filepath.Join(r.s.Home, ".ssh", "config"), "Host example.invalid\n  ProxyCommand /usr/bin/false\n")
			// Real Git resolves the fixture without launching any transport.
			resolved, err := (ExecRunner{}).Run(t.Context(), Cmd{
				Name: codexStopGit, Args: []string{"-C", worktree, "remote", "get-url", "origin"},
				Env: gitTestEnv(r.s.Home), ReplaceEnv: true,
			})
			if string(resolved.Stdout) != remote+"\n" || err != nil {
				t.Fatalf("Git did not read the legacy definition: %q, %v", resolved.Stdout, err)
			}
			runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
			safe := newCodexStopGitRunner(runner, r.s)
			_, err = r.s.git(t.Context(), safe, worktree, originFetchArgs("--quiet")...)
			if !errors.Is(err, errCodexStopGitPolicy) || !strings.Contains(err.Error(), "legacy remote directory") || len(runner.verbs) != 0 {
				t.Fatalf("legacy remote reached Git: %v, commands %v", err, runner.verbs)
			}
		})
	}
}

func TestCodexStopGitRefusesImplicitFetchURL(t *testing.T) {
	g, r, repo, _ := newCodexStopGitFixture(t)
	gitRun(t, g.env, repo, "remote", "remove", "origin")
	runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
	_, err := r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), repo, originFetchArgs("--quiet")...)
	if !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["fetch"] != 0 {
		t.Fatalf("unconfigured origin reached fetch: %v, commands %v", err, runner.verbs)
	}
}

func TestCodexStopGitRefusesObjectRedirections(t *testing.T) {
	for _, name := range []string{"objects/info/alternates", "objects/info/http-alternates", "info/grafts"} {
		t.Run(name, func(t *testing.T) {
			_, r, repo, worktree := newCodexStopGitFixture(t)
			writeFile(t, filepath.Join(repo, ".git", name), "")
			runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
			_, err := r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), worktree, "status", "--porcelain")
			if !errors.Is(err, errCodexStopGitPolicy) || len(runner.verbs) != 0 {
				t.Fatalf("object redirection reached Git: %v, commands %v", err, runner.verbs)
			}
		})
	}
}

func TestCodexStopGitRefusesMetadataOutsideHome(t *testing.T) {
	for _, outside := range []string{"gitdir", "commondir"} {
		t.Run(outside, func(t *testing.T) {
			g, r, repo, worktree := newCodexStopGitFixture(t)
			gitDir := gitRun(t, g.env, worktree, "rev-parse", "--absolute-git-dir")
			commonDir := filepath.Join(repo, ".git")
			if outside == "gitdir" {
				target := filepath.Join(t.TempDir(), "gitdir")
				if err := os.Rename(gitDir, target); err != nil {
					t.Fatal(err)
				}
				gitDir = target
				writeFile(t, filepath.Join(worktree, ".git"), "gitdir: "+gitDir+"\n")
			} else {
				clone := filepath.Join(t.TempDir(), "clone")
				gitRun(t, g.env, worktree, "clone", "-q", g.remote, clone)
				commonDir = filepath.Join(clone, ".git")
			}
			writeFile(t, filepath.Join(gitDir, "commondir"), commonDir+"\n")
			runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
			_, err := r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), worktree, "status", "--porcelain")
			if !errors.Is(err, errCodexStopGitPolicy) || len(runner.verbs) != 0 {
				t.Fatalf("outside %s reached Git: %v, commands %v", outside, err, runner.verbs)
			}
		})
	}
}

func TestCodexStopGitRefusesSymlinkParentInCommonDir(t *testing.T) {
	g, r, _, worktree := newCodexStopGitFixture(t)
	gitDir := gitRun(t, g.env, worktree, "rev-parse", "--absolute-git-dir")
	outside := t.TempDir()
	outsideCommon := filepath.Join(outside, "common")
	lexicalCommon := filepath.Join(gitDir, "common")
	for _, dir := range []string{lexicalCommon, outsideCommon} {
		gitRun(t, g.env, worktree, "init", "--bare", "-q", dir)
	}
	gitRun(t, g.env, outsideCommon, "config", "--local", "fixture.location", "outside-home")
	target := filepath.Join(outside, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(gitDir, "link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(gitDir, "commondir"), "link/../common\n")

	// Real Git reads this inert marker from the sibling fixture outside HOME.
	// The lexically cleaned path also has valid config, so merely checking
	// that path under HOME would let the protected runner dispatch Git.
	out, err := (ExecRunner{}).Run(t.Context(), Cmd{
		Name: codexStopGit, Args: []string{"-C", worktree, "config", "--local", "--get", "fixture.location"},
		Env: gitTestEnv(r.s.Home), ReplaceEnv: true,
	})
	if err != nil || string(out.Stdout) != "outside-home\n" {
		t.Fatalf("Git did not resolve the common directory through the symlink: %q, %v", out.Stdout, err)
	}
	runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
	_, err = r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), worktree, "status", "--porcelain")
	if !errors.Is(err, errCodexStopGitPolicy) || len(runner.verbs) != 0 {
		t.Fatalf("symlinked common directory reached Git: %v, commands %v", err, runner.verbs)
	}
}

func TestCodexStopGitHomeBoundaryRefusesSymlinkComponents(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "metadata")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if !insideCodexStopHome(home, dir) || insideCodexStopHome(home, link) {
		t.Fatal("HOME boundary must accept a real directory and refuse its symlink")
	}
}

func TestCodexStopGitConfinesTemporaryIndex(t *testing.T) {
	_, r, _, worktree := newCodexStopGitFixture(t)
	for _, index := range []string{
		filepath.Join(t.TempDir(), "rescue-index-fixture"),
		filepath.Join(r.s.StateDir, "unrelated-index"),
		r.s.StateDir + "/unused/../rescue-index-fixture",
	} {
		runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
		_, err := newCodexStopGitRunner(runner, r.s).Run(t.Context(), Cmd{
			Name: "git", Args: []string{"-C", worktree, "status", "--porcelain"}, Env: []string{"GIT_INDEX_FILE=" + index},
		})
		if !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["status"] != 0 {
			t.Fatalf("unconfined index reached Git: %v, commands %v", err, runner.verbs)
		}
	}
}

func TestCodexStopGitDoesNotDiscoverAnUncheckedAncestor(t *testing.T) {
	_, r, repo, _ := newCodexStopGitFixture(t)
	nested := filepath.Join(repo, "nested")
	// The file passes the config check, but the directory isn't a repository.
	writeFile(t, filepath.Join(nested, ".git", "config"), "")
	runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
	_, err := r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), nested, "status", "--porcelain")
	if !errors.Is(err, errCodexStopGitPolicy) || runner.verbs["status"] != 0 {
		t.Fatalf("unchecked ancestor reached status: %v, commands %v", err, runner.verbs)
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
		{"core.worktree", "../unrelated"},
		{"pull.rebase", "true"},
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
	t.Run("diagnostic shows key without its value", func(t *testing.T) {
		g, r, repo, worktree := newCodexStopGitFixture(t)
		gitRun(t, g.env, repo, "config", "core.worktree", "../private-fixture-value")
		runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}
		_, err := r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), worktree, "status", "--porcelain")
		if !errors.Is(err, errCodexStopGitPolicy) || !strings.Contains(err.Error(), "core.worktree") || strings.Contains(err.Error(), "private-fixture-value") {
			t.Fatalf("unexpected refusal diagnostic: %v", err)
		}
	})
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

func TestCodexStopGitMasksConfigSubsection(t *testing.T) {
	const (
		canary = "fixture-token.12345"
		masked = "url.<subsection>.insteadof"
	)
	g, r, repo, worktree := newCodexStopGitFixture(t)
	gitRun(t, g.env, repo, "config", "--local", "url.https://example.invalid/"+canary+".insteadOf", "https://unused.invalid/")
	runner := codexStopGitFixtureRunner{t: t, verbs: make(map[string]int)}

	_, err := r.s.git(t.Context(), newCodexStopGitRunner(runner, r.s), worktree, "status", "--porcelain")
	if !errors.Is(err, errCodexStopGitPolicy) || !strings.Contains(err.Error(), masked) || strings.Contains(err.Error(), canary) {
		t.Errorf("refusal must identify the key with its subsection masked: %v", err)
	}
	rep, err := Rescue(t.Context(), runner, r.s, r.sess.Name, rescueNow, RescueOptions{
		StopAgent: true, CodexStop: codexStopTestBinding(r.s, r.sess),
	})
	if err != nil || rep.OK || rep.Agent == nil || rep.Agent.CodexRemoteStop == nil || len(rep.Repos) != 1 {
		t.Fatalf("expected a completed stop with a failed Git rescue: %+v, %v", rep, err)
	}
	if !strings.Contains(rep.Repos[0].Error, masked) {
		t.Error("rescue report omitted the masked key")
	}
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), canary) {
		t.Error("rescue report exposed the Git config subsection")
	}
	if runner.verbs["status"] != 0 || runner.verbs["worktree"] != 0 {
		t.Errorf("refused configuration reached operative Git: %v", runner.verbs)
	}
}

func TestCodexStopGitRefusesURLQueryAndFragmentDelimiters(t *testing.T) {
	const remote = "https://example.invalid/fixture"
	if !codexStopHTTPSURL(remote) {
		t.Fatal("plain HTTPS fixture URL was refused")
	}
	for _, suffix := range []string{"?", "?fixture", "#", "#fixture"} {
		if codexStopHTTPSURL(remote + suffix) {
			t.Errorf("HTTPS URL with query or fragment %q was accepted", suffix)
		}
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
