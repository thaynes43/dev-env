package agentd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

func confinedRescueFixtureSettings(s Settings) Settings {
	s.RemoteBase = "https://github.com/example"
	s.Confined = true
	s.Getenv = envOf(map[string]string{protocol.ConfinedEnv: "true"})
	return s
}

func TestConfinedRescueIgnoresRepositoryAndGlobalGitPrograms(t *testing.T) {
	rig := newRescueRig(t)
	rig.s = confinedRescueFixtureSettings(rig.s)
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
	if err == nil || !strings.Contains(err.Error(), "active .gitattributes filter") || rep.OK {
		t.Fatalf("rescue accepted a tree that requires a filter: %+v, %v", rep, err)
	}
	requireAbsent(t, marker)
}

func TestConfinedAnonymousCloneRefusesPrivateRepositoryOnce(t *testing.T) {
	g := newGitFixture(t, "demo")
	s, runner := g.settings(t)
	s = confinedRescueFixtureSettings(s)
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
	rig.s = confinedRescueFixtureSettings(rig.s)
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
