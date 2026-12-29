//go:build linux

package agentd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

var errMemoryGuardInput = errors.New("memory guard input is unproven")

const memoryGuardProcRead = 16 << 10

func memoryGuardOpenDir(at int, name string) (int, error) {
	return unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func memoryGuardClose(fd int) { _ = unix.Close(fd) }

// read uses caller-owned scratch. Reading to EOF (within the bound) avoids
// treating a truncated procfs field or partial cgroup read as a valid sample.
func memoryGuardRead(at int, name string, scratch []byte) ([]byte, error) {
	fd, err := unix.Openat(at, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer memoryGuardClose(fd)
	used := 0
	for used < len(scratch) {
		n, err := unix.Read(fd, scratch[used:])
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return scratch[:used], nil
		}
		used += n
	}
	return nil, errMemoryGuardInput
}

type memoryGuardProcFS struct {
	root    int
	cgroup  string
	uid     uint64
	images  memoryGuardExecutables
	scratch [memoryGuardProcRead]byte
}

type memoryGuardFileID struct {
	dev, ino uint64
}

type memoryGuardExecutables struct {
	claude, codex memoryGuardFileID
}

func memoryGuardExecutable(at int, path string) (memoryGuardFileID, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(at, path, &st, 0); err != nil {
		return memoryGuardFileID{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return memoryGuardFileID{}, errMemoryGuardInput
	}
	return memoryGuardFileID{dev: uint64(st.Dev), ino: st.Ino}, nil //nolint:unconvert // Dev is uint32 on Linux MIPS.
}

func memoryGuardImageExecutables(claudePath, codexPath string) (memoryGuardExecutables, error) {
	claude, err := memoryGuardExecutable(unix.AT_FDCWD, claudePath)
	if err != nil {
		return memoryGuardExecutables{}, err
	}
	codex, err := memoryGuardExecutable(unix.AT_FDCWD, codexPath)
	return memoryGuardExecutables{claude, codex}, err
}

func (p *memoryGuardProcFS) providerExecutableFailure(dir int, provider string) string {
	var want memoryGuardFileID
	switch provider {
	case "", protocol.AgentClaude: // Legacy Claude launches omit Provider.
		want = p.images.claude
	case protocol.AgentCodex:
		want = p.images.codex
	default:
		return "provider"
	}
	got, err := memoryGuardExecutable(dir, "exe")
	if err != nil || got != want {
		return "executable"
	}
	return ""
}

func (p *memoryGuardProcFS) protectedExecutable(dir int) bool {
	id, err := memoryGuardExecutable(dir, "exe")
	return err != nil || id == p.images.claude || id == p.images.codex
}

func memoryGuardProtectedExecutableName(dir int) bool {
	var raw [unix.PathMax]byte
	n, err := unix.Readlinkat(dir, "exe", raw[:])
	if err != nil || n >= len(raw) {
		return true
	}
	// Procfs adds this suffix when a process still runs an unlinked binary.
	name := bytes.TrimSuffix(raw[:n], []byte(" (deleted)"))
	switch filepath.Base(string(name)) {
	case "claude", "claude.exe", "codex", "codex-exec-server":
		return true
	default:
		return false
	}
}

func (p *memoryGuardProcFS) open(pid int) (int, error) {
	return memoryGuardOpenDir(p.root, strconv.Itoa(pid))
}

func (p *memoryGuardProcFS) read(dir int, name string) ([]byte, error) {
	return memoryGuardRead(dir, name, p.scratch[:])
}

func (p *memoryGuardProcFS) identity(dir, pid int) (codexRemoteProcess, error) {
	raw, err := p.read(dir, "stat")
	if err != nil {
		return codexRemoteProcess{}, err
	}
	proc, err := parseCodexRemoteProcess(raw)
	if err != nil || proc.pid != pid || remoteProcessGone(proc) {
		return codexRemoteProcess{}, errMemoryGuardInput
	}
	return proc, nil
}

func memoryGuardKiB(line []byte) (uint64, error) {
	value, unit, ok := bytes.Cut(bytes.TrimSpace(line), []byte{' '})
	n, err := strconv.ParseUint(string(value), 10, 54)
	if !ok || err != nil || string(bytes.TrimSpace(unit)) != "kB" {
		return 0, errMemoryGuardInput
	}
	return n << 10, nil
}

func memoryGuardStatus(raw []byte, uid uint64) (uint64, bool, error) {
	anon, haveAnon, haveUID, sameUID := uint64(0), false, false, false
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		switch {
		case bytes.HasPrefix(line, []byte("Uid:")):
			if haveUID {
				return 0, false, errMemoryGuardInput
			}
			haveUID, sameUID = true, true
			count := 0
			for field := range bytes.FieldsSeq(line[len("Uid:"):]) {
				n, err := strconv.ParseUint(string(field), 10, 32)
				if err != nil {
					return 0, false, errMemoryGuardInput
				}
				sameUID = sameUID && n == uid
				count++
			}
			if count != 4 {
				return 0, false, errMemoryGuardInput
			}
		case bytes.HasPrefix(line, []byte("RssAnon:")):
			var err error
			anon, err = memoryGuardKiB(line[len("RssAnon:"):])
			if haveAnon || err != nil {
				return 0, false, errMemoryGuardInput
			}
			haveAnon = true
		}
	}
	if !haveUID || !haveAnon && sameUID {
		return 0, false, errMemoryGuardInput
	}
	return anon, sameUID, nil
}

func (p *memoryGuardProcFS) ownCgroup(dir int) bool {
	raw, err := p.read(dir, "cgroup")
	return err == nil && string(raw) == "0::"+p.cgroup+"\n"
}

func (p *memoryGuardProcFS) sample(dir int, stat codexRemoteProcess, now func() time.Time) (memoryGuardProcess, error) {
	raw, err := p.read(dir, "status")
	if err != nil {
		return memoryGuardProcess{}, err
	}
	at := now()
	anon, uid, err := memoryGuardStatus(raw, p.uid)
	if err != nil {
		return memoryGuardProcess{}, err
	}
	group, err := p.read(dir, "cgroup")
	if err != nil {
		return memoryGuardProcess{}, err
	}
	return memoryGuardProcess{
		codexRemoteProcess: stat,
		anon:               anon,
		sampledAt:          at,
		ref:                dir,
		owned:              uid && string(group) == "0::"+p.cgroup+"\n",
	}, nil
}

// scan reuses retained descriptors from prev in next. A
// process measured twice is read twice through the same proc directory. A
// vanished retained identity invalidates the scan, even with a reused PID.
func (p *memoryGuardProcFS) scan(ctx context.Context, deadline time.Time, limit uint64, prev, next map[int]memoryGuardProcess, now func() time.Time) bool {
	fd, err := memoryGuardOpenDir(p.root, ".")
	if err != nil {
		return false
	}
	dir := os.NewFile(uintptr(fd), "memory guard proc inventory")
	defer func() { _ = dir.Close() }()
	leaders := 0
	for names := 0; names < memoryGuardLeaders+256; {
		if ctx.Err() != nil || !now().Before(deadline) {
			return false
		}
		batch, err := dir.Readdirnames(32)
		for _, name := range batch {
			names++
			pid, err := strconv.Atoi(name)
			if err != nil || pid < 1 {
				continue
			}
			leaders++
			if leaders > memoryGuardLeaders || ctx.Err() != nil || !now().Before(deadline) {
				return false
			}
			if !p.scanProcess(pid, limit, prev, next, now) {
				return false
			}
		}
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			return false
		}
	}
	return false
}

