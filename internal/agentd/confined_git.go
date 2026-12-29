package agentd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
)

var errConfinedGit = errors.New("confined rescue refused Git storage it could not verify")

func isConfined(s Settings) bool {
	return s.Getenv != nil && s.Getenv(protocol.ConfinedEnv) == "true"
}

// confinedGitCommand is also used for the initial anonymous clone, when
// there is no repository config yet. A rescue supplies its own Git directory.
func confinedGitCommand(s Settings, args ...string) Cmd {
	policy := []string{
		"--no-pager",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.splitIndex=false",
		"-c", "core.sparseCheckout=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.askPass=",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "http.followRedirects=false",
		"-c", "fetch.recurseSubmodules=false",
		"-c", "submodule.recurse=false",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
	}
	return Cmd{Name: codexStopGit, Args: append(policy, args...), ReplaceEnv: true, Env: []string{
		"PATH=/usr/bin:/bin", "HOME=/", "XDG_CONFIG_HOME=/dev/null", "LC_ALL=C",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_AUTHOR_NAME=" + s.GitUserName, "GIT_AUTHOR_EMAIL=" + s.GitUserEmail,
		"GIT_COMMITTER_NAME=" + s.GitUserName, "GIT_COMMITTER_EMAIL=" + s.GitUserEmail,
	}}
}

type confinedRescueGit struct {
	Runner
	s     Settings
	root  string
	trees map[string]confinedGitTree
}
type confinedGitTree struct {
	gitDir, originalCommon string
	worktrees              []string
}

func newConfinedRescueGit(ctx context.Context, r Runner, s Settings, repos []string) (*confinedRescueGit, error) {
	root, err := os.MkdirTemp("", "duet-rescue-git-")
	if err != nil {
		return nil, err
	}
	g := &confinedRescueGit{Runner: r, s: s, root: root, trees: make(map[string]confinedGitTree)}
	if len(repos) > 1 {
		g.close()
		return nil, fmt.Errorf("%w: more than one reference clone", errConfinedGit)
	}
	for _, repo := range repos {
		if err := g.prepare(ctx, repo); err != nil {
			g.close()
			return nil, err
		}
	}
	return g, nil
}

func (g *confinedRescueGit) close() { _ = os.RemoveAll(g.root) }

