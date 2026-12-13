package agentd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Bound rescue starts Git only after c1 has quiesced the pod. That prevents
// supported writers from racing these checks. Raw exec remains outside the
// stop's trust boundary.
const codexStopGit = "/usr/bin/git"

var errCodexStopGitPolicy = errors.New("the Codex stop rescue refused an unverified Git configuration or worktree")

type codexStopGitRunner struct {
	Runner
	settings      Settings
	checked       map[string]bool
	globalChecked bool
}

func newCodexStopGitRunner(r Runner, s Settings) Runner {
	return &codexStopGitRunner{Runner: r, settings: s, checked: make(map[string]bool)}
}

func (r *codexStopGitRunner) LookPath(name string) (string, error) {
	if name != "git" {
		return "", errCodexStopGitPolicy
	}
	return codexStopGit, nil
}

func (r *codexStopGitRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name != "git" || len(c.Args) < 3 || c.Args[0] != "-C" || (c.Args[2] != "--no-optional-locks" && strings.HasPrefix(c.Args[2], "-")) {
		return Result{}, errCodexStopGitPolicy
	}
	dir := c.Args[1]
	if !r.globalChecked {
		if err := r.checkGlobalSnapshotConfig(ctx); err != nil {
			return Result{}, err
		}
		r.globalChecked = true
	}
	if err := r.checkWorktree(ctx, dir, 0); err != nil {
		return Result{}, err
	}
	var index string
	for _, value := range c.Env {
		if path, ok := strings.CutPrefix(value, "GIT_INDEX_FILE="); ok {
			if filepath.Dir(path) != r.settings.StateDir || !strings.HasPrefix(filepath.Base(path), "rescue-index-") {
				return Result{}, errCodexStopGitPolicy
			}
			index = path
		}
	}
	return r.run(ctx, dir, index, c.Stdin, c.Args[2:]...)
}

func (r *codexStopGitRunner) run(ctx context.Context, dir, index string, stdin io.Reader, args ...string) (Result, error) {
	// Keep Git's child commands in protected image paths. No inherited config,
	// program, network proxy, repository, or object selector reaches Git.
	env := []string{
		"PATH=/usr/bin:/bin", "HOME=" + r.settings.Home, "XDG_CONFIG_HOME=" + filepath.Join(r.settings.Home, ".config"),
		"LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_AUTHOR_NAME=" + r.settings.GitUserName, "GIT_AUTHOR_EMAIL=" + r.settings.GitUserEmail,
		"GIT_COMMITTER_NAME=" + r.settings.GitUserName, "GIT_COMMITTER_EMAIL=" + r.settings.GitUserEmail,
	}
	if index != "" {
		env = append(env, "GIT_INDEX_FILE="+index)
	}
	full := []string{
		"-C", dir,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.askPass=",
		"-c", "credential.helper=", "-c", "credential.https://github.com.helper=" + projectSyncGitHelper,
		"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "http.followRedirects=false",
		"-c", "fetch.recurseSubmodules=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
	}
	cmd := Cmd{Name: codexStopGit, Args: append(full, args...), Env: env, ReplaceEnv: true}
	if stdin != nil {
		cmd.Stdin = stdin
	}
	return r.Runner.Run(ctx, cmd)
}

