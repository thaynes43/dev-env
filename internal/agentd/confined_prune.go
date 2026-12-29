package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	confinedPruneState = ".duet-rescue-prune"
	// One bounded page from each parent, then at most this many entries
	// from each eligible session on the second pass.
	confinedPageBytes  = 2048
	confinedPageReads  = 2
	confinedTreeWork   = 256
	maxPruneCandidates = 160
)

// PruneConfined uses shelf-owned records on the ordinary volume. The confined
// pods cannot edit the records, and a full confined claim cannot prevent a new
// record from being written. Ordinary prune runs in a separate exec.
func PruneConfined(ctx context.Context, s Settings, req protocol.ConfinedPruneRequest, now time.Time) (protocol.ConfinedPruneReport, error) {
	rep := protocol.ConfinedPruneReport{PruneReport: protocol.PruneReport{
		OlderThan: req.OlderThan, DryRun: req.DryRun, Removed: []protocol.PrunedPath{},
	}}
	retention, err := time.ParseDuration(req.OlderThan)
	if err != nil || retention < protocol.MinPruneAge || len(req.Candidates) > maxPruneCandidates {
		return rep, errors.New("invalid confined prune retention or candidate count")
	}
	if s.ConfinedRescueDir == "" {
		return rep, nil
	}
	mount, err := confinedShelfRoot(s)
	if err != nil {
		return rep, err
	}
	if err := sharedIsMounted(s.SharedDir, s.Home); err != nil {
		return rep, err
	}

	state := filepath.Join(s.SharedDir, confinedPruneState)
	if !req.DryRun {
		unlock, err := lockConfinedPrune(state)
		if err != nil {
			return rep, err
		}
		defer unlock()
	}
	root, err := openConfinedPruneRoot(mount)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return rep, err
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	keep := make(map[string]bool, len(req.Keep))
	for _, session := range req.Keep {
		keep[session] = true
	}
	p := confinedPrune{ctx: ctx, state: state, root: root, now: now, retention: retention, keep: keep, report: &rep}
	if req.Candidates == nil {
		err := p.observe()
		return rep, err
	}
	for _, c := range req.Candidates {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if err := p.remove(c); err != nil {
			rep.Errors = append(rep.Errors, c.Session+": "+err.Error())
		}
	}
	return rep, nil
}

