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
	"slices"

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

// ListConfinedRescues reads one session on the dedicated claim. The ordinary
// shelf list stays independent of this mount.
func ListConfinedRescues(s Settings, session string) (protocol.RescueList, error) {
	list := protocol.RescueList{Rescues: []protocol.RescueEntry{}}
	confined, err := confinedShelfSettings(s, session)
	if err != nil {
		return list, err
	}
	entries, err := confinedRescueEntries(confined, session)
	if errors.Is(err, fs.ErrNotExist) {
		return list, nil
	}
	if err != nil {
		return list, err
	}
	records := confinedPrune{state: filepath.Join(s.SharedDir, confinedPruneState)}
	record, err := records.record(session)
	for i := range entries {
		entries[i].Confined = true
		if err == nil {
			entries[i].GoneAt = &record.GoneAt
		}
	}
	list.Rescues = append(list.Rescues, entries...)
	sortRescues(list.Rescues)
	return list, nil
}

// HoldConfinedRescue inspects one rescue without changing the shelf's record of
// when its Session disappeared. Automatic restores use the ordinary shelf.
func HoldConfinedRescue(s Settings, id string) (protocol.HoldResult, error) {
	session, stamp, err := protocol.ParseRescueID(id)
	if err != nil {
		return protocol.HoldResult{}, err
	}
	s, err = confinedShelfSettings(s, session)
	if err != nil {
		return protocol.HoldResult{}, err
	}
	return holdConfinedRescue(s, session, stamp)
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
	files := make(map[string]int64, len(names))
	for _, name := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
			st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size < 0 ||
			st.Size > historyBounds.totalBytes-e.Bytes {
			e.Error = "confined rescue contains an unsupported file"
			return e
		}
		e.Bytes += st.Size
		files[name] = st.Size
	}
	manifest, _, err := readConfinedManifest(s.SharedDir, e.Session, e.Name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		e.Finished, e.Error = true, "confined rescue manifest is invalid or unreadable"
	default:
		manifest.Repos = slices.DeleteFunc(manifest.Repos, func(rr protocol.ManifestRepo) bool {
			name := filepath.Base(rr.Bundle.File)
			if size, ok := files[name]; ok && size == rr.Bundle.Size {
				return false
			}
			if manifest.Complete {
				e.Error = "confined rescue is missing a bundle or its size changed"
			} else {
				manifest.Refused = append(manifest.Refused, rr.Path+": saved bundle is missing or its size changed")
			}
			return true
		})
		e.Finished, e.Manifest = true, &manifest
	}
	return e
}

func holdConfinedRescue(s Settings, session, stamp string) (protocol.HoldResult, error) {
	e := protocol.RescueEntry{ID: protocol.RescueID(session, stamp), Session: session, Name: stamp, Dir: protocol.RescueDir(session, stamp), Confined: true}
	d, err := openBeneath(s.SharedDir, filepath.Join(s.SharedDir, e.Dir), historyDirFlags)
	if errors.Is(err, fs.ErrNotExist) {
		return protocol.HoldResult{}, nil
	}
	if err != nil {
		return protocol.HoldResult{}, err
	}
	defer func() { _ = d.Close() }()
	e = inspectConfinedRescue(s, d, e)
	if !e.Finished || e.Error != "" || e.Manifest == nil {
		return protocol.HoldResult{}, errors.New("confined rescue manifest is missing or unreadable")
	}
	return protocol.HoldResult{Found: true, Rescue: &e}, nil
}

// writeConfinedRescueFile pins the directory for the temporary file, link and
// sync. Linking the finished file refuses any existing destination atomically.
var writeConfinedRescueFile = func(shared, dst string, src io.Reader, limit int64) (string, int64, error) {
	d, err := openBeneath(shared, filepath.Dir(dst), historyDirFlags)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = d.Close() }()
	target := filepath.Join(fmt.Sprintf("/proc/self/fd/%d", d.Fd()), filepath.Base(dst))
	sum, n, err := writeDurableWithRename(target, io.LimitReader(src, limit+1), func(tmp, dst string) error {
		if err := os.Link(tmp, dst); err != nil {
			return err
		}
		return os.Remove(tmp)
	})
	if err == nil && n > limit {
		err = errTooLarge
	}
	return sum, n, err
}
