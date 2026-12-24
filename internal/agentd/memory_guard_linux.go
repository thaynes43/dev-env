//go:build linux

package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const memoryGuardOffMarker = "dev-env-memory-guard.disabled"

const (
	memoryGuardClaudePath = "/usr/local/bin/claude"
	memoryGuardCodexPath  = "/usr/local/bin/codex"
)

// Only this gate can start a worker. When disabled it does not call prepare,
// which owns all guard-specific filesystem access and provider pinning.
func startMemoryGuardWorker(setting string, prepare func() func(context.Context)) func() {
	if setting != "1" {
		return func() {}
	}
	run := prepare()
	if run == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer func() { _ = recover() }() // Guard failure leaves the provider alone.
		run(ctx)
	}()
	return cancel
}

func startAgentMemoryGuard(l Launch, stateDir string, child *os.Process, receiptWritten bool, pane io.Writer) func() {
	return startMemoryGuardWorker(os.Getenv("DEV_ENV_MEMORY_GUARD"), func() func(context.Context) {
		if !receiptWritten || child == nil || l.BootID == "" {
			return nil
		}
		// Called before cmd.Wait can reap the exact child handle from Start.
		// All subsequent proc access happens off the launcher path.
		rootFD, err := unix.PidfdOpen(child.Pid, 0)
		if err != nil {
			return nil
		}
		return func(ctx context.Context) {
			defer memoryGuardClose(rootFD)
			images, err := memoryGuardImageExecutables(memoryGuardClaudePath, memoryGuardCodexPath)
			if err == nil {
				runAgentMemoryGuard(ctx, l, stateDir, os.Getenv("XDG_RUNTIME_DIR"), child.Pid, rootFD, pane, realCodexRemoteProcesses().initExe, images)
			}
		}
	})
}

func memoryGuardRuntimeOK(fd int, uid uint32) bool {
	var st unix.Stat_t
	var fs unix.Statfs_t
	return unix.Fstat(fd, &st) == nil && st.Uid == uid && st.Mode == unix.S_IFDIR|0o700 &&
		unix.Fstatfs(fd, &fs) == nil && fs.Type == unix.TMPFS_MAGIC && fs.Flags&unix.ST_RDONLY == 0 &&
		unix.Faccessat(fd, ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS) == nil
}

func memoryGuardMarkerAbsent(runtimeDir string, fd int, uid uint32) bool {
	// If the visible path was replaced, a user adding the marker there
	// would no longer reach this anchored directory. Disarm in that case.
	v, err := memoryGuardOpenAbsoluteDir(runtimeDir)
	if err != nil {
		return false
	}
	defer memoryGuardClose(v)
	var pinned, visible unix.Stat_t
	if !memoryGuardRuntimeOK(fd, uid) || unix.Fstat(fd, &pinned) != nil || unix.Fstat(v, &visible) != nil ||
		pinned.Dev != visible.Dev || pinned.Ino != visible.Ino {
		return false
	}
	var marker unix.Stat_t
	return errors.Is(unix.Fstatat(fd, memoryGuardOffMarker, &marker, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT)
}

func memoryGuardBootMatches(stateDir, boot string) bool {
	var rec struct {
		BootID string `json:"bootId"`
	}
	raw, err := boundedHostFile(filepath.Join(stateDir, bootFile), 32<<10, true)
	return boot != "" && err == nil && json.Unmarshal(raw, &rec) == nil && rec.BootID == boot
}

func memoryGuardReceipt(stateDir string, pid int) (agentPid, bool) {
	var rec agentPid
	raw, err := boundedHostFile(filepath.Join(stateDir, pidFile), 1024, true)
	if err != nil || json.Unmarshal(raw, &rec) != nil || rec.Pid != pid || rec.Start == "" {
		return agentPid{}, false
	}
	return rec, true
}

func memoryGuardPidfdWait(fd int, duration time.Duration) (bool, error) {
	return memoryGuardPoll(fd, duration, unix.Ppoll, time.Now)
}

func memoryGuardPoll(fd int, duration time.Duration, poll func([]unix.PollFd, *unix.Timespec, *unix.Sigset_t) (int, error), now func() time.Time) (bool, error) {
	deadline := now().Add(duration)
	timed := duration > 0
	const immediateRetries = 2
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for attempt := 0; ; attempt++ {
		budget := unix.NsecToTimespec(duration.Nanoseconds())
		fds[0].Revents = 0
		_, err := poll(fds, &budget, nil)
		if errors.Is(err, unix.EINTR) {
			if timed {
				duration = deadline.Sub(now())
				if duration <= 0 {
					return false, nil // No exit confirmed. Escalation must re-poll.
				}
			} else if attempt >= immediateRetries {
				return false, errMemoryGuardInput
			}
			continue
		}
		if err != nil || fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return false, errMemoryGuardInput
		}
		return fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0, nil
	}
}

