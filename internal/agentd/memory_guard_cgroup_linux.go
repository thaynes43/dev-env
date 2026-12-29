//go:build linux

package agentd

import (
	"bytes"
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type memoryGuardMount struct {
	point, root string
}

// Like testenv.selfMeasureCgroup, resolve membership relative to the mount
// root. Refuse ambiguous mounts or paths whose ancestors cannot be mapped.
func resolveMemoryGuardCgroup(membership, mounts []byte) (string, memoryGuardMount, string, error) {
	group, ok := strings.CutPrefix(strings.TrimSuffix(string(membership), "\n"), "0::")
	if !ok || !memoryGuardCleanPath(group) {
		return "", memoryGuardMount{}, "", errMemoryGuardInput
	}
	var mount memoryGuardMount
	for line := range bytes.SplitSeq(mounts, []byte{'\n'}) {
		before, after, ok := bytes.Cut(line, []byte(" - "))
		if !ok || !bytes.HasPrefix(after, []byte("cgroup2 ")) {
			continue
		}
		fields := bytes.Fields(before)
		if len(fields) < 6 || mount.point != "" {
			return "", memoryGuardMount{}, "", errMemoryGuardInput
		}
		mount = memoryGuardMount{point: string(fields[4]), root: string(fields[3])}
	}
	if !memoryGuardCleanPath(mount.point) || !memoryGuardCleanPath(mount.root) {
		return "", memoryGuardMount{}, "", errMemoryGuardInput
	}
	rel, err := filepath.Rel(mount.root, group)
	if err != nil || !filepath.IsLocal(rel) {
		return "", memoryGuardMount{}, "", errMemoryGuardInput
	}
	return group, mount, filepath.Join(mount.point, rel), nil
}

func memoryGuardCleanPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\\\n\r\t\x00")
}

func memoryGuardOpenAbsoluteDir(path string) (int, error) {
	if !memoryGuardCleanPath(path) {
		return -1, errMemoryGuardInput
	}
	return unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_DIRECTORY,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
}

type memoryGuardCgroup struct {
	dir       int
	ancestors []int // Owned descriptors for visible ancestors on the same mount.
	rootMem   bool  // The last descriptor may be the actual hierarchy root.
	scratch   [memoryGuardProcRead]byte
}

func openMemoryGuardCgroup(mount memoryGuardMount, path string) (*memoryGuardCgroup, error) {
	group := &memoryGuardCgroup{dir: -1, rootMem: mount.root == "/"}
	for p := path; ; p = filepath.Dir(p) {
		fd, err := memoryGuardOpenAbsoluteDir(p)
		if err != nil {
			group.close()
			return nil, err
		}
		if group.dir < 0 {
			group.dir = fd
		} else {
			group.ancestors = append(group.ancestors, fd)
		}
		var st unix.Statfs_t
		if unix.Fstatfs(fd, &st) != nil || st.Type != unix.CGROUP2_SUPER_MAGIC || len(group.ancestors) > 64 {
			group.close()
			return nil, errMemoryGuardInput
		}
		if p == mount.point {
			return group, nil
		}
	}
}

func (g *memoryGuardCgroup) close() {
	if g.dir >= 0 {
		_ = unix.Close(g.dir)
	}
	for _, fd := range g.ancestors {
		_ = unix.Close(fd)
	}
}

func (g *memoryGuardCgroup) read(dir int, name string) ([]byte, error) {
	return memoryGuardRead(dir, name, g.scratch[:])
}

func (g *memoryGuardCgroup) directMembers(self int) bool {
	raw, err := g.read(g.dir, "cgroup.procs")
	if err != nil {
		return false
	}
	haveInit, haveSelf := false, false
	for line := range bytes.FieldsSeq(raw) {
		haveInit = haveInit || string(line) == "1"
		haveSelf = haveSelf || string(line) == strconv.Itoa(self)
	}
	return haveInit && haveSelf
}

func (g *memoryGuardCgroup) armFailure(self int, initInCgroup bool) string {
	if !initInCgroup || !g.directMembers(self) {
		return "cgroup"
	}
	if !g.usableLimit(g.pressure().limit) {
		return "limit"
	}
	return ""
}

// max is mapped to zero only for an ancestor. The sampled cgroup always
// needs a positive finite limit.
func (g *memoryGuardCgroup) limit(dir int) (uint64, error) {
	raw, err := g.read(dir, "memory.max")
	if err != nil {
		return 0, err
	}
	if string(bytes.TrimSpace(raw)) == "max" {
		return 0, nil
	}
	n, err := strconv.ParseUint(string(bytes.TrimSpace(raw)), 10, 63)
	if err != nil || n == 0 {
		return 0, errMemoryGuardInput
	}
	return n, nil
}

func (g *memoryGuardCgroup) usableLimit(limit uint64) bool {
	for i, fd := range g.ancestors {
		n, err := g.limit(fd)
		if errors.Is(err, fs.ErrNotExist) && i == len(g.ancestors)-1 && g.rootMem {
			continue // The hierarchy root has no memory.max.
		}
		if err != nil || n != 0 && n < limit {
			return false
		}
	}
	return limit != 0
}

func (g *memoryGuardCgroup) pressure() memoryGuardPressure {
	limit, err := g.limit(g.dir)
	if err != nil || limit == 0 {
		return memoryGuardPressure{}
	}
	raw, err := g.read(g.dir, "memory.current")
	if err != nil {
		return memoryGuardPressure{}
	}
	current, err := strconv.ParseUint(string(bytes.TrimSpace(raw)), 10, 63)
	if err != nil {
		return memoryGuardPressure{}
	}
	raw, err = g.read(g.dir, "memory.stat")
	if err != nil {
		return memoryGuardPressure{}
	}
	var inactive uint64
	found := false
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if value, ok := bytes.CutPrefix(line, []byte("inactive_file ")); ok {
			inactive, err = strconv.ParseUint(string(value), 10, 63)
			if err != nil || found {
				return memoryGuardPressure{}
			}
			found = true
		}
	}
	if !found {
		return memoryGuardPressure{}
	}
	return memoryGuardPressure{limit: limit, working: current - min(current, inactive)}
}
