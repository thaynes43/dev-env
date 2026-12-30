package agentd

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
)

var errConfinedGit = errors.New("confined rescue refused Git storage it could not verify")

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

const (
	confinedExtraClones        = 4
	confinedOfflineBundleLimit = 256 << 20
	confinedObjectCount        = 250000
)

type confinedRescueGit struct {
	Runner
	s     Settings
	root  string
	trees map[string]confinedGitTree
	repos map[string]confinedRescueRepo
}

type confinedGitTree struct {
	gitDir, originalCommon string
}

type confinedRescueRepo struct {
	worktrees []string
	refused   []protocol.WorktreeRescue
	offline   bool
	refetch   bool
	err       error
}

func newConfinedRescueGit(r Runner, s Settings) (*confinedRescueGit, error) {
	root, err := os.MkdirTemp("", "duet-rescue-git-")
	if err != nil {
		return nil, err
	}
	return &confinedRescueGit{Runner: r, s: s, root: root,
		trees: make(map[string]confinedGitTree), repos: make(map[string]confinedRescueRepo)}, nil
}

func (g *confinedRescueGit) close() { _ = os.RemoveAll(g.root) }

func (g *confinedRescueGit) prepareRepo(ctx context.Context, repo string, primary bool, sess protocol.Session, stamp string) {
	plan := confinedRescueRepo{}
	plan.err = g.prepare(ctx, repo, primary, sess, stamp, &plan)
	g.repos[repo] = plan
}

