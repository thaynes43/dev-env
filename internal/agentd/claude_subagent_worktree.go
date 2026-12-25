package agentd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const claudeSubagentGitFileLimit = 4 << 10

type claudeSubagentLocation struct {
	dir, commit string
}

func readClaudeSubagentLocation(s Settings, path string) claudeSubagentLocation {
	if !claudeSubagentAbsPath(s, path, s.WorkDir()) {
		return claudeSubagentLocation{}
	}
	for dir := path; dir != s.WorkDir(); dir = filepath.Dir(dir) {
		f, err := portalOpenDirectory(dir)
		if errors.Is(err, os.ErrNotExist) {
			return claudeSubagentLocation{dir: path}
		}
		if err != nil {
			return claudeSubagentLocation{}
		}
		var st unix.Stat_t
		err = unix.Fstatat(int(f.Fd()), ".git", &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			_ = f.Close()
			continue
		}
		admin := filepath.Join(dir, ".git")
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			line := claudeSubagentGitFile(f, ".git", claudeSubagentGitFileLimit)
			target, ok := strings.CutPrefix(line, "gitdir: ")
			if ok {
				admin = claudeSubagentGitPath(dir, target)
			} else {
				admin = ""
			}
		case unix.S_IFDIR:
		default:
			admin = ""
		}
		_ = f.Close()
		return claudeSubagentLocation{dir: path, commit: readClaudeSubagentHEAD(s, admin)}
	}
	return claudeSubagentLocation{dir: path}
}

// Resolve a detached HEAD or a normal loose or packed branch ref. Only read
// files from this pod's work and repository directories. Git config, commands,
// hooks and object downloads are unnecessary for a checkout observation.
func readClaudeSubagentHEAD(s Settings, admin string) string {
	if !claudeSubagentAbsPath(s, admin, s.WorkDir(), s.ReposDir()) {
		return ""
	}
	dir, err := portalOpenDirectory(admin)
	if err != nil {
		return ""
	}
	defer func() { _ = dir.Close() }()
	head := claudeSubagentGitFile(dir, "HEAD", claudeSubagentGitFileLimit)
	if claudeSubagentCommitID.MatchString(head) {
		return head
	}
	ref, ok := strings.CutPrefix(head, "ref: refs/")
	if !ok || ref == "" || filepath.Clean(ref) != ref || !filepath.IsLocal(ref) ||
		strings.ContainsAny(ref, "\x00\r\n") {
		return ""
	}
	ref = "refs/" + ref
	common := admin
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), "commondir", &st, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, unix.ENOENT) {
		common = claudeSubagentGitPath(admin, claudeSubagentGitFile(dir, "commondir", claudeSubagentGitFileLimit))
		if !claudeSubagentAbsPath(s, common, s.WorkDir(), s.ReposDir()) {
			return ""
		}
	}
	if loose, err := portalOpenDirectory(filepath.Join(common, filepath.Dir(ref))); err == nil {
		var st unix.Stat_t
		name := filepath.Base(ref)
		statErr := unix.Fstatat(int(loose.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
		commit := claudeSubagentGitFile(loose, name, claudeSubagentGitFileLimit)
		_ = loose.Close()
		if claudeSubagentCommitID.MatchString(commit) {
			return commit
		}
		if !errors.Is(statErr, unix.ENOENT) {
			return ""
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	refs, err := portalOpenDirectory(common)
	if err != nil {
		return ""
	}
	defer func() { _ = refs.Close() }()
	for line := range strings.SplitSeq(claudeSubagentGitFile(refs, "packed-refs", 256<<10), "\n") {
		if commit, name, ok := strings.Cut(line, " "); ok && name == ref && claudeSubagentCommitID.MatchString(commit) {
			return commit
		}
	}
	return ""
}

func claudeSubagentGitPath(dir, path string) string {
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

func claudeSubagentGitFile(dir *os.File, name string, limit int64) string {
	tail := readClaudeAuthTail(dir, name, limit)
	if tail.clipped || tail.changed {
		return ""
	}
	return strings.TrimSpace(string(tail.data))
}
