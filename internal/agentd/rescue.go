package agentd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// rescueUntrackedCap is v1's limit on untracked files a rescue commits: more
// is renders, recordings or an unignored venv, a human's call.
var rescueUntrackedCap int64 = 50 << 20

// rescueFetchTimeout bounds the fetch that tells which refs origin lacks.
const rescueFetchTimeout = 60 * time.Second

// rescueLockFile serialises rescues in one pod.
const rescueLockFile = "rescue.lock"

// Rescue is `agentd ctl rescue`, step 1 of D-10 with v1's rules (D-43): in
// every clone under ~/repos, every worktree's tracked edits and untracked files
// (gitignored ones excluded) are committed to rescue/<worktree>-<stamp>, and a
// detached HEAD whose commit is on no ref is anchored on such a branch. v1
// switched the worktree onto the rescue branch; agentd commits through a
// temporary index instead and leaves the worktree, its index and its branch as
// they were, because a v2 session can be resumed after its rescue. It refuses a
// worktree with a merge or rebase in progress, an unproved untracked nested
// repo, a submodule holding work origin lacks, or more than 50 MiB untracked.
// A proved same-clone nested worktree is rescued separately (DESIGN-079).
// Rescue branches are never pushed (D-10).
//
// Then it writes D-10 step 2's bundle of the unpushed refs to the shared volume
// (D-48, writeBundles). With opt.StopAgent it first stops the agent CLI, so the
// rescue is the worktree's last state: the operator asks for that before it
// deletes a pod.
//
// A volume that holds nothing (volumeEmpty) gets a report that says so and
// nothing else: the rescue writes nothing to it, so it stays empty for the
// next look (D-55).
func Rescue(ctx context.Context, r Runner, s Settings, session string, now time.Time, opt RescueOptions) (protocol.RescueReport, error) {
	// Named remote hosts do not publish the ordinary agent PID. Fence and drain
	// their whole dedicated container before even inspecting Git for rescue.
	// A refusal returns no snapshot, rather than an apparently stopped CLI.
	var remoteStop *protocol.AgentStop
	if opt.CodexStop != nil && (!opt.StopAgent || !opt.CodexStop.Valid()) {
		return protocol.RescueReport{}, errCodexStopBinding
	}
	if opt.StopAgent {
		sess, enabled, err := codexRemoteStopDecision(s)
		if err != nil {
			return protocol.RescueReport{}, err
		}
		recovery := enabled && sess.CodexStopRecovery && sess.Workspace == nil &&
			s.WorkspaceID == "" && !sess.PrivateHistoryRetained
		if opt.CodexStop != nil && (!recovery || opt.WorkspaceStopProof != nil ||
			opt.CodexStop.SessionUID != sess.SessionUID || opt.CodexStop.PodUID != s.PodUID) {
			return protocol.RescueReport{}, errCodexStopBinding
		}
		if recovery && opt.CodexStop == nil {
			return protocol.RescueReport{}, errCodexStopBinding
		}
		if enabled {
			var unlock func()
			remoteStop, unlock, err = stopCodexRemoteForRescue(ctx, s, sess, opt.StopGrace)
			if err != nil {
				return protocol.RescueReport{}, err
			}
			defer unlock()
			if opt.CodexStop != nil {
				receipt := opt.CodexStop.Receipt()
				remoteStop.CodexRemoteStop = &receipt
				r = newCodexStopGitRunner(r, s)
			}
		}
	}
	if s.WorkspaceID != "" {
		if opt.StrictHome {
			return protocol.RescueReport{}, errors.New("--strict-home checks a private HOME; this session works in a shared workspace")
		}
		return rescueSharedTask(ctx, r, s, session, now, opt)
	}
	if opt.WorkspaceStopProof != nil {
		return protocol.RescueReport{}, errors.New("workspace stop proof cannot authorize a private rescue")
	}
	if s.Getenv != nil {
		if sess, err := LoadSession(s.Getenv); err == nil && sess.Workspace != nil {
			return protocol.RescueReport{}, errors.New("shared session lacks its operator workspace binding; refusing private rescue")
		}
	}
	empty, err := volumeEmpty(s)
	if err != nil {
		return protocol.RescueReport{}, err
	}
	if empty {
		rep := protocol.RescueReport{Session: session, Stamp: now.UTC().Format("20060102-1504"), StartedAt: now.UTC(),
			Repos: []protocol.RepoRescue{}, OK: true, CleanAndPushed: true, VolumeEmpty: true}
		if opt.StopAgent {
			// Only reads agentd's pid file, which an empty volume lacks.
			if remoteStop != nil {
				rep.Agent = remoteStop
			} else {
				rep.Agent = stopAgent(s, opt.StopGrace)
			}
		}
		if opt.StrictHome {
			// Nothing on the volume holds .git, so the check passes.
			rep.StrictHome = &protocol.StrictHomeCheck{}
		}
		rep.FinishedAt = time.Now().UTC()
		return rep, nil
	}
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		return protocol.RescueReport{}, err
	}
	unlock, err := lockFile(s.statePath(rescueLockFile))
	if err != nil {
		return protocol.RescueReport{}, err
	}
	defer unlock()

	rep := protocol.RescueReport{Session: session, Stamp: now.UTC().Format("20060102-1504"), StartedAt: now.UTC(), Repos: []protocol.RepoRescue{}, OK: true, CleanAndPushed: true}
	if opt.StopAgent {
		if remoteStop != nil {
			rep.Agent = remoteStop
		} else {
			rep.Agent = stopAgent(s, opt.StopGrace)
		}
	}
	repos, err := clonesIn(s.ReposDir())
	if err != nil {
		return protocol.RescueReport{}, err
	}
	if opt.StrictHome {
		// Before anything is committed or bundled: a refusal leaves the
		// volume and the shared volume as they were.
		rep.StrictHome = strictHome(ctx, r, s, repos)
		if rep.StrictHome.Refused != "" {
			rep.OK, rep.CleanAndPushed = false, false
			rep.FinishedAt = time.Now().UTC()
			return rep, nil
		}
	}
	for _, repo := range repos {
		rr := rescueRepo(ctx, r, s, repo, rep.Stamp)
		if rr.Error != "" {
			rep.OK = false
		}
		if rr.Error != "" || !rr.Fetched || len(rr.UnpushedRefs) > 0 {
			rep.CleanAndPushed = false
		}
		for _, w := range rr.Worktrees {
			if w.Refused != "" {
				rep.OK = false
			}
			if w.Dirty || w.Refused != "" || w.RescueBranch != "" {
				rep.CleanAndPushed = false
			}
		}
		rep.Repos = append(rep.Repos, rr)
	}
	if len(repos) == 0 {
		rep.NoClone = noCloneProof(s)
	}
	writeBundles(ctx, r, s, &rep, now)
	rep.FinishedAt = time.Now().UTC()
	return rep, nil
}

