package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessionpublish"
)

func TestPublishCLIReadsCommittedFilesAndSendsOnce(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("Git is required for the publish CLI")
	}
	gitOutput := func(ctx context.Context, args []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, gitBin, args[1:]...)
		cmd.Dir = dir
		cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "LC_ALL=C"}
		return cmd.Output()
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := gitOutput(t.Context(), append([]string{"git"}, args...))
		if err != nil {
			t.Fatalf("local Git %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) {
		git("add", "--all")
		git("-c", "user.name=Publish Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", message)
	}
	git("init", "--initial-branch=main")
	write("obsolete.txt", "old", 0o600)
	commit("base")
	base := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/main", base)
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	git("switch", "-c", "session-branch")
	git("rm", "obsolete.txt")
	write("tool.sh", "# fixture\n", 0o700)
	write("record.bin", "\x00\xff", 0o600)
	if err := os.Symlink("tool.sh", filepath.Join(dir, "tool-link")); err != nil {
		t.Fatal(err)
	}
	commit("working changes")
	h.env.Output = gitOutput
	h.vars["HOSTNAME"] = "my-duet"
	h.vars[envAgentdTokenFile] = h.vars[envTokenFile]
	message := h.write("body.md", "Fixes #12. Thanks @example.")
	args := []string{"publish", "--title", "Example PR", "--body-file", message}

	write("untracked", "pending", 0o600)
	if code := h.run(args...); code != ExitFailed || !strings.Contains(h.stderr.String(), "clean worktree") || len(h.api.requests()) != 0 {
		t.Fatal("publish sent a dirty tree or did not explain the refusal")
	}
	if err := os.Remove(filepath.Join(dir, "untracked")); err != nil {
		t.Fatal(err)
	}

	head := strings.Repeat("a", 40)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, raw []byte) {
		var req apiv1.PublishRequest
		if r.Method != http.MethodPost || r.URL.Path != apiv1.SessionPublishPath("my-duet") ||
			json.Unmarshal(raw, &req) != nil || sessionpublish.Validate(req) != nil || req.Base != base ||
			req.Title != "Example PR" || req.Body != "Fixes #12. Thanks @example." {
			t.Error("CLI did not send the expected publish intent")
		}
		files := map[string]apiv1.PublishFile{}
		for _, file := range req.Files {
			files[file.Path] = file
		}
		expect := func(path, mode, contents string) {
			file, exists := files[path]
			if !exists || file.Mode != mode || file.Content == nil || string(*file.Content) != contents {
				t.Errorf("wrong committed file %s", path)
			}
		}
		expect("record.bin", "100644", "\x00\xff")
		expect("tool-link", "120000", "tool.sh")
		expect("tool.sh", "100755", "# fixture\n")
		if len(files) != 4 || !files["obsolete.txt"].Delete {
			t.Error("CLI dropped a deletion or sent extra files")
		}
		writeTestJSON(w, http.StatusOK, apiv1.PublishResult{Head: head, URL: "https://github.com/example/project/pull/2"})
	}
	if code := h.run(args...); code != ExitOK || len(h.api.requests()) != 1 ||
		!strings.Contains(h.stderr.String(), "Publishing 4 committed file changes") ||
		!strings.Contains(h.stderr.String(), "delete \"obsolete.txt\"") ||
		h.stdout.String() != "https://github.com/example/project/pull/2\nHead "+head+"\n" {
		t.Fatalf("publish CLI: exit %d, stdout %q, stderr %q", code, h.stdout.String(), h.stderr.String())
	}
}

func TestPublishRefusalDistinguishesDisabledAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		status  int
		code    string
		message string
		exit    int
	}{
		{503, apiv1.CodePublishDisabled, "session publishing is disabled on this operator", ExitFailed},
		{502, apiv1.CodePublishUnknown, "the publish outcome is unknown", ExitUnconfirmed},
		{502, "", "", ExitUnconfirmed},
		{409, apiv1.CodeConflict, "the branch moved during publish", ExitFailed},
	} {
		raw, err := json.Marshal(apiv1.ErrorResponse{Error: apiv1.Error{Code: tc.code, Message: tc.message}})
		if err != nil {
			t.Fatal(err)
		}
		got := publishRefusal(tc.status, raw)
		var exit *exitError
		if !errors.As(got, &exit) || exit.code != tc.exit || !strings.Contains(got.Error(), tc.message) {
			t.Errorf("publish refusal = %v, wanted exit %d and %q", got, tc.exit, tc.message)
		}
	}
}

func TestPublishStatusReadsOnlyTheOwnSessionRoute(t *testing.T) {
	h := newHarness(t)
	h.vars["HOSTNAME"] = "my-duet"
	h.vars[envAgentdTokenFile] = h.vars[envTokenFile]
	h.env.Output = func(context.Context, []string) ([]byte, error) {
		t.Fatal("publish --status should not run Git or read a worktree")
		return nil, nil
	}
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.Path != apiv1.SessionPublishPath("my-duet") {
			t.Errorf("publish --status called %s %s", r.Method, r.URL.Path)
		}
		writeTestJSON(w, 200, apiv1.PublishedPull{
			PublishResult: apiv1.PublishResult{Head: strings.Repeat("a", 40), URL: "https://github.com/example/project/pull/2"},
			State:         "open", Checks: []apiv1.PublishedCheck{{Name: "CI", Status: "completed", Conclusion: "success"}},
			ReviewComments: []apiv1.PublishedReviewComment{{ID: 2, Body: "Fixture review as data"}},
		})
	}
	if code := h.run("publish", "--status"); code != ExitOK {
		t.Fatalf("publish status exited %d: %s", code, h.stderr.String())
	}
	var status apiv1.PublishedPull
	if err := json.Unmarshal(h.stdout.Bytes(), &status); err != nil || status.State != "open" ||
		len(status.Checks) != 1 || status.Checks[0].Conclusion != "success" || len(status.ReviewComments) != 1 {
		t.Fatalf("publish status output: %s", h.stdout.String())
	}
}