func memoryGuardPidfdAlive(fd int) bool {
	dead, err := memoryGuardPidfdWait(fd, 0)
	return err == nil && !dead
}

func memoryGuardStartupAllowed(ctx context.Context, markerAbsent, isSessionInit func() bool) bool {
	// Refuse a shared or host PID namespace before reading its proc mount.
	return ctx.Err() == nil && markerAbsent() && isSessionInit()
}

func runAgentMemoryGuard(ctx context.Context, l Launch, stateDir, runtimeDir string, pid, rootFD int, pane io.Writer, isSessionInit func() bool, images memoryGuardExecutables) {
	uid := uint32(os.Geteuid())
	runtimeFD, err := memoryGuardOpenAbsoluteDir(runtimeDir)
	if err != nil {
		return
	}
	defer memoryGuardClose(runtimeFD)
	markerAbsent := func() bool { return memoryGuardMarkerAbsent(runtimeDir, runtimeFD, uid) }
	if !memoryGuardStartupAllowed(ctx, markerAbsent, isSessionInit) {
		return
	}
	procFD, err := memoryGuardOpenAbsoluteDir("/proc")
	if err != nil {
		return
	}
	defer memoryGuardClose(procFD)
	var fs unix.Statfs_t
	if unix.Fstatfs(procFD, &fs) != nil || fs.Type != unix.PROC_SUPER_MAGIC {
		return
	}
	var selfLink [32]byte
	n, err := unix.Readlinkat(procFD, "self", selfLink[:])
	if err != nil || string(selfLink[:n]) != strconv.Itoa(os.Getpid()) {
		return // pidfd_open and the proc mount must name the same PID namespace.
	}
	p := &memoryGuardProcFS{root: procFD, uid: uint64(uid), images: images}
	self, err := p.open(os.Getpid())
	if err != nil {
		return
	}
	defer memoryGuardClose(self)
	own, err := p.read(self, "cgroup")
	if err != nil {
		return
	}
	own = append([]byte(nil), own...)
	mountinfo, err := boundedHostFile("/proc/self/mountinfo", 128<<10, false)
	if err != nil {
		return
	}
	membership, mount, path, err := resolveMemoryGuardCgroup(own, mountinfo)
	if err != nil {
		return
	}
	p.cgroup = membership
	cgroup, err := openMemoryGuardCgroup(mount, path)
	if err != nil {
		return
	}
	defer cgroup.close()
	initDir, err := p.open(1)
	if err != nil {
		return
	}
	defer memoryGuardClose(initDir)
	if !cgroup.canArm(os.Getpid(), p.ownCgroup(initDir)) {
		return
	}
	bootMatches := func() bool { return memoryGuardBootMatches(stateDir, l.BootID) }
	receipt, ok := memoryGuardReceipt(stateDir, pid)
	if !ok || !bootMatches() {
		return
	}
	rootDir, err := p.open(pid)
	if err != nil {
		return
	}
	defer memoryGuardClose(rootDir)
	root := memoryGuardProcess{
		codexRemoteProcess: codexRemoteProcess{pid: pid, start: receipt.Start},
		ref:                rootDir,
	}
	if !p.validRoot(root, l.Provider) || !memoryGuardPidfdAlive(rootFD) {
		return
	}
	notify, finish := memoryGuardNoticeWorker(l.LogPath, pane, l.TUI)
	defer finish()
	guard := memoryGuard{
		root:     pid,
		now:      time.Now,
		alive:    func() bool { return memoryGuardPidfdAlive(rootFD) },
		enabled:  markerAbsent,
		sameBoot: bootMatches,
		pressure: cgroup.pressure,
		scope: func(limit uint64) bool {
			return p.ownCgroup(self) && p.ownCgroup(initDir) && cgroup.usableLimit(limit)
		},
		scan: p.scan,
		lineage: func(ctx context.Context, target memoryGuardProcess, deadline time.Time) bool {
			return p.lineage(ctx, root, l.Provider, target, deadline, time.Now)
		},
		pss:  p.anonymousPSS,
		name: p.displayName,
		pin: func(pid int) (int, error) {
			return unix.PidfdOpen(pid, 0)
		},
		close:  memoryGuardClose,
		wait:   memoryGuardPidfdWait,
		send:   func(fd int, sig unix.Signal) error { return unix.PidfdSendSignal(fd, sig, nil, 0) },
		notify: notify,
	}
	guard.run(ctx)
}