// lostAndFound is the directory mkfs.ext4 puts at the root of every ext4
// volume, gasha01-rbd's included.
const lostAndFound = "lost+found"

// volumeEmpty reports whether the session volume holds nothing a pod wrote:
// at most an empty lost+found and the shared volume's own mount point, whose
// content is not on the session volume. That is what a volume whose pod never
// started looks like, and agentd's boot writes ~/.agentd before anything else,
// so no agent ever ran on it. It is the one case where a volume without the
// session's clone proves it holds no work (D-51, D-55). Anything else, one
// file or an unreadable lost+found, is not empty, and the rescue goes on as
// usual.
func volumeEmpty(s Settings) (bool, error) {
	entries, err := os.ReadDir(s.Home)
	if err != nil {
		return false, err
	}
	shared := filepath.Clean(s.SharedDir)
	for _, e := range entries {
		p := filepath.Join(s.Home, e.Name())
		switch {
		case e.Name() == lostAndFound && e.IsDir():
			inner, err := os.ReadDir(p)
			if err != nil || len(inner) > 0 {
				return false, nil
			}
		case p == shared && e.IsDir() && sharedIsMounted(p, s.Home) == nil:
		default:
			return false, nil
		}
	}
	return true, nil
}

var errCodexStopBinding = errors.New("a Codex stop requires an eligible operation bound to this Session and pod")

