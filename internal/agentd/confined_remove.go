package agentd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

const confinedWalkDepth = 24

// openPruneDir pins a directory without requiring access to its contents. In
// particular, a bind mount, a different device, and a symlink cannot be opened.
func openPruneDir(parent int, name string) (int, error) {
	return unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
}

func removeConfinedTree(ctx context.Context, parent int, name string, expected unix.Stat_t, work int) (bool, error) {
	fd, err := openPruneDir(parent, name)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := samePruneDir(fd, expected); err != nil {
		return false, err
	}
	w := confinedTree{ctx: ctx, root: fd, left: work, open: openPruneDir}
	done, err := w.empty(fd, 0)
	if err != nil || !done {
		return false, err
	}
	return unlinkPruneDir(parent, name, expected)
}

type confinedTree struct {
	ctx  context.Context
	root int
	left int
	open func(parent int, name string) (int, error)
}

// Once a Session is gone, the shelf owns this tree. It works only relative to
// pinned descriptors. Deep subtrees are moved within this same session root,
// allowing subsequent passes to reach them with the same descriptor and work
// budgets. A stopped pass leaves everything under the same session directory.
func (w *confinedTree) empty(fd, depth int) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Mode&0o700 != 0o700 {
		// O_PATH pins even a mode-000 directory. Change its mode without
		// resolving an attacker-controlled name or opening its contents.
		if err := chmodConfinedDir(fd, unix.Fchmodat); err != nil {
			return false, err
		}
	}
	readFD, err := unix.Openat(fd, ".", historyDirFlags, 0)
	if err != nil {
		return false, err
	}
	dir := os.NewFile(uintptr(readFD), "confined rescue directory")
	defer func() { _ = dir.Close() }()
	done := true
	var firstErr error
	for w.left > 0 {
		if err := w.ctx.Err(); err != nil {
			return false, err
		}
		names, err := dir.Readdirnames(1)
		if errors.Is(err, io.EOF) {
			return done, firstErr
		}
		if err != nil {
			return false, err
		}
		w.left--
		removed, err := w.removeEntry(fd, names[0], depth)
		done = done && removed
		if firstErr == nil {
			firstErr = err
		}
	}
	return false, firstErr
}

func chmodConfinedDir(fd int, fchmodat func(int, string, uint32, int) error) error {
	err := fchmodat(fd, "", 0o700, unix.AT_EMPTY_PATH)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		// Older kernels implement chmod but do not support AT_EMPTY_PATH.
		// procfs addresses the descriptor pinned by openPruneDir.
		return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), 0o700)
	}
	return err
}

func (w *confinedTree) removeEntry(parent int, name string, depth int) (bool, error) {
	// Unlink frees files, hard links, symlinks, pipes and sockets without
	// opening their targets. Only a directory needs to be traversed.
	err := unix.Unlinkat(parent, name, 0)
	switch {
	case err == nil || errors.Is(err, fs.ErrNotExist):
		return true, nil
	case !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM):
		return false, err
	}
	fd, err := w.open(parent, name)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, fs.ErrNotExist) {
		// Replaced before the open. The next pass can unlink the new entry.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if depth+1 == confinedWalkDepth {
		var suffix [16]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return false, err
		}
		nameAtRoot := fmt.Sprintf(".shelf-prune-%x", suffix)
		if err := samePruneEntry(parent, name, st); err != nil {
			return false, err
		}
		// The rename moves the entry itself, so even a swapped-in symlink
		// stays a symlink. NOREPLACE protects all other data in the tree.
		return false, unix.Renameat2(parent, name, w.root, nameAtRoot, unix.RENAME_NOREPLACE)
	}
	done, err := w.empty(fd, depth+1)
	if err != nil || !done {
		return false, err
	}
	return unlinkPruneDir(parent, name, st)
}

func samePruneDir(fd int, want unix.Stat_t) error {
	var got unix.Stat_t
	if err := unix.Fstat(fd, &got); err != nil {
		return err
	}
	return comparePruneInode(got, want)
}

func samePruneEntry(parent int, name string, want unix.Stat_t) error {
	var got unix.Stat_t
	if err := unix.Fstatat(parent, name, &got, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	return comparePruneInode(got, want)
}

func comparePruneInode(got, want unix.Stat_t) error {
	if got.Ino != want.Ino || got.Dev != want.Dev {
		return errors.New("the directory changed during the confined prune")
	}
	return nil
}

func unlinkPruneDir(parent int, name string, want unix.Stat_t) (bool, error) {
	if err := samePruneEntry(parent, name, want); err != nil {
		return false, err
	}
	err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
	if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.ENOTDIR) {
		return false, nil
	}
	return err == nil, err
}
