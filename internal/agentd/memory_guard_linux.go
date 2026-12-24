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
		rootFD, reason := prepareMemoryGuardRoot(l, child, receiptWritten, unix.PidfdOpen)
		return func(ctx context.Context) {
			if reason != "" {
				writeMemoryGuardLog(l.LogPath, memoryGuardNotArmed(reason))
				return
			}
			defer memoryGuardClose(rootFD)
			images, err := memoryGuardImageExecutables(memoryGuardClaudePath, memoryGuardCodexPath)
			if err != nil {
				writeMemoryGuardLog(l.LogPath, memoryGuardNotArmed("executable"))
				return
			}
			readers := realMemoryGuardArmReaders(realCodexRemoteProcesses().initExe)
			runAgentMemoryGuard(ctx, l, stateDir, os.Getenv("XDG_RUNTIME_DIR"), child.Pid, rootFD, pane, readers, images)
		}
	})
}

func prepareMemoryGuardRoot(l Launch, child *os.Process, receiptWritten bool, pin func(int, int) (int, error)) (int, string) {
	if !receiptWritten || child == nil {
		return -1, "receipt"
	}
	if l.BootID == "" {
		return -1, "boot"
	}
	// Called before cmd.Wait can reap the exact child handle from Start.
	// All subsequent proc access happens off the launcher path.
	rootFD, err := pin(child.Pid, 0)
	if err != nil {
		return -1, "pidfd"
	}
	return rootFD, ""
}

// Only fixed reason words from the arming checks can reach the log.
func memoryGuardNotArmed(reason string) string {
	return "[agentd] Memory guard not armed: " + reason + "\n"
}

const memoryGuardArmed = "[agentd] Memory guard armed\n"

type memoryGuardArmReaders struct {
	uid           uint32
	isSessionInit func() bool
	openProc      func() (int, error)
	statfs        func(int, *unix.Statfs_t) error
	access        func(int, string, uint32, int) error
	readlink      func(int, string, []byte) (int, error)
	mountinfo     func() ([]byte, error)
	openCgroup    func(memoryGuardMount, string) (*memoryGuardCgroup, error)
	pidfdAlive    func(int) bool
}

func realMemoryGuardArmReaders(isSessionInit func() bool) memoryGuardArmReaders {
	return memoryGuardArmReaders{
		uid: uint32(os.Geteuid()), isSessionInit: isSessionInit,
		openProc:   func() (int, error) { return memoryGuardOpenAbsoluteDir("/proc") },
		statfs:     unix.Fstatfs,
		access:     unix.Faccessat,
		readlink:   unix.Readlinkat,
		mountinfo:  func() ([]byte, error) { return boundedHostFile("/proc/self/mountinfo", 128<<10, false) },
		openCgroup: openMemoryGuardCgroup,
		pidfdAlive: memoryGuardPidfdAlive,
	}
}

func (r memoryGuardArmReaders) runtimeOK(fd int) bool {
	var st unix.Stat_t
	var fs unix.Statfs_t
	return unix.Fstat(fd, &st) == nil && st.Uid == r.uid && st.Mode == unix.S_IFDIR|0o700 &&
		r.statfs(fd, &fs) == nil && fs.Type == unix.TMPFS_MAGIC && fs.Flags&unix.ST_RDONLY == 0 &&
		r.access(fd, ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS) == nil
}