func (g *confinedRescueGit) prepare(ctx context.Context, repo string, primary bool, sess protocol.Session, stamp string, plan *confinedRescueRepo) error {
	original := filepath.Join(repo, ".git")
	name := filepath.Base(repo)
	if !insideCodexStopHome(g.s.Home, original) || !protocol.ValidHistoryGitFileName(name+".bundle") {
		return errConfinedGit
	}
	remote, defaultBranch := g.s.RemoteURL(name), "main"
	if primary {
		if len(sess.ProjectSnapshot) != 0 {
			snapshot, err := projectcatalog.ParseSnapshot(sess.ProjectSnapshot)
			if err != nil || snapshot.Selected().Name != name {
				return fmt.Errorf("%w: invalid repository binding", errConfinedGit)
			}
			remote, defaultBranch = snapshot.Selected().URL(), snapshot.Selected().DefaultBranch
		}
		if !codexStopHTTPSURL(remote) {
			return fmt.Errorf("%w: confined Git requires a public repository over anonymous HTTPS", errConfinedGit)
		}
	} else {
		remote = confinedExtraRemote(ctx, g.Runner, g.s, original, name)
		plan.offline = remote == ""
	}

	common, err := os.MkdirTemp(g.root, "reference-")
	if err != nil {
		return err
	}
	for _, name := range []string{"refs/remotes/origin", "objects/info", "logs/refs"} {
		if err := os.MkdirAll(filepath.Join(common, name), 0o700); err != nil {
			return err
		}
	}
	config := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n"
	if remote != "" {
		config += "[remote \"origin\"]\n\turl = " + strconv.Quote(remote) + "\n\tfetch = " + originBranchesRefspec + "\n"
	}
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
	partial, err := verifyConfinedObjectStore(ctx, objects, plan.offline)
	if err != nil {
		return err
	}
	plan.refetch = primary && partial
	if err := os.WriteFile(filepath.Join(common, "objects/info/alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	refRoots := []string{"refs/heads", "refs/tags"}
	if plan.offline {
		refRoots = append(refRoots, "refs/remotes", "refs/notes")
	}
	for _, name := range refRoots {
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
			if ref == "refs/stash" || slices.ContainsFunc(refRoots, func(root string) bool { return strings.HasPrefix(ref, root+"/") }) {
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

	if !plan.offline {
		if err := os.WriteFile(filepath.Join(common, "refs/remotes/origin/HEAD"), []byte("ref: refs/remotes/origin/"+defaultBranch+"\n"), 0o600); err != nil {
			return err
		}
	}
	// Keep the common directory available for refs and bundles even if its
	// own checkout cannot be captured.
	g.trees[repo] = confinedGitTree{gitDir: common, originalCommon: original}
	g.checkTree(ctx, plan, repo, original, common, original, stamp)

	registrations := filepath.Join(original, "worktrees")
	if err := noSymlinkComponents(registrations); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			plan.refuse(registrations, errConfinedGit)
		}
		return nil
	}
	dir, err := os.Open(registrations)
	if err != nil {
		plan.refuse(registrations, errConfinedGit)
		return nil
	}
	entries, err := dir.ReadDir(33)
	_ = dir.Close()
	if err != nil && !errors.Is(err, io.EOF) || len(entries) > 32 {
		plan.refuse(registrations, fmt.Errorf("%w: worktree registrations are unreadable or exceed 32", errConfinedGit))
		return nil
	}
	for _, entry := range entries {
		admin := filepath.Join(registrations, entry.Name())
		if !entry.IsDir() {
			plan.refuse(admin, errConfinedGit)
			continue
		}
		wt, shadow, err := g.registeredTree(repo, admin, common, original)
		switch {
		case err != nil:
			plan.refuse(wt, err)
		case shadow != "":
			g.checkTree(ctx, plan, wt, admin, shadow, original, stamp)
			continue
		}
		// A missing checkout has no edits to save. Its HEAD can still be
		// detached, so save that commit from the registration.
		if err := g.anchorRegisteredHead(ctx, repo, admin, stamp); err != nil {
			plan.refuse(wt, err)
		}
	}
	return nil
}

func confinedExtraRemote(ctx context.Context, r Runner, s Settings, original, name string) string {
	config, err := boundedHostFile(filepath.Join(original, "config"), 64<<10, false)
	if err != nil {
		return ""
	}
	cmd := confinedGitCommand(s, "-C", "/", "config", "--no-includes", "--file", "-", "--null", "--get-all", "remote.origin.url")
	cmd.Stdin = bytes.NewReader(config)
	result, err := r.Run(ctx, cmd)
	want := "https://github.com/thaynes43/" + name
	url, terminated := strings.CutSuffix(string(result.Stdout), "\x00")
	if err == nil && terminated && slices.Contains([]string{want, want + ".git", want + "/", want + ".git/"}, url) {
		return want
	}
	return ""
}

func (p *confinedRescueRepo) refuse(path string, err error) {
	p.refused = append(p.refused, protocol.WorktreeRescue{Path: path, Refused: err.Error()})
}

func (g *confinedRescueGit) registeredTree(repo, admin, common, original string) (string, string, error) {
	gitfile, err := boundedHostFile(filepath.Join(admin, "gitdir"), 4096, false)
	if err != nil {
		return admin, "", errConfinedGit
	}
	path := strings.TrimRight(string(gitfile), "\r\n")
	if path == "" || filepath.Clean(path) != path {
		return admin, "", errConfinedGit
	}
	if !filepath.IsAbs(path) {
		// Only leading ".." components are possible in this clean path.
		// The registration directory itself was checked for symlinks.
		path = filepath.Join(admin, path)
	}
	wt := filepath.Dir(path)
	if filepath.Base(path) != ".git" || wt == repo ||
		strings.ContainsAny(path, "\r\n\x00") || !strings.HasPrefix(wt, g.s.Home+string(filepath.Separator)) {
		return admin, "", errConfinedGit
	}
	if err := noSymlinkComponents(wt); errors.Is(err, os.ErrNotExist) {
		return wt, "", nil
	} else if err != nil || g.trees[wt].gitDir != "" {
		return wt, "", errConfinedGit
	}
	back, err := boundedHostFile(path, 4096, false)
	backPath, ok := strings.CutPrefix(strings.TrimRight(string(back), "\r\n"), "gitdir: ")
	if err != nil || !ok || resolveCodexGitPath(wt, backPath) != admin {
		return wt, "", errConfinedGit
	}
	originalCommon, err := boundedHostFile(filepath.Join(admin, "commondir"), 4096, false)
	if err != nil || resolveCodexGitPath(admin, strings.TrimSpace(string(originalCommon))) != original {
		return wt, "", errConfinedGit
	}
	shadow, err := os.MkdirTemp(g.root, "worktree-")
	if err == nil {
		err = os.WriteFile(filepath.Join(shadow, "commondir"), []byte(common+"\n"), 0o600)
	}
	return wt, shadow, err
}

func (g *confinedRescueGit) checkTree(ctx context.Context, plan *confinedRescueRepo, path, src, dst, original, stamp string) {
	if err := g.prepareTree(ctx, path, src, dst, original); err != nil {
		plan.refuse(path, err)
		if err := g.anchorRegisteredHead(ctx, filepath.Dir(original), src, stamp); err != nil {
			plan.refuse(path, err)
		}
		return
	}
	plan.worktrees = append(plan.worktrees, path)
}

func (g *confinedRescueGit) anchorRegisteredHead(ctx context.Context, repo, admin, stamp string) error {
	data, err := boundedHostFile(filepath.Join(admin, "HEAD"), 4096, false)
	head := strings.TrimSuffix(string(data), "\n")
	missing := errors.New("the worktree HEAD could not be included in the bundle")
	if err != nil {
		return missing
	}
	if ref, ok := strings.CutPrefix(head, "ref: "); ok && strings.HasPrefix(ref, "refs/heads/") {
		if _, err := g.run(ctx, repo, "", nil, "show-ref", "--verify", "--quiet", ref); err == nil {
			return nil
		}
		return missing
	}
	if _, err := hex.DecodeString(head); err != nil || len(head) != 40 {
		return missing
	}
	if _, err := g.run(ctx, repo, "", nil, "cat-file", "-e", head+"^{commit}"); err != nil {
		return missing
	}
	ref := "refs/heads/rescue/worktree-" + stamp + "-" + head
	if _, err := g.run(ctx, repo, "", nil, "update-ref", ref, head); err != nil {
		return missing
	}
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
	out, err := g.run(ctx, path, "", nil, "ls-files", "--stage", "-z")
	if err != nil {
		return errConfinedGit
	}
	if err := g.verifyWorktreePaths(ctx, path, out.Stdout); err != nil {
		return err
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

// Check the index before Git can inspect the worktree. Walk visible
// directories in batches, asking Git which candidates are ignored before
// descending. A directory containing tracked paths still needs inspection.
func (g *confinedRescueGit) verifyWorktreePaths(ctx context.Context, root string, index []byte) error {
	tracked := make(map[string]bool)
	for entry := range bytes.SplitSeq(index, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, name, ok := bytes.Cut(entry, []byte{'\t'})
		p := string(name)
		if !ok || !fs.ValidPath(p) || p == "." || bytes.HasPrefix(meta, []byte("160000 ")) {
			return fmt.Errorf("%w: unsupported index path or submodule", errConfinedGit)
		}
		for ; p != "."; p = filepath.Dir(p) {
			tracked[p] = true
		}
	}

	count := 0
	dirs := []string{"."}
	for len(dirs) > 0 {
		var candidates []string
		var next []string
		special := make(map[string]bool)
		for _, dir := range dirs {
			entries, err := os.ReadDir(filepath.Join(root, dir))
			count += len(entries)
			if err != nil || count > 250000 || ctx.Err() != nil {
				return errConfinedGit
			}
			for _, entry := range entries {
				name := entry.Name()
				p := filepath.Join(dir, name)
				if dir == "." && name == ".git" {
					continue
				}
				if name == ".git" {
					return fmt.Errorf("%w: nested Git metadata at %q", errConfinedGit, p)
				}
				irregular := !entry.IsDir() && entry.Type() != 0 && entry.Type() != os.ModeSymlink
				if irregular && (name == ".gitignore" || name == ".gitattributes") {
					return fmt.Errorf("%w: unreadable Git rules at %q", errConfinedGit, p)
				}
				if irregular || name == ".gitmodules" {
					special[p] = true
				} else if !entry.IsDir() {
					continue
				}
				if !tracked[p] {
					// A trailing slash also matches directory-only rules.
					if entry.IsDir() {
						p += "/"
					}
					candidates = append(candidates, p)
				} else if special[p] {
					return fmt.Errorf("%w: unsupported tracked path %q", errConfinedGit, p)
				} else {
					next = append(next, p)
				}
			}
		}
		if len(candidates) != 0 {
			input := strings.Join(candidates, "\x00") + "\x00"
			out, err := g.run(ctx, root, "", strings.NewReader(input), "check-ignore", "--stdin", "-z")
			if err != nil && ExitCodeOf(err) != 1 {
				return errConfinedGit
			}
			ignored := make(map[string]bool)
			for p := range bytes.SplitSeq(out.Stdout, []byte{0}) {
				ignored[string(p)] = true
			}
			for _, path := range candidates {
				if ignored[path] {
					continue
				}
				p, isDir := strings.CutSuffix(path, "/")
				if special[p] {
					return fmt.Errorf("%w: unsupported unignored path %q", errConfinedGit, p)
				}
				if isDir {
					next = append(next, p)
				}
			}
		}
		dirs = next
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

func verifyConfinedObjectStore(ctx context.Context, root string, offline bool) (bool, error) {
	if noSymlinkComponents(root) != nil || strings.ContainsAny(root, "\r\n") {
		return false, errConfinedGit
	}
	if offline {
		if err := checkOfflineConfinedPacks(root); err != nil {
			return false, err
		}
	}
	count := 0
	var size int64
	partial := false
	packDir := filepath.Join(root, "pack")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		count++
		if err != nil || count > confinedObjectCount || ctx.Err() != nil {
			return errConfinedGit
		}
		if !entry.IsDir() {
			if !entry.Type().IsRegular() {
				return errConfinedGit
			}
			if offline {
				info, err := entry.Info()
				if err != nil || info.Size() > confinedOfflineBundleLimit-size {
					return fmt.Errorf("%w: offline object storage exceeds the bundle limit or is unreadable", errConfinedGit)
				}
				size += info.Size()
			}
			if filepath.Dir(path) == packDir && strings.HasSuffix(entry.Name(), ".promisor") {
				partial = true
			}
		}
		return nil
	})
	return partial, err
}

func checkOfflineConfinedPacks(root string) error {
	pack := filepath.Join(root, "pack")
	if err := noSymlinkComponents(pack); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errConfinedGit
	}
	dir, err := os.Open(pack)
	if err != nil {
		return errConfinedGit
	}
	defer func() { _ = dir.Close() }()
	names, err := boundedRescueNames(dir, confinedObjectCount)
	if err != nil {
		return errConfinedGit
	}
	if slices.ContainsFunc(names, func(name string) bool { return strings.HasSuffix(name, ".promisor") }) {
		return fmt.Errorf("%w: an offline partial clone cannot be bundled without its missing objects", errConfinedGit)
	}
	return nil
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
		for _, w := range g.repos[wt].worktrees {
			fmt.Fprintf(&out, "worktree %s\n\n", w)
		}
		return Result{Stdout: []byte(out.String())}, nil
	case "rev-parse --path-format=absolute --git-common-dir":
		return Result{Stdout: []byte(tree.originalCommon)}, nil
	}
	if args[0] == "submodule" {
		return Result{}, errConfinedGit
	}
	if args[0] == "fetch" && g.repos[wt].refetch {
		// Git would otherwise negotiate away old blobs because the alternate
		// already has their commits. Refill only from the trusted origin into
		// the private Git directory. Never import a promisor configuration.
		args = append([]string{"fetch", "--refetch", "--no-filter"}, args[1:]...)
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
	out, err := g.runCommand(ctx, wt, index, c.Stdin, c.Stdout, args...)
	if args[0] == "fetch" && err != nil && confinedAuthenticationError(err) {
		return out, errConfinedPublicRepo
	}
	return out, err
}

func (g *confinedRescueGit) run(ctx context.Context, wt, index string, stdin io.Reader, args ...string) (Result, error) {
	return g.runCommand(ctx, wt, index, stdin, nil, args...)
}

func (g *confinedRescueGit) runCommand(ctx context.Context, wt, index string, stdin io.Reader, stdout io.Writer, args ...string) (Result, error) {
	tree := g.trees[wt]
	cmd := confinedGitCommand(g.s, append([]string{"-C", wt, "--git-dir=" + tree.gitDir, "--work-tree=" + wt}, args...)...)
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin, cmd.Stdout = stdin, stdout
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
	shadow, err := newConfinedRescueGit(r, s)
	if err != nil {
		return ws, newStep(step, nil, err)
	}
	defer shadow.close()
	shadow.prepareRepo(ctx, ws.Clone, true, sess, "resume")
	plan := shadow.repos[ws.Clone]
	if plan.err != nil {
		return ws, newStep(step, nil, plan.err)
	}
	if !slices.Contains(plan.worktrees, ws.Worktree) {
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