// The I/O boundary lets the safety checks and both signal paths run against a
// fake clock, process inventory and cgroup without signaling a real process.
type memoryGuard struct {
	root     int
	now      func() time.Time
	alive    func() bool
	enabled  func() bool
	sameBoot func() bool
	pressure func() memoryGuardPressure
	scope    func(uint64) bool
	scan     func(context.Context, time.Time, uint64, map[int]memoryGuardProcess, map[int]memoryGuardProcess, func() time.Time) bool
	lineage  func(context.Context, memoryGuardProcess, time.Time) bool
	pss      func(int) (uint64, error)
	name     func(int) string
	pin      func(int) (int, error)
	close    func(int)
	wait     func(int, time.Duration) (bool, error)
	send     func(int, unix.Signal) error
	notify   func(string)

	episode memoryGuardEpisode
	off     bool
}

func (g *memoryGuard) release(drop, keep map[int]memoryGuardProcess) {
	for pid, p := range drop {
		other, kept := keep[pid]
		if p.ref >= 0 && (!kept || p.ref != other.ref) {
			g.close(p.ref)
		}
	}
	clear(drop)
}

func (g *memoryGuard) run(ctx context.Context) {
	prev := memoryGuardReading{processes: make(map[int]memoryGuardProcess, memoryGuardLeaders)}
	next := make(map[int]memoryGuardProcess, memoryGuardLeaders)
	defer func() {
		g.release(next, prev.processes)
		g.release(prev.processes, nil)
	}()
	nextTick := g.now().Add(memoryGuardInterval)
	timer := time.NewTimer(memoryGuardInterval)
	defer timer.Stop()
	for !g.off {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil || !g.alive() {
				return
			}
			cur := g.tick(ctx, prev, next)
			g.release(prev.processes, cur.processes)
			next, prev = prev.processes, cur
			nextTick = nextTick.Add(memoryGuardInterval)
			now := g.now()
			if !nextTick.After(now) {
				nextTick = now.Add(memoryGuardInterval)
			}
			timer.Reset(nextTick.Sub(now))
		}
	}
}

func (g *memoryGuard) tick(ctx context.Context, prev memoryGuardReading, next map[int]memoryGuardProcess) memoryGuardReading {
	at := g.now()
	deadline := at.Add(memoryGuardScanTime)
	p := g.pressure()
	g.episode.observe(p, at)
	cur := memoryGuardReading{at: at, memoryGuardPressure: p, processes: next}
	if g.episode.spent || !p.at(60) {
		return cur
	}
	// Keep a reference across the pair only with the same live limit.
	prior := prev.processes
	if prev.limit != cur.limit || at.Sub(prev.at) > memoryGuardPairAge {
		prior = nil
	}
	if !g.scan(ctx, deadline, p.limit, prior, next, g.now) || !g.now().Before(deadline) {
		g.release(next, prior)
		return cur
	}
	if target, ok := chooseMemoryGuardProcess(prev, cur, g.root); ok {
		g.intervene(ctx, p, target, deadline)
	}
	return cur
}