func openConfinedPruneRoot(mount string) (*os.File, error) {
	claim, err := os.OpenFile(mount, historyDirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = claim.Close() }()
	fd, err := openPruneDir(int(claim.Fd()), protocol.RescueRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	readFD, err := unix.Openat(fd, ".", historyDirFlags, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(readFD), protocol.RescueRoot), nil
}

type confinedPrune struct {
	ctx       context.Context
	state     string
	root      *os.File
	now       time.Time
	retention time.Duration
	keep      map[string]bool
	report    *protocol.ConfinedPruneReport
}

func lockConfinedPrune(state string) (func(), error) {
	if err := os.Mkdir(state, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	dir, err := os.OpenFile(state, historyDirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), "lock", unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_CREAT|unix.O_RDWR|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return func() { _ = unix.Close(fd) }, nil
}

func (p confinedPrune) observe() error {
	// First find new absences. Then visit the existing records, including
	// those whose directories disappeared. A cursor on each trusted parent
	// keeps large shelves from starving entries beyond the first page.
	roots, rootsErr := p.page(p.root, "scan-root")
	records, recordsErr := p.recordPage()
	seen := map[string]bool{}
	for _, name := range append(roots, records...) {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		if seen[name] || !protocol.IsConfinedSessionName(name) {
			continue
		}
		seen[name] = true
		if err := p.observeSession(name); err != nil {
			p.report.Errors = append(p.report.Errors, name+": "+err.Error())
		}
	}
	return errors.Join(rootsErr, recordsErr)
}

func (p confinedPrune) recordPage() ([]string, error) {
	dir, err := os.OpenFile(p.state, historyDirFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return p.page(dir, "scan-records")
}

func (p confinedPrune) page(dir *os.File, cursor string) ([]string, error) {
	if dir == nil {
		return nil, nil
	}
	file := filepath.Join(p.state, cursor)
	// Dry runs start at the same saved cursor and leave it intact.
	token, err := readRegular(file, 32)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var offset int64
	if len(token) != 0 {
		offset, err = strconv.ParseInt(string(token), 10, 64)
		if err != nil {
			return nil, err
		}
	}
	fd := int(dir.Fd())
	if _, err := unix.Seek(fd, offset, io.SeekStart); err != nil {
		return nil, err
	}
	names, next, err := readConfinedPrunePage(fd)
	if p.report.DryRun || err != nil || next == offset {
		return names, err
	}
	_, _, err = writeDurable(file, bytes.NewBufferString(strconv.FormatInt(next, 10)))
	return names, err
}

func readConfinedPrunePage(fd int) ([]string, int64, error) {
	var names []string
	data := make([]byte, confinedPageBytes)
	for range confinedPageReads {
		n, err := unix.ReadDirent(fd, data)
		if err != nil {
			return names, 0, err
		}
		if n == 0 {
			// Begin the next sweep from the start. Reaching EOF in the
			// same pass matters when a small directory gains new entries.
			return names, 0, nil
		}
		_, _, names = unix.ParseDirent(data[:n], -1, names)
	}
	next, err := unix.Seek(fd, 0, io.SeekCurrent)
	return names, next, err
}

func (p confinedPrune) stat(name string) (unix.Stat_t, error) {
	var st unix.Stat_t
	if p.root == nil {
		return st, fs.ErrNotExist
	}
	err := unix.Fstatat(int(p.root.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err
}

func (p confinedPrune) record(name string) (protocol.ConfinedPruneCandidate, error) {
	var c protocol.ConfinedPruneCandidate
	raw, err := readRegular(filepath.Join(p.state, name), 512)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, err
	}
	if c.Session != name || c.GoneAt.IsZero() {
		return c, errors.New("invalid shelf absence record")
	}
	return c, nil
}

func (p confinedPrune) forget(name string) error {
	if p.report.DryRun {
		return nil
	}
	err := os.Remove(filepath.Join(p.state, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (p confinedPrune) observeSession(name string) error {
	if p.keep[name] {
		return p.forget(name)
	}
	st, err := p.stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return p.forget(name)
	}
	if err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("the reserved path is not a directory")
	}
	c, err := p.record(name)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && c.Inode != st.Ino) {
		if p.report.DryRun {
			return nil
		}
		c = protocol.ConfinedPruneCandidate{Session: name, GoneAt: p.now.UTC(), Inode: st.Ino}
		data, err := json.Marshal(c)
		if err != nil {
			return err
		}
		_, _, err = writeDurable(filepath.Join(p.state, name), bytes.NewReader(data))
		return err
	}
	if err != nil {
		return err
	}
	if p.now.Sub(c.GoneAt) >= p.retention {
		p.report.Candidates = append(p.report.Candidates, c)
	}
	return nil
}

func (p confinedPrune) remove(c protocol.ConfinedPruneCandidate) error {
	if !protocol.IsConfinedSessionName(c.Session) {
		return errors.New("invalid confined prune candidate name")
	}
	if p.keep[c.Session] {
		return p.forget(c.Session)
	}
	st, err := p.stat(c.Session)
	if errors.Is(err, fs.ErrNotExist) {
		return p.forget(c.Session)
	}
	if err != nil {
		return err
	}
	record, err := p.record(c.Session)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	age := p.now.Sub(record.GoneAt)
	if record != c || st.Ino != record.Inode || st.Mode&unix.S_IFMT != unix.S_IFDIR || age < p.retention {
		return nil
	}
	if !p.report.DryRun {
		done, err := removeConfinedTree(p.ctx, int(p.root.Fd()), c.Session, st, confinedTreeWork)
		if err != nil || !done {
			return err
		}
		if err := p.forget(c.Session); err != nil {
			return err
		}
	}
	p.report.Removed = append(p.report.Removed, protocol.PrunedPath{
		Path: path.Join(protocol.RescueRoot, c.Session), Session: c.Session, Age: age.Round(time.Minute).String(),
	})
	return nil
}
