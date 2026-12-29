package agentd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	maxConfinedRescues      = 64
	maxConfinedManifestSize = 64 << 10
)

var errConfinedEntries = errors.New("the confined rescue directory has too many entries")

// Confined reads check the size before reading and enforce it while reading,
// including when the file grows after the open.
func copyConfinedRescueFile(ctx context.Context, shared, abs string, limit int64, dst io.Writer) (fs.FileInfo, string, error) {
	f, info, err := openConfinedRescueFile(shared, abs, limit)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(ctxReader{ctx: ctx, r: f}, info.Size()+1))
	if err != nil {
		return nil, "", err
	}
	if n != info.Size() {
		return nil, "", errors.New("confined rescue file changed while it was read")
	}
	return info, hex.EncodeToString(hash.Sum(nil)), nil
}

func confinedRescueEntries(s Settings, session string) ([]protocol.RescueEntry, error) {
	dir, err := openBeneath(s.SharedDir, filepath.Join(s.SharedDir, protocol.RescueRoot, session), historyDirFlags)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := boundedRescueNames(dir, maxConfinedRescues)
	if err != nil {
		return nil, err
	}
	entries := make([]protocol.RescueEntry, 0, len(names))
	for _, name := range names {
		if !protocol.ValidRescueName(name) {
			continue
		}
		e := protocol.RescueEntry{ID: protocol.RescueID(session, name), Session: session, Name: name, Dir: protocol.RescueDir(session, name)}
		child, err := openBeneath(s.SharedDir, filepath.Join(s.SharedDir, e.Dir), historyDirFlags)
		if err != nil {
			// A bad or vanished entry is not allowed to spoil other rescues.
			e.Error = "confined rescue is not a readable directory"
		} else {
			e = inspectConfinedRescue(s, child, e)
			// Keep the global shelf list small even when the manifest is
			// untrusted. A targeted hold reads the full bounded manifest.
			e.Manifest = nil
			_ = child.Close()
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func inspectConfinedRescue(s Settings, dir *os.File, e protocol.RescueEntry) protocol.RescueEntry {
	if info, err := dir.Stat(); err == nil {
		e.CreatedAt, e.ModifiedAt = info.ModTime().UTC(), info.ModTime().UTC()
	}
	names, err := boundedRescueNames(dir, protocol.MaxHistoryGitFiles)
	if err != nil {
		e.Error = "confined rescue directory cannot be listed within its bound"
		return e
	}
	for _, name := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
			st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size < 0 ||
			st.Size > historyBounds.totalBytes-e.Bytes {
			e.Error = "confined rescue contains an unsupported file"
			return e
		}
		e.Bytes += st.Size
	}
	manifest, _, err := readConfinedManifest(s.SharedDir, e.Session, e.Name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		e.Finished, e.Error = true, "confined rescue manifest is invalid or unreadable"
	default:
		e.Finished, e.Manifest = true, &manifest
	}
	return e
}

func holdConfinedRescue(s Settings, session, stamp string, now time.Time) (protocol.HoldResult, error) {
	e := protocol.RescueEntry{ID: protocol.RescueID(session, stamp), Session: session, Name: stamp, Dir: protocol.RescueDir(session, stamp)}
	d, err := openBeneath(s.SharedDir, filepath.Join(s.SharedDir, e.Dir), historyDirFlags)
	if errors.Is(err, fs.ErrNotExist) {
		return protocol.HoldResult{}, nil
	}
	if err != nil {
		return protocol.HoldResult{}, err
	}
	defer func() { _ = d.Close() }()
	e = inspectConfinedRescue(s, d, e)
	if !e.Finished || e.Error != "" || e.Manifest == nil || !e.Manifest.Complete {
		return protocol.HoldResult{}, errors.New("confined rescue is incomplete or unreadable")
	}
	tv := unix.NsecToTimeval(now.UnixNano())
	if err := unix.Futimes(int(d.Fd()), []unix.Timeval{tv, tv}); err != nil {
		return protocol.HoldResult{}, err
	}
	e.ModifiedAt = now.UTC()
	return protocol.HoldResult{Found: true, Rescue: &e}, nil
}

// removeConfinedRescue never recurses. The rescue writer produces only flat
// directories, and an untrusted directory may contain any other layout.
func removeConfinedRescue(s Settings, e protocol.RescueEntry) error {
	parent, err := openBeneath(s.SharedDir, filepath.Join(s.SharedDir, protocol.RescueRoot, e.Session), historyDirFlags)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	pfd := int(parent.Fd())
	fd, err := unix.Openat(pfd, e.Name, historyDirFlags, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), e.Name)
	defer func() { _ = dir.Close() }()
	names, err := boundedRescueNames(dir, protocol.MaxHistoryGitFiles)
	if err != nil {
		return err
	}
	for _, name := range names {
		// Unlink an entry itself, even if it is a link or pipe. A nested
		// directory is refused by unlinkat; it is never walked.
		if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return unix.Unlinkat(pfd, e.Name, unix.AT_REMOVEDIR)
}

func stageConfinedRestore(ctx context.Context, s Settings, b protocol.RepoBundle) (string, func(), error) {
	dir, err := os.MkdirTemp(s.StateDir, "confined-restore-")
	if err != nil {
		return "", nil, err
	}
	clean := func() { _ = os.RemoveAll(dir) }
	file := filepath.Join(dir, "restore.bundle")
	out, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		clean()
		return "", nil, err
	}
	info, sum, err := copyConfinedRescueFile(ctx, s.SharedDir, filepath.Join(s.SharedDir, filepath.FromSlash(b.File)), b.Size, out)
	err = errors.Join(err, out.Close())
	if err != nil || info.Size() != b.Size || sum != b.SHA256 {
		clean()
		if err == nil {
			err = errors.New("the confined bundle differs from its saved size or digest")
		}
		return "", nil, err
	}
	return file, clean, nil
}

// writeConfinedRescueFile uses an already opened directory for the temporary
// file, rename and sync. It never writes through a name the agent can replace
// with a symlink. The existing durable writer only uses these paths itself.
func writeConfinedRescueFile(shared, dst string, src io.Reader, limit int64) (string, int64, error) {
	d, err := openBeneath(shared, filepath.Dir(dst), historyDirFlags)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = d.Close() }()
	target := filepath.Join(fmt.Sprintf("/proc/self/fd/%d", d.Fd()), filepath.Base(dst))
	sum, n, err := writeDurable(target, io.LimitReader(src, limit+1))
	if err == nil && n > limit {
		err = errTooLarge
	}
	return sum, n, err
}