func (p *memoryGuardProcFS) scanProcess(pid int, limit uint64, prev, next map[int]memoryGuardProcess, now func() time.Time) bool {
	old, held := prev[pid]
	held = held && old.ref >= 0
	fd := old.ref
	if !held {
		var err error
		fd, err = p.open(pid)
		if err != nil {
			return memoryGuardVanished(err)
		}
	}
	retained := false
	defer func() {
		if !held && !retained {
			_ = unix.Close(fd)
		}
	}()
	// A zombie is ineligible. Read its identity separately so an ordinary
	// zombie with no mm does not permanently suppress otherwise usable scans.
	raw, err := p.read(fd, "stat")
	if err != nil {
		return !held && memoryGuardVanished(err)
	}
	stat, err := parseCodexRemoteProcess(raw)
	if err != nil || stat.pid != pid {
		return false
	}
	if remoteProcessGone(stat) {
		return true
	}
	proc, err := p.sample(fd, stat, now)
	if err != nil {
		return !held && memoryGuardVanished(err)
	}
	if proc.owned && proc.anon >= memoryGuardCeilRatio(limit, 20, 100) {
		retained = true
		if proc.anon >= memoryGuardCeilRatio(limit, 40, 100) {
			proc.protected = p.protectedExecutable(fd)
		}
	} else {
		proc.ref = -1
	}
	next[pid] = proc
	return true
}