func (g *confinedRescueGit) prepare(ctx context.Context, repo string) error {
	original := filepath.Join(repo, ".git")
	if !insideCodexStopHome(g.s.Home, original) {
		return errConfinedGit
	}
	name := filepath.Base(repo)
	remote, defaultBranch := g.s.RemoteURL(name), "main"
	if sess, err := LoadSession(g.s.Getenv); err == nil {
		if sess.Repo != name {
			return fmt.Errorf("%w: unexpected reference clone", errConfinedGit)
		}
		if len(sess.ProjectSnapshot) != 0 {
			snapshot, err := projectcatalog.ParseSnapshot(sess.ProjectSnapshot)
			if err != nil || snapshot.Selected().Name != name {
				return fmt.Errorf("%w: invalid repository binding", errConfinedGit)
			}
			remote, defaultBranch = snapshot.Selected().URL(), snapshot.Selected().DefaultBranch
		}
	}
	if !codexStopHTTPSURL(remote) {
		return fmt.Errorf("%w: confined Git requires a public repository over anonymous HTTPS", errConfinedGit)
	}

	common := filepath.Join(g.root, "reference")
	for _, name := range []string{"refs/remotes/origin", "objects/info", "logs/refs"} {
		if err := os.MkdirAll(filepath.Join(common, name), 0o700); err != nil {
			return err
		}
	}
	// The URL comes from the session and template, never from the repository.
	config := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n" +
		"[remote \"origin\"]\n\turl = " + strconv.Quote(remote) + "\n\tfetch = " + originBranchesRefspec + "\n"
	if err := os.WriteFile(filepath.Join(common, "config"), []byte(config), 0o600); err != nil {
		return err
	}
	// No replacement objects, shallow boundaries, local alternate storage,
	// split indexes or repository-wide exclude/attribute files are imported.
	// Refuse the formats we cannot prove without those inputs.
	for _, name := range []string{"shallow", "reftable", "commondir", "objects/info/alternates", "objects/info/http-alternates", "info/grafts", "info/attributes"} {
		if _, err := os.Lstat(filepath.Join(original, name)); !errors.Is(err, os.ErrNotExist) {
			return errConfinedGit
		}
	}
	objects := filepath.Join(original, "objects")
	if err := verifyConfinedObjectStore(ctx, objects); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(common, "objects/info/alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	for _, name := range []string{"refs/heads", "refs/tags"} {
		if err := copyConfinedRefs(ctx, original, common, name); err != nil {
			return err
		}
	}
	for _, name := range []string{"refs/stash", "logs/refs/stash", "info/exclude"} {
		if err := copyConfinedMetadata(original, common, name, 8<<20, true); err != nil {
			return err
		}
	}
	if data, err := boundedHostFile(filepath.Join(original, "packed-refs"), 8<<20, false); err == nil {
		var kept []string
		for _, line := range strings.Split(string(data), "\n") {
			_, ref, _ := strings.Cut(line, " ")
			if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/") || ref == "refs/stash" {
				kept = append(kept, line)
			}
		}
		if len(kept) != 0 {
			if err := os.WriteFile(filepath.Join(common, "packed-refs"), []byte(strings.Join(kept, "\n")+"\n"), 0o600); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errConfinedGit
	}

	if err := os.WriteFile(filepath.Join(common, "refs/remotes/origin/HEAD"), []byte("ref: refs/remotes/origin/"+defaultBranch+"\n"), 0o600); err != nil {
		return err
	}
	if err := g.prepareTree(ctx, repo, original, common, original); err != nil {
		return err
	}
	trees := []string{repo}
	registrations := filepath.Join(original, "worktrees")
	if _, err := os.Lstat(registrations); errors.Is(err, os.ErrNotExist) {
		g.trees[repo] = confinedGitTree{common, original, trees}
		return nil
	}
	if noSymlinkComponents(registrations) != nil {
		return errConfinedGit
	}
	dir, err := os.Open(registrations)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(33)
	_ = dir.Close()
	if err != nil && !errors.Is(err, io.EOF) || len(entries) > 32 {
		return errConfinedGit
	}
	for i, entry := range entries {
		admin := filepath.Join(registrations, entry.Name())
		if !entry.IsDir() {
			return errConfinedGit
		}
		gitfile, err := boundedHostFile(filepath.Join(admin, "gitdir"), 4096, false)
		if err != nil {
			return errConfinedGit
		}
		path := strings.TrimRight(string(gitfile), "\r\n")
		if !filepath.IsAbs(path) {
			path = filepath.Join(admin, path)
		}
		wt := filepath.Dir(path)
		if filepath.Base(path) != ".git" || wt == repo || strings.ContainsAny(wt, "\r\n") || !insideCodexStopHome(g.s.Home, wt) || g.trees[wt].gitDir != "" {
			return errConfinedGit
		}
		back, err := boundedHostFile(path, 4096, false)
		backPath, ok := strings.CutPrefix(strings.TrimRight(string(back), "\r\n"), "gitdir: ")
		if err != nil || !ok || resolveCodexGitPath(wt, backPath) != admin {
			return errConfinedGit
		}
		originalCommon, err := boundedHostFile(filepath.Join(admin, "commondir"), 4096, false)
		if err != nil || resolveCodexGitPath(admin, strings.TrimSpace(string(originalCommon))) != original {
			return errConfinedGit
		}
		shadow := filepath.Join(g.root, fmt.Sprintf("worktree-%d", i))
		if err := os.Mkdir(shadow, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(shadow, "commondir"), []byte(common+"\n"), 0o600); err != nil {
			return err
		}
		if err := g.prepareTree(ctx, wt, admin, shadow, original); err != nil {
			return err
		}
		trees = append(trees, wt)
	}
	g.trees[repo] = confinedGitTree{common, original, trees}
	return nil
}