func (g *memoryGuard) interventionAllowed(ctx context.Context, target memoryGuardProcess, fd int, limit uint64, deadline time.Time) bool {
	if ctx.Err() != nil || !g.now().Before(deadline) {
		return false
	}
	if !g.alive() || !g.sameBoot() || !g.scope(limit) {
		return false
	}
	p := g.pressure()
	if p.limit != limit || !p.atLeastAction() {
		return false
	}
	if dead, err := g.wait(fd, 0); err != nil || dead {
		return false
	}
	if !g.lineage(ctx, target, deadline) {
		return false
	}
	if !g.enabled() {
		g.off = true
		return false
	}
	return ctx.Err() == nil && g.now().Before(deadline)
}

func (g *memoryGuard) intervene(ctx context.Context, p memoryGuardPressure, target memoryGuardProcess, deadline time.Time) {
	if ctx.Err() != nil || !g.now().Before(deadline) || !g.lineage(ctx, target, deadline) {
		return
	}
	// The smaps walk scales with resident memory. Give it and the final
	// pre-signal proof their own budget after the cheap scan and walk.
	now := g.now()
	if ctx.Err() != nil || !now.Before(deadline) {
		return
	}
	deadline = now.Add(memoryGuardConfirmTime)
	pss, err := g.pss(target.ref)
	if err != nil || !memoryGuardConfirmsAnon(p, target.anon, pss) || ctx.Err() != nil || !g.now().Before(deadline) {
		return
	}
	fd, err := g.pin(target.pid)
	if err != nil {
		return
	}
	defer g.close(fd)
	name := g.name(target.ref)
	// After pidfd_open, prove the retained proc reference still resolves.
	// If a new process took the numeric PID, the old reference cannot pass.
	if !g.interventionAllowed(ctx, target, fd, p.limit, deadline) || g.send(fd, unix.SIGTERM) != nil {
		return
	}
	g.episode = memoryGuardEpisode{spent: true}
	stopped, err := g.wait(fd, memoryGuardTermWait)
	if err == nil && !stopped {
		deadline = g.now().Add(memoryGuardScanTime)
		if g.interventionAllowed(ctx, target, fd, p.limit, deadline) && g.send(fd, unix.SIGKILL) == nil {
			stopped, err = g.wait(fd, memoryGuardKillWait)
		}
	}
	outcome := "stop unconfirmed for"
	if stopped && err == nil {
		outcome = "stopped"
	}
	g.notify(fmt.Sprintf("[agentd] Memory guard %s %s (%d MiB anonymous resident)\n", outcome, name, pss/memoryGuardMiB))
}

func memoryGuardNoticeWorker(logPath string, pane io.Writer, tui bool) (func(string), func()) {
	ch := make(chan string, 1)
	go func() {
		defer func() { _ = recover() }()
		for line := range ch {
			if !tui {
				writeMemoryGuardPane(pane, line)
			}
			writeMemoryGuardLog(logPath, line)
		}
	}()
	return func(line string) {
		select {
		case ch <- line:
		default:
		}
	}, func() { close(ch) }
}

func writeMemoryGuardPane(pane io.Writer, line string) {
	f, ok := pane.(*os.File)
	if !ok {
		return // An arbitrary writer has no nonblocking write contract.
	}
	control, err := f.SyscallConn()
	if err != nil {
		return
	}
	// Reopen with its own file description so O_NONBLOCK never changes the
	// regular task output descriptor. One write, no retries on a full pane.
	fd := -1
	_ = control.Control(func(original uintptr) {
		var st unix.Stat_t
		if unix.Fstat(int(original), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO && st.Mode&unix.S_IFMT != unix.S_IFCHR {
			return
		}
		fd, _ = unix.Open("/proc/self/fd/"+strconv.FormatUint(uint64(original), 10), unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	})
	if fd >= 0 {
		defer memoryGuardClose(fd)
		_, _ = unix.Write(fd, []byte(line))
	}
}

func writeMemoryGuardLog(path, line string) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err == nil {
		defer memoryGuardClose(fd)
		var st unix.Stat_t
		if unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
			_, _ = unix.Write(fd, []byte(line))
		}
	}
}