// RescueOptions are `agentd ctl rescue`'s flags.
type RescueOptions struct {
	// CodexStop binds a stop to the named remote Session and this exact pod.
	CodexStop *protocol.CodexStopBinding
	// WorkspaceStopProof is fresh controller input for a distinct hold Pod,
	// supplied through bounded stdin on every shared rescue attempt.
	WorkspaceStopProof *protocol.WorkspaceStopProof
	// StopAgent stops the agent CLI before the rescue (--stop-agent, D-48).
	StopAgent bool
	// StopGrace is how long the stop waits after SIGTERM before SIGKILL.
	StopGrace time.Duration
	// StrictHome refuses the rescue when a repository lies outside ~/repos
	// and its worktrees (--strict-home, DESIGN-061 section 3; strictHome).
	// A task Session's clean-up sets it, because only the bundle outlives
	// the HOME. Without it the rescue is as it always was.
	StrictHome bool
}

// clonesIn lists the git clones directly under dir, skipping hidden entries
// (a clone in progress lives in a dot directory).
func clonesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if isNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if fi, err := os.Stat(filepath.Join(p, ".git")); err == nil && fi.IsDir() {
			out = append(out, p)
		}
	}
	return out, nil
}

func rescueRepo(ctx context.Context, r Runner, s Settings, repo, stamp string) protocol.RepoRescue {
	rr := protocol.RepoRescue{Path: repo, Worktrees: []protocol.WorktreeRescue{}}
	fctx, cancel := context.WithTimeout(ctx, rescueFetchTimeout)
	_, err := s.git(fctx, r, repo, originFetchArgs("--prune", "--quiet")...)
	cancel()
	if err != nil {
		// Stale remote refs can only make more refs look unpushed, the safe
		// direction; but they prove nothing, so CleanAndPushed stays false.
		rr.FetchError = cmdDetail(err)
	} else {
		rr.Fetched = true
	}
	wts, err := worktreeEntries(ctx, r, s, repo)
	if err != nil {
		rr.Error = "worktree list: " + cmdDetail(err)
		return rr
	}
	rr.Worktrees = rescueCloneWorktrees(ctx, r, s, repo, stamp, wts)
	refs, err := unpushedRefs(ctx, r, s, repo)
	if err != nil {
		rr.Error = "unpushed refs: " + cmdDetail(err)
		return rr
	}
	rr.UnpushedRefs = refs
	return rr
}

type worktreeEntry struct {
	path     string
	prunable bool
}

// listWorktrees is the strict HOME check's view of the worktree list.
func listWorktrees(ctx context.Context, r Runner, s Settings, repo string) ([]string, error) {
	entries, err := worktreeEntries(ctx, r, s, repo)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if !entry.prunable {
			paths = append(paths, entry.path)
		}
	}
	return paths, nil
}