func (g *confinedRescueGit) prepareTree(ctx context.Context, path, src, dst, originalCommon string) error {
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sparse-checkout", "info/sparse-checkout", "info/attributes"} {
		if _, err := os.Lstat(filepath.Join(src, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: in-progress operation or unsupported attributes", errConfinedGit)
		}
	}
	for _, name := range []string{"HEAD", "index"} {
		if err := copyConfinedMetadata(src, dst, name, 32<<20, name != "HEAD"); err != nil {
			return err
		}
	}
	g.trees[path] = confinedGitTree{gitDir: dst, originalCommon: originalCommon}
	// Git's status and add may enter nested repositories. Check the index
	// for gitlinks before either. Refuse nested metadata and special files
	// even when they are ignored, so no child repository can supply settings.
	count := 0
	if err := filepath.WalkDir(path, func(file string, entry fs.DirEntry, err error) error {
		count++
		if err != nil || count > 250000 || ctx.Err() != nil {
			return errConfinedGit
		}
		if file == filepath.Join(path, ".git") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Name() == ".git" || entry.Name() == ".gitmodules" ||
			!entry.IsDir() && entry.Type() != 0 && entry.Type() != os.ModeSymlink {
			return errConfinedGit
		}
		return nil
	}); err != nil {
		return err
	}
	out, err := g.run(ctx, path, "", nil, "ls-files", "--stage", "-z")
	if err != nil {
		return errConfinedGit
	}
	for entry := range bytes.SplitSeq(out.Stdout, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("160000 ")) {
			return fmt.Errorf("%w: submodule index", errConfinedGit)
		}
	}
	flags, err := g.run(ctx, path, "", nil, "ls-files", "-v", "-z")
	if err != nil {
		return errConfinedGit
	}
	for entry := range bytes.SplitSeq(flags.Stdout, []byte{0}) {
		if len(entry) > 0 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return fmt.Errorf("%w: index flags hide working tree changes", errConfinedGit)
		}
	}
	// No filter driver from the original repo is available. Refuse active
	// filters rather than silently snapshot a different representation.
	files, err := g.run(ctx, path, "", nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return errConfinedGit
	}
	attrs, err := g.run(ctx, path, "", bytes.NewReader(files.Stdout), "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return errConfinedGit
	}
	parts := bytes.Split(attrs.Stdout, []byte{0})
	if (len(parts)-1)%3 != 0 || len(parts[len(parts)-1]) != 0 {
		return errConfinedGit
	}
	for i := 2; i < len(parts)-1; i += 3 {
		if !bytes.Equal(parts[i], []byte("unspecified")) && !bytes.Equal(parts[i], []byte("unset")) {
			return fmt.Errorf("%w: an active .gitattributes filter needs manual recovery", errConfinedGit)
		}
	}
	return nil
}

func copyConfinedMetadata(src, dst, name string, limit int, optional bool) error {
	source := filepath.Join(src, name)
	if err := noSymlinkComponents(source); err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errConfinedGit
	}
	data, err := boundedHostFile(source, limit, false)
	if err != nil {
		return errConfinedGit
	}
	target := filepath.Join(dst, name)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o600)
}

func copyConfinedRefs(ctx context.Context, src, dst, subtree string) error {
	count := 0
	root := filepath.Join(src, subtree)
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		count++
		if path == root && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || count > 20000 || ctx.Err() != nil {
			return errConfinedGit
		}
		if entry.IsDir() {
			return nil
		}
		return copyConfinedMetadata(src, dst, strings.TrimPrefix(path, src+string(filepath.Separator)), 4096, false)
	})
}

func verifyConfinedObjectStore(ctx context.Context, root string) error {
	if noSymlinkComponents(root) != nil || strings.ContainsAny(root, "\r\n") {
		return errConfinedGit
	}
	count := 0
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		count++
		if err != nil || count > 250000 || ctx.Err() != nil {
			return errConfinedGit
		}
		if entry.IsDir() || entry.Type().IsRegular() {
			return nil
		}
		return errConfinedGit
	})
}

func (g *confinedRescueGit) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name != "git" || len(c.Args) < 3 || c.Args[0] != "-C" {
		return Result{}, errConfinedGit
	}
	wt, args := c.Args[1], c.Args[2:]
	tree, ok := g.trees[wt]
	if !ok {
		return Result{}, errConfinedGit
	}
	switch strings.Join(args, " ") {
	case "worktree list --porcelain":
		var out strings.Builder
		for _, w := range tree.worktrees {
			fmt.Fprintf(&out, "worktree %s\n\n", w)
		}
		return Result{Stdout: []byte(out.String())}, nil
	case "rev-parse --path-format=absolute --git-common-dir":
		return Result{Stdout: []byte(tree.originalCommon)}, nil
	}
	if args[0] == "submodule" {
		return Result{}, errConfinedGit
	}
	index := ""
	for _, e := range c.Env {
		if v, ok := strings.CutPrefix(e, "GIT_INDEX_FILE="); ok {
			if filepath.Dir(v) != g.s.StateDir || !strings.HasPrefix(filepath.Base(v), "rescue-index-") {
				return Result{}, errConfinedGit
			}
			index = v
		}
	}
	out, err := g.run(ctx, wt, index, c.Stdin, args...)
	if args[0] == "fetch" && err != nil && confinedAuthenticationError(err) {
		return out, errConfinedPublicRepo
	}
	return out, err
}