func (r memoryGuardArmReaders) markerAbsent(runtimeDir string, fd int) bool {
	// If the visible path was replaced, a user adding the marker there
	// would no longer reach this anchored directory. Disarm in that case.
	v, err := memoryGuardOpenAbsoluteDir(runtimeDir)
	if err != nil {
		return false
	}
	defer memoryGuardClose(v)
	var pinned, visible unix.Stat_t
	if !r.runtimeOK(fd) || unix.Fstat(fd, &pinned) != nil || unix.Fstat(v, &visible) != nil ||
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

func memoryGuardStartupFailure(ctx context.Context, markerAbsent, isSessionInit func() bool) string {
	// Refuse a shared or host PID namespace before reading its proc mount.
	switch {
	case ctx.Err() != nil:
		return "canceled"
	case !markerAbsent():
		return "runtime"
	case !isSessionInit():
		return "namespace"
	default:
		return ""
	}
}

func runAgentMemoryGuard(ctx context.Context, l Launch, stateDir, runtimeDir string, pid, rootFD int, pane io.Writer, readers memoryGuardArmReaders, images memoryGuardExecutables) {
	notify, status, finish := memoryGuardNoticeWorker(l.LogPath, pane, l.TUI)
	defer finish()
	readers.run(ctx, l, stateDir, runtimeDir, pid, rootFD, images, notify, status)
}

func (r memoryGuardArmReaders) run(ctx context.Context, l Launch, stateDir, runtimeDir string, pid, rootFD int, images memoryGuardExecutables, notify, status func(string)) {
	if reason := r.armAndRun(ctx, l, stateDir, runtimeDir, pid, rootFD, images, notify, status); reason != "" {
		status(memoryGuardNotArmed(reason))
	}
}

// Return a fixed failure reason or keep the validated descriptors pinned for
// the duration of the watcher. Readers can be replaced by local test fixtures.
func (r memoryGuardArmReaders) armAndRun(ctx context.Context, l Launch, stateDir, runtimeDir string, pid, rootFD int, images memoryGuardExecutables, notify, status func(string)) string {
	runtimeFD, err := memoryGuardOpenAbsoluteDir(runtimeDir)
	if err != nil {
		return "runtime"
	}
	defer memoryGuardClose(runtimeFD)
	markerAbsent := func() bool { return r.markerAbsent(runtimeDir, runtimeFD) }
	if reason := memoryGuardStartupFailure(ctx, markerAbsent, r.isSessionInit); reason != "" {
		return reason
	}
	procFD, err := r.openProc()
	if err != nil {
		return "procfs"
	}
	defer memoryGuardClose(procFD)
	var fs unix.Statfs_t
	if r.statfs(procFD, &fs) != nil || fs.Type != unix.PROC_SUPER_MAGIC {
		return "procfs"
	}
	var selfLink [32]byte
	n, err := r.readlink(procFD, "self", selfLink[:])
	if err != nil || string(selfLink[:n]) != strconv.Itoa(os.Getpid()) {
		return "namespace" // pidfd_open and proc must name the same namespace.
	}
	p := &memoryGuardProcFS{root: procFD, uid: uint64(r.uid), images: images}
	self, err := p.open(os.Getpid())
	if err != nil {
		return "cgroup"
	}
	defer memoryGuardClose(self)
	own, err := p.read(self, "cgroup")
	if err != nil {
		return "cgroup"
	}
	own = append([]byte(nil), own...)
	mountinfo, err := r.mountinfo()
	if err != nil {
		return "cgroup"
	}
	membership, mount, path, err := resolveMemoryGuardCgroup(own, mountinfo)
	if err != nil {
		return "cgroup"
	}
	p.cgroup = membership
	cgroup, err := r.openCgroup(mount, path)
	if err != nil {
		return "cgroup"
	}
	defer cgroup.close()
	initDir, err := p.open(1)
	if err != nil {
		return "cgroup"
	}
	defer memoryGuardClose(initDir)
	if reason := cgroup.armFailure(os.Getpid(), p.ownCgroup(initDir)); reason != "" {
		return reason
	}
	bootMatches := func() bool { return memoryGuardBootMatches(stateDir, l.BootID) }
	receipt, ok := memoryGuardReceipt(stateDir, pid)
	if !ok {
		return "receipt"
	}
	if !bootMatches() {
		return "boot"
	}
	rootDir, err := p.open(pid)
	if err != nil {
		return "root"
	}
	defer memoryGuardClose(rootDir)
	root := memoryGuardProcess{
		codexRemoteProcess: codexRemoteProcess{pid: pid, start: receipt.Start},
		ref:                rootDir,
	}
	if reason := p.rootFailure(root, l.Provider); reason != "" {
		return reason
	}
	if !r.pidfdAlive(rootFD) {
		return "pidfd"
	}
	if ctx.Err() != nil {
		return "canceled"
	}
	guard := memoryGuard{
		root:     pid,
		now:      time.Now,
		alive:    func() bool { return r.pidfdAlive(rootFD) },
		enabled:  markerAbsent,
		sameBoot: bootMatches,
		pressure: cgroup.pressure,
		scope: func(limit uint64) bool {
			return p.ownCgroup(self) && p.ownCgroup(initDir) && cgroup.usableLimit(limit)
		},
		scan: p.scan,
		lineage: func(ctx context.Context, target memoryGuardProcess, deadline time.Time) memoryGuardLineage {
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
		status: status,
	}
	status(memoryGuardArmed)
	guard.run(ctx)
	return ""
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
	lineage  func(context.Context, memoryGuardProcess, time.Time) memoryGuardLineage
	pss      func(int) (uint64, error)
	name     func(int) string
	pin      func(int) (int, error)
	close    func(int)
	wait     func(int, time.Duration) (bool, error)
	send     func(int, unix.Signal) error
	notify   func(string)
	status   func(string)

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
			if ctx.Err() != nil {
				return
			}
			if !g.alive() {
				g.disarmRoot()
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
	// A complete scan lists all live identities. Forget departed processes
	// so the episode cannot accumulate exclusions as PIDs come and go.
	for pid, overrun := range g.episode.slow {
		if proc, ok := next[pid]; !ok || proc.start != overrun.start {
			delete(g.episode.slow, pid)
		}
	}
	if target, ok := chooseMemoryGuardProcess(prev, cur, g.root, g.episode.slow); ok {
		g.intervene(ctx, p, target, deadline)
	}
	return cur
}

func (g *memoryGuard) disarmRoot() {
	g.off = true
	g.status("[agentd] Memory guard disarmed: root\n")
}

func (g *memoryGuard) checkLineage(ctx context.Context, target memoryGuardProcess, deadline time.Time) bool {
	proof := g.lineage(ctx, target, deadline)
	if proof == memoryGuardLineageRootInvalid {
		g.disarmRoot()
	}
	return proof == memoryGuardLineageProven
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
	if !g.checkLineage(ctx, target, deadline) {
		return false
	}
	if !g.enabled() {
		g.off = true
		g.status("[agentd] Memory guard disarmed: runtime\n")
		return false
	}
	return ctx.Err() == nil && g.now().Before(deadline)
}

func (g *memoryGuard) intervene(ctx context.Context, p memoryGuardPressure, target memoryGuardProcess, deadline time.Time) {
	if ctx.Err() != nil || !g.now().Before(deadline) || !g.checkLineage(ctx, target, deadline) {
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
	if ctx.Err() != nil {
		return
	}
	if !g.now().Before(deadline) {
		if g.episode.slow == nil {
			g.episode.slow = make(map[int]memoryGuardSlowConfirmation)
		}
		overruns := g.episode.slow[target.pid]
		if overruns.start != target.start {
			overruns = memoryGuardSlowConfirmation{start: target.start}
		}
		overruns.count++
		g.episode.slow[target.pid] = overruns
		if overruns.count == memoryGuardConfirmOverruns {
			g.status("[agentd] Memory guard skipped: confirmation-timeout\n")
		}
		return
	}
	if err != nil || !memoryGuardConfirmsAnon(p, target.anon, pss) {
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
	// Catch an exit at the edge of the wait. This poll only affects the notice.
	if err != nil || !stopped {
		stopped, err = g.wait(fd, 0)
	}
	outcome := "stop unconfirmed for"
	if stopped && err == nil {
		outcome = "stopped"
	}
	g.notify(fmt.Sprintf("[agentd] Memory guard %s %s (%d MiB anonymous resident)\n", outcome, name, pss/memoryGuardMiB))
}

func memoryGuardNoticeWorker(logPath string, pane io.Writer, tui bool) (notify, status func(string), finish func()) {
	type event struct {
		line string
		pane bool
	}
	// Leave room for arming, intervention and disarm without waiting on log I/O.
	ch := make(chan event, 3)
	go func() {
		defer func() { _ = recover() }()
		for event := range ch {
			if event.pane && !tui {
				writeMemoryGuardPane(pane, event.line)
			}
			writeMemoryGuardLog(logPath, event.line)
		}
	}()
	enqueue := func(event event) {
		select {
		case ch <- event:
		default:
		}
	}
	return func(line string) { enqueue(event{line: line, pane: true}) },
		func(line string) { enqueue(event{line: line}) },
		func() { close(ch) }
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