func worktreeEntries(ctx context.Context, r Runner, s Settings, repo string) ([]worktreeEntry, error) {
	out, err := s.git(ctx, r, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var entries []worktreeEntry
	for block := range strings.SplitSeq(out, "\x00\x00") {
		var entry worktreeEntry
		bare := false
		for line := range strings.SplitSeq(block, "\x00") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				entry.path = strings.TrimPrefix(line, "worktree ")
			case line == "bare":
				bare = true
			case line == "prunable", strings.HasPrefix(line, "prunable "):
				entry.prunable = true
			}
		}
		if entry.path != "" && !bare {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// nestedWorktree records the root and Git admin directory seen at discovery.
// A matching path and backlink after a replacement no longer prove that root.
type nestedWorktree struct {
	root  fs.FileInfo
	admin fs.FileInfo
}

func rescueCloneWorktrees(ctx context.Context, r Runner, s Settings, repo, stamp string, entries []worktreeEntry) []protocol.WorktreeRescue {
	proofs := make(map[string]nestedWorktree)
	children := make(map[string]map[string]bool)
	refusals := make(map[string]string)
	listed := make(map[string]int, len(entries))
	for _, entry := range entries {
		listed[filepath.Clean(entry.path)]++
	}
	for _, entry := range entries {
		parent, rel := enclosingWorktree(entry.path, entries)
		if parent == "" {
			continue
		}
		if listed[filepath.Clean(entry.path)] > 1 {
			refusals[entry.path] = "the nested worktree has multiple registrations"
			continue
		}
		if entry.prunable {
			if _, err := os.Lstat(entry.path); !isNotExist(err) {
				refusals[entry.path] = "a prunable nested worktree still has a path"
			}
			continue
		}
		proof, err := proveNestedWorktree(ctx, r, s, repo, parent, rel)
		if err != nil {
			refusals[entry.path] = err.Error()
			continue
		}
		proofs[entry.path] = proof
		if children[parent] == nil {
			children[parent] = make(map[string]bool)
		}
		children[parent][rel] = true
	}

	recheck := func(path string, before nestedWorktree) string {
		parent, rel := enclosingWorktree(path, entries)
		after, err := proveNestedWorktree(ctx, r, s, repo, parent, rel)
		if err != nil || !os.SameFile(before.root, after.root) || !os.SameFile(before.admin, after.admin) {
			return "the nested worktree changed during rescue"
		}
		return ""
	}
	reports := make([]protocol.WorktreeRescue, 0, len(entries))
	seen := make(map[string]bool)
	for _, entry := range entries {
		if seen[entry.path] {
			continue
		}
		seen[entry.path] = true
		why := refusals[entry.path]
		if why == "" && entry.prunable {
			continue
		}
		proof, nested := proofs[entry.path]
		if nested {
			why = recheck(entry.path, proof)
		}
		if why != "" {
			reports = append(reports, protocol.WorktreeRescue{Path: entry.path, Refused: why})
			continue
		}
		reports = append(reports, rescueCheckout(ctx, r, s, entry.path, stamp, &cloneCheckout{
			children: children[entry.path], nested: nested,
		}))
	}
	// A parent may be visited after its child. Recheck the exemptions even
	// when the child was clean and produced no rescue ref.
	for i, w := range reports {
		if proof, nested := proofs[w.Path]; nested && w.Refused == "" {
			reports[i].Refused = recheck(w.Path, proof)
		}
	}
	return reports
}

func enclosingWorktree(path string, entries []worktreeEntry) (parent, rel string) {
	for _, other := range entries {
		if other.prunable || len(other.path) <= len(parent) || path == other.path {
			continue
		}
		if r, err := filepath.Rel(other.path, path); err == nil && filepath.IsLocal(r) && r != "." {
			parent, rel = other.path, r
		}
	}
	return parent, rel
}

func proveNestedWorktree(ctx context.Context, r Runner, s Settings, repo, parent, rel string) (nestedWorktree, error) {
	var proof nestedWorktree
	path := filepath.Join(parent, rel)
	canonical := filepath.Join(resolvedPath(parent), rel)
	root, err := os.Lstat(path)
	if err != nil || !root.IsDir() || resolvedPath(path) != canonical {
		return proof, errors.New("cannot verify the nested worktree root")
	}
	dotGit := filepath.Join(path, ".git")
	gitfile, err := boundedHostFile(dotGit, 4096, false)
	target, ok := strings.CutPrefix(string(gitfile), "gitdir: ")
	if err != nil || !ok {
		return proof, errors.New("the nested worktree needs a regular gitfile")
	}
	adminPath, err := rescueGitLink(path, target)
	adminRoot := filepath.Join(resolvedPath(filepath.Join(repo, ".git")), "worktrees")
	if err != nil || filepath.Dir(adminPath) != adminRoot {
		return proof, errors.New("the nested worktree admin directory is outside this clone")
	}
	admin, err := os.Lstat(adminPath)
	if err != nil || !admin.IsDir() {
		return proof, errors.New("cannot verify the nested worktree admin directory")
	}
	backlink, err := boundedHostFile(filepath.Join(adminPath, "gitdir"), 4096, false)
	back, backErr := rescueGitLink(adminPath, string(backlink))
	if err != nil || backErr != nil || back != filepath.Join(canonical, ".git") {
		return proof, errors.New("cannot verify the nested worktree gitdir backlink")
	}
	same, err := sameRepository(ctx, r, s, path, repo)
	if err != nil || !same {
		return proof, errors.New("the nested worktree does not share this clone's Git directory")
	}
	// Keep significant whitespace, including a newline in a worktree name.
	top, err := rescueGitOutput(ctx, r, s, path, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSuffix(string(top), "\n") != canonical {
		return proof, errors.New("cannot verify Git's nested worktree top level")
	}
	gitDir, err := s.git(ctx, r, path, "rev-parse", "--absolute-git-dir")
	if err != nil || resolvedPath(gitDir) != adminPath {
		return proof, errors.New("cannot verify Git's nested worktree admin directory")
	}
	return nestedWorktree{root: root, admin: admin}, nil
}

func rescueGitLink(base, text string) (string, error) {
	path := strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
	if path == "" {
		return "", errors.New("empty Git path")
	}
	if !filepath.IsAbs(path) {
		path = base + string(filepath.Separator) + path
	}
	return filepath.EvalSymlinks(path)
}

func rescueWorktree(ctx context.Context, r Runner, s Settings, wt, stamp string) protocol.WorktreeRescue {
	return rescueCheckout(ctx, r, s, wt, stamp, nil)
}

type cloneCheckout struct {
	children map[string]bool // exact paths relative to this checkout
	nested   bool            // this checkout is a proved nested worktree
}

func rescueCheckout(ctx context.Context, r Runner, s Settings, wt, stamp string, checkout *cloneCheckout) protocol.WorktreeRescue {
	w := protocol.WorktreeRescue{Path: wt}
	head, err := s.git(ctx, r, wt, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		w.Refused = "no HEAD commit"
		if errors.Is(err, errCodexStopGitPolicy) {
			w.Refused = err.Error()
		}
		return w
	}
	w.Head = head
	if b, err := s.git(ctx, r, wt, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		w.Branch = b
	}
	gitDir, err := s.git(ctx, r, wt, "rev-parse", "--absolute-git-dir")
	if err != nil {
		w.Refused = "cannot resolve its git dir: " + cmdDetail(err)
		return w
	}
	for _, f := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		if exists(filepath.Join(gitDir, f)) {
			w.Refused = "a merge or rebase is in progress (" + f + ")"
			return w
		}
	}
	// Refuse a submodule holding work the rescue cannot reach, so the volume
	// is kept and a human decides.
	if why, err := submoduleProblem(ctx, r, wt); err != nil {
		w.Refused = "git submodule status failed: " + cmdDetail(err)
		return w
	} else if why != "" {
		w.Refused = why + "; rescue does not reach into submodules"
		return w
	}
	var untracked []byte
	statusMode := "--untracked-files=all"
	if checkout != nil {
		if why := nestedDirectoryProblem(ctx, r, s, wt, checkout.children); why != "" {
			w.Refused = why
			return w
		}
		if len(checkout.children) > 0 {
			if why := trackedOverlap(ctx, r, s, wt, checkout.children); why != "" {
				w.Refused = why
				return w
			}
			statusMode = "--untracked-files=no"
		}
	}
	// --no-optional-locks: never take the index lock from a running agent.
	st, err := s.git(ctx, r, wt, "--no-optional-locks", "status", "--porcelain=v1", statusMode)
	if err != nil {
		w.Refused = "git status failed: " + cmdDetail(err)
		return w
	}
	w.Dirty = st != ""
	separateStaging := statusMode == "--untracked-files=no"
	if w.Dirty || separateStaging {
		var children map[string]bool
		if checkout != nil {
			children = checkout.children
		}
		var why string
		untracked, why = rescueUntracked(ctx, r, s, wt, children)
		if why != "" {
			w.Refused = why
			return w
		}
		w.Dirty = w.Dirty || len(untracked) > 0
	}
	var commit string
	if w.Dirty {
		commit, err = commitWIP(ctx, r, s, wt, gitDir, w, separateStaging, untracked)
		if err != nil {
			w.Refused = err.Error()
			return w
		}
	} else if w.Branch == "" {
		// A clean detached HEAD loses nothing unless its commit is on no ref.
		on, err := s.git(ctx, r, wt, "for-each-ref", "--contains", head, "--count=1", "refs/heads", "refs/remotes", "refs/tags")
		if err != nil {
			w.Refused = "for-each-ref failed: " + cmdDetail(err)
			return w
		}
		if on == "" {
			commit = head
		}
	}
	if commit != "" {
		w.RescueBranch, err = createCheckoutRescueRef(ctx, r, s, wt, stamp, commit, checkout != nil && checkout.nested)
		if err != nil {
			w.Refused = err.Error()
		}
	}
	return w
}

// submoduleProblem names a reason to refuse a worktree because of a
// submodule, or returns "". A submodule's own edits and commits live in its
// own repo, which the rescue commit (it records only the gitlink) and the ref
// list never reach. So a submodule passes only when it is clean and origin has
// everything it holds: not drifted from the recorded commit (+) or conflicted
// (U), no uncommitted change, no stash, and no branch, tag or HEAD commit that
// its origin lacks. One never initialized (-) holds nothing of its own.
func submoduleProblem(ctx context.Context, r Runner, wt string) (string, error) {
	if !exists(filepath.Join(wt, ".gitmodules")) {
		return "", nil
	}
	env := append(append([]string(nil), gitEnv...), "GIT_OPTIONAL_LOCKS=0")
	gitOut := func(dir string, args ...string) (string, error) {
		res, err := r.Run(ctx, Cmd{Name: "git", Args: append([]string{"-C", dir}, args...), Env: env})
		return strings.TrimSpace(string(res.Stdout)), err
	}
	out, err := gitOut(wt, "submodule", "status", "--recursive")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		state := line[0]
		f := strings.Fields(line[1:])
		if len(f) < 2 {
			continue
		}
		path := f[1]
		switch state {
		case '-':
			continue
		case '+', 'U':
			return fmt.Sprintf("submodule %s is not at its recorded commit", path), nil
		}
		sub := filepath.Join(wt, path)
		if st, err := gitOut(sub, "status", "--porcelain=v1", "--untracked-files=all"); err != nil || st != "" {
			return fmt.Sprintf("submodule %s has uncommitted changes", path), nil
		}
		if st, err := gitOut(sub, "stash", "list"); err != nil || st != "" {
			return fmt.Sprintf("submodule %s has a stash", path), nil
		}
		if extra, err := gitOut(sub, "rev-list", "-n", "1", "HEAD", "--branches", "--tags", "--not", "--remotes=origin"); err != nil || extra != "" {
			return fmt.Sprintf("submodule %s has commits its origin lacks", path), nil
		}
	}
	return "", nil
}

func rescueGitOutput(ctx context.Context, r Runner, s Settings, wt string, args ...string) ([]byte, error) {
	res, err := r.Run(ctx, privateGitCommand(s, Cmd{Name: "git", Args: append([]string{"-C", wt}, args...), Env: gitEnv}))
	return res.Stdout, err
}

func belowRescueRoot(name, root string) bool {
	return strings.HasPrefix(name, root+string(filepath.Separator))
}

func inRescueRoots(name string, roots map[string]bool) bool {
	for root := range roots {
		if name == root || belowRescueRoot(name, root) {
			return true
		}
	}
	return false
}

// trackedOverlap checks the index and HEAD. A staged deletion must not hide a
// child occupying a path that the parent still tracks in HEAD.
func trackedOverlap(ctx context.Context, r Runner, s Settings, wt string, children map[string]bool) string {
	for _, args := range [][]string{{"ls-files", "--cached", "-z"}, {"ls-tree", "-r", "--name-only", "-z", "HEAD"}} {
		out, err := rescueGitOutput(ctx, r, s, wt, args...)
		if err != nil {
			return "cannot check tracked paths around nested worktrees: " + cmdDetail(err)
		}
		for name := range strings.SplitSeq(string(out), "\x00") {
			for child := range children {
				if name != "" && (name == child || belowRescueRoot(name, child) || belowRescueRoot(child, name)) {
					return fmt.Sprintf("nested worktree %q overlaps tracked path %q", child, name)
				}
			}
		}
	}
	return ""
}

// Git can flatten a stale gitfile into ordinary untracked files, or omit it
// entirely when the checkout is empty. Look for markers in the untracked
// directory roots Git reports, without entering ignored or proved worktrees.
func nestedDirectoryProblem(ctx context.Context, r Runner, s Settings, wt string, children map[string]bool) string {
	out, err := rescueGitOutput(ctx, r, s, wt, "ls-files", "--others", "--directory", "--exclude-standard", "-z")
	if err != nil {
		return "git ls-files failed: " + cmdDetail(err)
	}
	var dirs []string
	for path := range strings.SplitSeq(string(out), "\x00") {
		if name, isDir := strings.CutSuffix(path, "/"); isDir && !inRescueRoots(name, children) {
			dirs = append(dirs, name)
		}
	}
	if len(dirs) == 0 {
		return ""
	}
	out, err = rescueGitOutput(ctx, r, s, wt, "ls-files", "--others", "--ignored", "--directory", "--exclude-standard", "-z")
	if err != nil {
		return "cannot check ignored directories: " + cmdDetail(err)
	}
	ignored := make(map[string]bool)
	for path := range strings.SplitSeq(string(out), "\x00") {
		if name, isDir := strings.CutSuffix(path, "/"); isDir {
			ignored[filepath.Join(wt, name)] = true
		}
	}
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(wt, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(wt, path)
			if err != nil {
				return err
			}
			if ignored[path] || children[rel] {
				return fs.SkipDir
			}
			marker, err := repositoryAt(path)
			if err != nil {
				return err
			}
			if marker != "" {
				return fmt.Errorf("an untracked nested git repo: %s/", rel)
			}
			return ctx.Err()
		})
		if err != nil {
			return err.Error()
		}
	}
	return ""
}