func (r *codexStopGitRunner) checkWorktree(ctx context.Context, dir string, depth int) error {
	if r.checked[dir] {
		return nil
	}
	if depth > 16 || !insideCodexStopHome(r.settings.Home, dir) {
		return errCodexStopGitPolicy
	}
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil || !insideCodexStopHome(r.settings.Home, dotGit) {
		return errCodexStopGitPolicy
	}
	gitDir := dotGit
	if !info.IsDir() {
		data, err := boundedHostFile(dotGit, 4096, false)
		value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
		if err != nil || !ok || value == "" {
			return errCodexStopGitPolicy
		}
		gitDir = resolveCodexGitPath(dir, value)
	}
	if !insideCodexStopHome(r.settings.Home, gitDir) {
		return errCodexStopGitPolicy
	}
	common := gitDir
	if data, err := boundedHostFile(filepath.Join(gitDir, "commondir"), 4096, false); err == nil {
		common = resolveCodexGitPath(gitDir, strings.TrimSpace(string(data)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return errCodexStopGitPolicy
	}
	if !insideCodexStopHome(r.settings.Home, common) ||
		r.checkConfig(ctx, filepath.Join(common, "config"), gitDir, dir) != nil ||
		r.checkOptionalConfig(ctx, filepath.Join(gitDir, "config.worktree"), gitDir, dir) != nil ||
		r.checkOptionalConfig(ctx, filepath.Join(dir, ".gitmodules"), gitDir, dir) != nil {
		return errCodexStopGitPolicy
	}
	for _, name := range []string{"objects/info/alternates", "objects/info/http-alternates", "info/grafts"} {
		if _, err := os.Lstat(filepath.Join(common, name)); !errors.Is(err, os.ErrNotExist) {
			return errCodexStopGitPolicy
		}
	}
	files, err := r.run(ctx, dir, "", nil, "ls-files", "--stage", "-z")
	if err != nil {
		return errCodexStopGitPolicy
	}
	for entry := range bytes.SplitSeq(files.Stdout, []byte{0}) {
		if !bytes.HasPrefix(entry, []byte("160000 ")) {
			continue
		}
		_, path, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok || !filepath.IsLocal(string(path)) {
			return errCodexStopGitPolicy
		}
		sub := filepath.Join(dir, string(path))
		if _, err := os.Lstat(sub); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if !insideCodexStopHome(r.settings.Home, sub) {
			return errCodexStopGitPolicy
		}
		if _, err := os.Lstat(filepath.Join(sub, ".git")); errors.Is(err, os.ErrNotExist) {
			continue // Git cannot inspect a submodule which was never initialized.
		}
		if err := r.checkWorktree(ctx, sub, depth+1); err != nil {
			return err
		}
	}
	// Check the active filter attribute for every candidate index entry and
	// unignored file. Dropping a required clean filter would alter the saved tree.
	candidates, err := r.run(ctx, dir, "", nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return errCodexStopGitPolicy
	}
	attrs, err := r.run(ctx, dir, "", bytes.NewReader(candidates.Stdout), "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return errCodexStopGitPolicy
	}
	parts := bytes.Split(attrs.Stdout, []byte{0})
	if (len(parts)-1)%3 != 0 || len(parts[len(parts)-1]) != 0 {
		return errCodexStopGitPolicy
	}
	for i := 2; i < len(parts)-1; i += 3 {
		if !bytes.Equal(parts[i], []byte("unspecified")) && !bytes.Equal(parts[i], []byte("unset")) {
			return errCodexStopGitPolicy
		}
	}
	r.checked[dir] = true
	return nil
}

func insideCodexStopHome(home, path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && strings.HasPrefix(path, home+string(filepath.Separator)) && noSymlinkComponents(path) == nil
}

func resolveCodexGitPath(dir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

func (r *codexStopGitRunner) checkOptionalConfig(ctx context.Context, config, gitDir, dir string) error {
	if _, err := os.Lstat(config); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return r.checkConfig(ctx, config, gitDir, dir)
}

func (r *codexStopGitRunner) checkConfig(ctx context.Context, config, gitDir, dir string) error {
	// Config parsing is a protected Git call outside the worktree, with a
	// specific file and includes disabled. It cannot start repository helpers.
	if !insideCodexStopHome(r.settings.Home, config) {
		return errCodexStopGitPolicy
	}
	if info, err := os.Lstat(config); err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return errCodexStopGitPolicy
	}
	out, err := r.run(ctx, "/", "", nil, "config", "--file", config, "--no-includes", "--null", "--list")
	if err != nil {
		return errCodexStopGitPolicy
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out.Stdout), "\x00"), "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		switch {
		case gitDir == "":
			if !codexStopGlobalSnapshotConfig(key) {
				return errCodexStopGitPolicy
			}
		case !codexStopRescueConfig(key, value, gitDir, dir):
			return errCodexStopGitPolicy
		}
	}
	return nil
}

// The two normal global config files stay out of Git's effective config.
// Refuse overrides that would otherwise silently change which files are saved
// or their conversion when the source's config is isolated.
func (r *codexStopGitRunner) checkGlobalSnapshotConfig(ctx context.Context) error {
	if r.settings.Getenv != nil {
		xdg := r.settings.Getenv("XDG_CONFIG_HOME")
		if xdg != "" && filepath.Clean(xdg) != filepath.Join(r.settings.Home, ".config") {
			return errCodexStopGitPolicy
		}
	}
	for _, name := range []string{".gitconfig", ".config/git/config"} {
		if err := r.checkOptionalConfig(ctx, filepath.Join(r.settings.Home, name), "", ""); err != nil {
			return err
		}
	}
	return nil
}

func codexStopGlobalSnapshotConfig(key string) bool {
	section, _, _ := strings.Cut(key, ".")
	if section == "include" || section == "includeif" {
		return false
	}
	switch key {
	case "core.excludesfile", "core.attributesfile", "core.autocrlf", "core.eol",
		"core.symlinks", "core.ignorecase", "core.precomposeunicode":
		return false
	default:
		return true
	}
}

// Allow Git's ordinary clone, branch, linked-worktree and submodule metadata.
// Programs, include directives, URL rewrites, transport overrides and unknown
// repository extensions fail closed before an operative command.
func codexStopRescueConfig(key, value, gitDir, dir string) bool {
	switch key {
	case "", "core.repositoryformatversion", "core.filemode", "core.bare", "core.logallrefupdates",
		"core.ignorecase", "core.precomposeunicode", "core.autocrlf", "core.eol", "core.symlinks",
		"extensions.worktreeconfig", "extensions.objectformat":
		return true
	case "core.worktree":
		return value != "" && resolveCodexGitPath(gitDir, value) == dir
	}
	section, tail, _ := strings.Cut(key, ".")
	option := strings.LastIndexByte(tail, '.')
	if option <= 0 {
		return false
	}
	// Subsection names can contain dots. The option name is the final token.
	field := tail[option+1:]
	switch section {
	case "remote":
		switch field {
		case "url":
			u, err := url.Parse(value)
			return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
		case "fetch", "promisor", "partialclonefilter", "tagopt":
			return true
		}
	case "branch":
		return field == "remote" || field == "merge" || field == "rebase"
	case "submodule":
		return field == "path" || field == "url" || field == "active"
	}
	return false
}
