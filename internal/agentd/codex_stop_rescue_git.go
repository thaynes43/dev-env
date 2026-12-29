package agentd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	checked       map[string]string
	globalChecked bool
	anonymous     bool
}

func newCodexStopGitRunner(r Runner, s Settings) Runner {
	return &codexStopGitRunner{Runner: r, settings: s, checked: make(map[string]string)}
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
			if !filepath.IsAbs(path) || filepath.Clean(path) != path ||
				filepath.Dir(path) != r.settings.StateDir || !strings.HasPrefix(filepath.Base(path), "rescue-index-") {
				return Result{}, errCodexStopGitPolicy
			}
			index = path
		}
	}
	if c.Args[2] == "fetch" {
		// Without a configured origin Git treats the argument as a URL.
		out, err := r.run(ctx, dir, r.checked[dir], "", nil, "remote", "get-url", "origin")
		if err != nil || !codexStopHTTPSURL(strings.TrimSuffix(string(out.Stdout), "\n")) {
			return Result{}, fmt.Errorf("%w: Git config key remote.origin.url", errCodexStopGitPolicy)
		}
	}
	return r.run(ctx, dir, r.checked[dir], index, c.Stdin, c.Args[2:]...)
}

func (r *codexStopGitRunner) run(ctx context.Context, dir, gitDir, index string, stdin io.Reader, args ...string) (Result, error) {
	if r.anonymous {
		full := []string{"-C", dir}
		if gitDir != "" {
			full = append(full, "--git-dir="+gitDir, "--work-tree="+dir)
		}
		cmd := confinedGitCommand(r.settings, append(full, args...)...)
		cmd.Stdin = stdin
		return r.Runner.Run(ctx, cmd)
	}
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
	if gitDir != "" {
		// Keep discovery from falling back to an unchecked ancestor.
		full = append(full, "--git-dir="+gitDir, "--work-tree="+dir)
	}
	cmd := Cmd{Name: codexStopGit, Args: append(full, args...), Env: env, ReplaceEnv: true}
	if stdin != nil {
		cmd.Stdin = stdin
	}
	return r.Runner.Run(ctx, cmd)
}

func (r *codexStopGitRunner) checkWorktree(ctx context.Context, dir string, depth int) error {
	if r.checked[dir] != "" {
		return nil
	}
	if depth > 16 || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || noSymlinkComponents(dir) != nil {
		return errCodexStopGitPolicy
	}
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return errCodexStopGitPolicy
	}
	gitDir := dotGit
	if !info.IsDir() {
		data, err := boundedHostFile(dotGit, 4096, false)
		value, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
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
		// Git strips line endings here, preserving spaces in directory names.
		common = resolveCodexGitPath(gitDir, strings.TrimRight(string(data), "\r\n"))
	} else if !errors.Is(err, os.ErrNotExist) {
		return errCodexStopGitPolicy
	}
	if !insideCodexStopHome(r.settings.Home, common) {
		return errCodexStopGitPolicy
	}
	for _, name := range []string{"remotes", "branches"} {
		if err := checkCodexStopLegacyRemoteDir(filepath.Join(common, name)); err != nil {
			return fmt.Errorf("%w: legacy remote directory %q", errCodexStopGitPolicy, name)
		}
	}
	for _, name := range []string{"objects/info/alternates", "objects/info/http-alternates", "info/grafts"} {
		if _, err := os.Lstat(filepath.Join(common, name)); !errors.Is(err, os.ErrNotExist) {
			return errCodexStopGitPolicy
		}
	}
	if err := r.checkConfig(ctx, filepath.Join(common, "config"), gitDir, dir); err != nil {
		return err
	}
	if err := r.checkOptionalConfig(ctx, filepath.Join(gitDir, "config.worktree"), gitDir, dir); err != nil {
		return err
	}
	if err := r.checkOptionalConfig(ctx, filepath.Join(dir, ".gitmodules"), gitDir, dir); err != nil {
		return err
	}
	files, err := r.run(ctx, dir, gitDir, "", nil, "ls-files", "--stage", "-z")
	if err != nil {
		return errCodexStopGitPolicy
	}
	for entry := range bytes.SplitSeq(files.Stdout, []byte{0}) {
		if !bytes.HasPrefix(entry, []byte("160000 ")) {
			continue
		}
		if r.anonymous {
			return errConfinedGit
		}
		_, path, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok || !filepath.IsLocal(string(path)) {
			return errCodexStopGitPolicy
		}
		sub := filepath.Join(dir, string(path))
		if _, err := os.Lstat(sub); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if noSymlinkComponents(sub) != nil {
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
	candidates, err := r.run(ctx, dir, gitDir, "", nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return errCodexStopGitPolicy
	}
	attrs, err := r.run(ctx, dir, gitDir, "", bytes.NewReader(candidates.Stdout), "check-attr", "-z", "--stdin", "filter")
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
	r.checked[dir] = gitDir
	return nil
}

// Git's standard template creates an empty branches directory. Refuse legacy
// definitions and symlinks, and bound the inspection to the first entry.
func checkCodexStopLegacyRemoteDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errCodexStopGitPolicy
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if entries, err := f.Readdirnames(1); len(entries) != 0 || err != io.EOF {
		return errCodexStopGitPolicy
	}
	return nil
}

func insideCodexStopHome(home, path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && strings.HasPrefix(path, home+string(filepath.Separator)) && noSymlinkComponents(path) == nil
}

func resolveCodexGitPath(dir, path string) string {
	if path == "" || strings.ContainsRune(path, 0) {
		return ""
	}
	if !filepath.IsAbs(path) {
		// Do not clean before resolving. A symlink followed by ".." can
		// resolve to a different directory than the lexical path.
		path = dir + string(filepath.Separator) + path
	}
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != clean {
		return ""
	}
	return clean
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
	if noSymlinkComponents(config) != nil {
		return errCodexStopGitPolicy
	}
	if info, err := os.Lstat(config); err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return errCodexStopGitPolicy
	}
	out, err := r.run(ctx, "/", "", "", nil, "config", "--file", config, "--no-includes", "--null", "--list")
	if err != nil {
		return errCodexStopGitPolicy
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out.Stdout), "\x00"), "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		switch {
		case gitDir == "":
			if !codexStopGlobalSnapshotConfig(key) {
				return codexStopGitConfigError(key)
			}
		case !codexStopRescueConfig(key, value, gitDir, dir):
			return codexStopGitConfigError(key)
		}
	}
	return nil
}

func codexStopGitConfigError(key string) error {
	// A subsection can include a URL or another arbitrary string.
	if first, last := strings.IndexByte(key, '.'), strings.LastIndexByte(key, '.'); first < last && key[first+1:last] != "origin" {
		key = key[:first] + ".<subsection>" + key[last:]
	}
	return fmt.Errorf("%w: Git config key %.128q", errCodexStopGitPolicy, key)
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
			return codexStopHTTPSURL(value)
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

func codexStopHTTPSURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(value, "#")
}