// rescueUntracked checks the cap and returns the literal names eligible for
// staging. Git uses a trailing slash for an untracked repository boundary.
func rescueUntracked(ctx context.Context, r Runner, s Settings, wt string, children map[string]bool) ([]byte, string) {
	out, err := rescueGitOutput(ctx, r, s, wt, "ls-files", "-o", "--exclude-standard", "-z")
	if err != nil {
		return nil, "git ls-files failed: " + cmdDetail(err)
	}
	var names []byte
	var total int64
	for name := range bytes.SplitSeq(out, []byte{0}) {
		if len(name) == 0 || inRescueRoots(strings.TrimSuffix(string(name), "/"), children) {
			continue
		}
		if bytes.HasSuffix(name, []byte("/")) {
			return nil, "an untracked nested git repo: " + string(name)
		}
		if fi, err := os.Lstat(filepath.Join(wt, string(name))); err == nil {
			total += fi.Size()
		}
		names = append(append(names, name...), 0)
	}
	if total > rescueUntrackedCap {
		return nil, fmt.Sprintf("%d MiB of untracked files (cap %d MiB)", total>>20, rescueUntrackedCap>>20)
	}
	return names, ""
}

// commitWIP commits the worktree's state through a copy of its index, so the
// worktree, its index and its branch stay untouched.
func commitWIP(ctx context.Context, r Runner, s Settings, wt, gitDir string, w protocol.WorktreeRescue, separateStaging bool, untracked []byte) (string, error) {
	tmp, err := os.CreateTemp(s.StateDir, "rescue-index-*")
	if err != nil {
		return "", err
	}
	index := tmp.Name()
	defer func() { _ = os.Remove(index) }()
	src, err := os.Open(filepath.Join(gitDir, "index"))
	switch {
	case err == nil:
		_, err = io.Copy(tmp, src)
		_ = src.Close()
		if err != nil {
			_ = tmp.Close()
			return "", err
		}
		if err := tmp.Close(); err != nil {
			return "", err
		}
	case isNotExist(err):
		// git refuses a zero-byte index file but reads a missing one as empty.
		_ = tmp.Close()
		if err := os.Remove(index); err != nil {
			return "", err
		}
	default:
		_ = tmp.Close()
		return "", err
	}
	env := append(append([]string(nil), gitEnv...), "GIT_INDEX_FILE="+index)
	run := func(args ...string) (string, error) {
		res, err := r.Run(ctx, privateGitCommand(s, Cmd{Name: "git", Args: append([]string{"-C", wt}, args...), Env: env}))
		if err != nil {
			return "", fmt.Errorf("git %s: %s", args[0], cmdDetail(err))
		}
		return strings.TrimSpace(string(res.Stdout)), nil
	}
	if separateStaging {
		if _, err := run("add", "-u"); err != nil {
			return "", err
		}
		if len(untracked) > 0 {
			args := []string{"-C", wt, "--no-optional-locks", "--literal-pathspecs", "add", "--pathspec-from-file=-", "--pathspec-file-nul"}
			if _, err := r.Run(ctx, privateGitCommand(s, Cmd{Name: "git", Args: args, Env: env, Stdin: bytes.NewReader(untracked)})); err != nil {
				return "", fmt.Errorf("git add untracked files: %s", cmdDetail(err))
			}
		}
	} else if _, err := run("add", "-A"); err != nil {
		return "", err
	}
	tree, err := run("write-tree")
	if err != nil {
		return "", err
	}
	was := w.Branch
	if was == "" {
		was = "a detached HEAD"
	}
	msg := fmt.Sprintf("wip: rescued by agentd from %s (was on %s @ %s)", wt, was, short(w.Head))
	return run("commit-tree", tree, "-p", w.Head, "-m", msg)
}