func memoryGuardVanished(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH)
}

func (p *memoryGuardProcFS) validate(dir int, want codexRemoteProcess) (codexRemoteProcess, bool) {
	cur, err := p.identity(dir, want.pid)
	if err != nil || !sameCodexRemoteProcess(want, cur) {
		return cur, false
	}
	proc, err := p.sample(dir, cur, time.Now)
	return cur, err == nil && proc.owned
}

func (p *memoryGuardProcFS) rootFailure(root memoryGuardProcess, provider string) string {
	cur, ok := p.validate(root.ref, root.codexRemoteProcess)
	if !ok || cur.parent != os.Getpid() {
		return "root"
	}
	return p.providerExecutableFailure(root.ref, provider)
}

type memoryGuardLineage uint8

const (
	memoryGuardLineageUnproven memoryGuardLineage = iota
	memoryGuardLineageProven
	memoryGuardLineageRootInvalid
)

// Each link is read through a retained directory. After reaching the pinned
// root, recheck the same links root-to-leaf so a disappearing intermediate
// or a changed parent invalidates the walk.
func (p *memoryGuardProcFS) lineage(ctx context.Context, root memoryGuardProcess, provider string, finalist memoryGuardProcess, deadline time.Time, now func() time.Time) memoryGuardLineage {
	if finalist.pid == root.pid || finalist.ref < 0 {
		return memoryGuardLineageUnproven
	}
	var links [memoryGuardLeaders]memoryGuardProcess
	target, ok := p.validate(finalist.ref, finalist.codexRemoteProcess)
	if !ok {
		return memoryGuardLineageUnproven
	}
	links[0] = memoryGuardProcess{codexRemoteProcess: target, ref: finalist.ref}
	count := 1
	defer func() {
		for _, link := range links[1:count] {
			_ = unix.Close(link.ref)
		}
	}()
	parent := target.parent
	for parent != root.pid {
		if parent <= 1 || count >= len(links) || ctx.Err() != nil || !now().Before(deadline) {
			return memoryGuardLineageUnproven
		}
		fd, err := p.open(parent)
		if err != nil {
			return memoryGuardLineageUnproven
		}
		cur, err := p.identity(fd, parent)
		links[count] = memoryGuardProcess{codexRemoteProcess: cur, ref: fd}
		count++
		if err != nil || !p.ownCgroup(fd) || cur.parent == parent {
			return memoryGuardLineageUnproven
		}
		parent = cur.parent
	}
	if p.rootFailure(root, provider) != "" {
		return memoryGuardLineageRootInvalid
	}
	if !now().Before(deadline) {
		return memoryGuardLineageUnproven
	}
	for i := count - 1; i >= 0; i-- {
		link := links[i]
		cur, err := p.identity(link.ref, link.pid)
		if err != nil || !sameCodexRemoteProcess(cur, link.codexRemoteProcess) || cur.parent != link.parent ||
			ctx.Err() != nil || !now().Before(deadline) {
			return memoryGuardLineageUnproven
		}
	}
	// The leaf may have exec'd since selection or during the TERM wait.
	// The basename fence vetoes the chosen finalist without promoting a
	// different process that would not have been selected before.
	if p.protectedExecutable(finalist.ref) || memoryGuardProtectedExecutableName(finalist.ref) {
		return memoryGuardLineageUnproven
	}
	return memoryGuardLineageProven
}

func (p *memoryGuardProcFS) anonymousPSS(dir int) (uint64, error) {
	raw, err := p.read(dir, "smaps_rollup")
	if err != nil {
		return 0, err
	}
	var value uint64
	found := false
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if rest, ok := bytes.CutPrefix(line, []byte("Pss_Anon:")); ok {
			if found {
				return 0, errMemoryGuardInput
			}
			value, err = memoryGuardKiB(rest)
			found = true
		}
	}
	if !found {
		return 0, errMemoryGuardInput
	}
	return value, err
}

func (p *memoryGuardProcFS) displayName(dir int) string {
	var raw [unix.PathMax]byte
	n, err := unix.Readlinkat(dir, "exe", raw[:])
	if err == nil && n < len(raw) {
		switch name := filepath.Base(string(raw[:n])); name {
		case "node", "bun", "deno", "python", "python3", "chrome", "chromium", "go", "java":
			return name
		}
	}
	return "unknown"
}