func (g *confinedRescueGit) run(ctx context.Context, wt, index string, stdin io.Reader, args ...string) (Result, error) {
	tree := g.trees[wt]
	cmd := confinedGitCommand(g.s, append([]string{"-C", wt, "--git-dir=" + tree.gitDir, "--work-tree=" + wt}, args...)...)
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin = stdin
	return g.Runner.Run(ctx, cmd)
}

var errConfinedPublicRepo = errors.New("confined Git needs a public repository accessible over anonymous HTTPS")

func confinedAuthenticationError(err error) bool {
	// GitHub returns either an authorization refusal or a prompt for an
	// anonymous request it cannot serve. Git cannot distinguish a private
	// repository from one that does not exist.
	var command *CmdError
	if !errors.As(err, &command) {
		return false
	}
	message := strings.ToLower(command.Stderr)
	for _, indication := range []string{
		"could not read username", "authentication failed", "repository not found",
		"error: 401", "error: 403", "error: 404", "terminal prompts disabled",
	} {
		if strings.Contains(message, indication) {
			return true
		}
	}
	return false
}

func resumeConfinedRepo(ctx context.Context, r Runner, s Settings, sess protocol.Session, ws protocol.Workspace) (protocol.Workspace, Step) {
	const step = "repo"
	shadow, err := newConfinedRescueGit(ctx, r, s, []string{ws.Clone})
	if err != nil {
		return ws, newStep(step, nil, err)
	}
	defer shadow.close()
	if _, ok := shadow.trees[ws.Worktree]; !ok {
		return ws, newStep(step, nil, errors.New("the confined worktree needs recovery before it can resume"))
	}
	notes, err := ensureWorktree(ctx, shadow, s, ws, sess, nil)
	if err != nil {
		return ws, newStep(step, notes, err)
	}
	ws.Head, err = s.git(ctx, shadow, ws.Worktree, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return ws, newStep(step, notes, errors.New("the confined worktree HEAD could not be verified"))
	}
	ws.Source, err = sessionTaskSource(s, sess)
	if err != nil {
		notes = append(notes, "WARN the task source record could not be verified")
	}
	return ws, newStep(step, notes, nil)
}

// Boot must register a new Git worktree. These commands work on a new
// clone created by this same boot. Existing clones use the private view.
type confinedBootGit struct {
	Runner
	s Settings
}

func (r confinedBootGit) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name != "git" {
		return Result{}, errConfinedGit
	}
	args, dir := c.Args, ""
	if len(args) >= 2 && args[0] == "-C" {
		dir, args = args[1], args[2:]
	}
	var options []string
	for len(args) >= 2 && args[0] == "-c" {
		options, args = append(options, args[:2]...), args[2:]
	}
	if len(args) == 0 {
		return Result{}, errConfinedGit
	}
	if dir == "" {
		if args[0] != "clone" || len(args) < 3 || !codexStopHTTPSURL(args[len(args)-2]) {
			return Result{}, errConfinedPublicRepo
		}
		// A complete clone avoids fetching objects from an agent-supplied
		// promisor remote during rescue.
		filtered := make([]string, 0, len(args))
		for _, arg := range args {
			if arg != "--filter=blob:none" {
				filtered = append(filtered, arg)
			}
		}
		cmd := confinedGitCommand(r.s, append(append([]string{"-C", "/"}, options...), filtered...)...)
		out, err := r.Runner.Run(ctx, cmd)
		if confinedAuthenticationError(err) {
			return out, errConfinedPublicRepo
		}
		return out, err
	}
	verify := &codexStopGitRunner{Runner: r.Runner, settings: r.s, anonymous: true, checked: make(map[string]string)}
	if err := verify.checkWorktree(ctx, dir, 0); err != nil {
		return Result{}, err
	}
	if args[0] == "fetch" {
		out, err := verify.run(ctx, dir, verify.checked[dir], "", nil, "remote", "get-url", "origin")
		if err != nil || !codexStopHTTPSURL(strings.TrimSpace(string(out.Stdout))) {
			return Result{}, errConfinedPublicRepo
		}
	}
	out, err := verify.run(ctx, dir, verify.checked[dir], "", c.Stdin, append(options, args...)...)
	if args[0] == "fetch" && confinedAuthenticationError(err) {
		return out, errConfinedPublicRepo
	}
	return out, err
}