func createRescueRef(ctx context.Context, r Runner, s Settings, wt, stamp, commit string) (string, error) {
	return createCheckoutRescueRef(ctx, r, s, wt, stamp, commit, false)
}

// createRescueRef creates refs/heads/rescue/<worktree>-<stamp> at commit,
// failing rather than moving a ref that exists; a second rescue in the same
// minute gets a numeric suffix.
func createCheckoutRescueRef(ctx context.Context, r Runner, s Settings, wt, stamp, commit string, nested bool) (string, error) {
	base := "rescue/" + filepath.Base(wt) + "-" + stamp
	if s.WorkspaceID != "" {
		// The slash bounds the namespace: task a cannot snapshot a peer
		// named a-b through a common string prefix.
		base = "rescue/" + filepath.Base(wt) + "/" + stamp
	} else if nested {
		if _, err := s.git(ctx, r, wt, "check-ref-format", "refs/heads/"+base); ExitCodeOf(err) == 1 {
			id := sha256.Sum256([]byte(wt))
			base = fmt.Sprintf("rescue/worktree-%x-%s", id[:8], stamp)
		}
	}
	var lastErr error
	for i := 1; i <= 20; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		if _, err := s.git(ctx, r, wt, "rev-parse", "--verify", "--quiet", "refs/heads/"+name); err == nil {
			continue
		}
		// The empty old value makes update-ref refuse a ref that exists.
		if _, err := s.git(ctx, r, wt, "update-ref", "-m", "agentd rescue", "refs/heads/"+name, commit, ""); err != nil {
			lastErr = err
			continue
		}
		return name, nil
	}
	if lastErr == nil {
		lastErr = errors.New("every name is taken")
	}
	return "", fmt.Errorf("could not create a rescue branch %s: %s", base, cmdDetail(lastErr))
}

// unpushedRefs lists the local branches and tags, and every stash entry,
// whose commits origin's refs do not contain. refs/stash names only the newest
// entry; the older ones live only in its reflog, so each entry is listed as
// stash@{n}, which step 5 anchors before it bundles.
func unpushedRefs(ctx context.Context, r Runner, s Settings, repo string) ([]protocol.Ref, error) {
	out, err := s.git(ctx, r, repo, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
	if err != nil {
		return nil, err
	}
	var cands []protocol.Ref
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if sha, name, ok := strings.Cut(sc.Text(), " "); ok {
			cands = append(cands, protocol.Ref{Name: name, Commit: sha})
		}
	}
	stashes, err := s.git(ctx, r, repo, "stash", "list", "--format=%H")
	if err != nil {
		return nil, err
	}
	n := 0
	for _, sha := range strings.Fields(stashes) {
		cands = append(cands, protocol.Ref{Name: fmt.Sprintf("stash@{%d}", n), Commit: sha})
		n++
	}
	var refs []protocol.Ref
	for _, ref := range cands {
		extra, err := s.git(ctx, r, repo, "rev-list", "-n", "1", ref.Commit, "--not", "--remotes=origin")
		if err != nil {
			return nil, err
		}
		if extra != "" {
			refs = append(refs, ref)
		}
	}
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// lockFile takes an exclusive lock, or fails at once if another process holds
// it.
func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another rescue is running in this pod")
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
