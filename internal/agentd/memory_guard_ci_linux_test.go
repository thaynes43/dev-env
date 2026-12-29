//go:build linux

package agentd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func memoryGuardCIRead(t testing.TB, fd int, name string) string {
	t.Helper()
	raw, err := memoryGuardRead(fd, name, make([]byte, memoryGuardProcRead))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func memoryGuardCINumber(t testing.TB, value string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func memoryGuardCIOOM(t testing.TB, fd int) uint64 {
	t.Helper()
	for line := range strings.SplitSeq(memoryGuardCIRead(t, fd, "memory.events"), "\n") {
		if value, ok := strings.CutPrefix(line, "oom_kill "); ok {
			return memoryGuardCINumber(t, value)
		}
	}
	t.Fatal("memory.events has no oom_kill count")
	return 0
}

func memoryGuardCIInit() bool {
	if os.Getpid() != 1 {
		return false
	}
	init, err := os.Stat("/proc/1/exe")
	self, selfErr := os.Stat("/proc/self/exe")
	return err == nil && selfErr == nil && os.SameFile(init, self)
}

func TestMemoryGuardCIFixture(t *testing.T) {
	standIn := os.Getenv("MEMORY_GUARD_CI_STANDIN")
	if standIn == "" {
		t.Skip("bounded cgroup fixture runs only in the dedicated CI job")
	}
	if os.Getenv("GITHUB_ACTIONS") != "true" || !memoryGuardCIInit() {
		t.Fatal("allocation fixture requires CI and a fresh PID namespace")
	}
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	_, mount, path, err := resolveMemoryGuardCgroup(self, mounts)
	unit := filepath.Base(path)
	if err != nil || unit != "dev-env-memory-guard-fixture-1.service" && unit != "dev-env-memory-guard-fixture-2.service" {
		t.Fatal("fixture requires its own CI service cgroup")
	}
	group, err := openMemoryGuardCgroup(mount, path)
	if err != nil {
		t.Fatal(err)
	}
	defer group.close()
	cpu := strings.Fields(memoryGuardCIRead(t, group.dir, "cpu.max"))
	if group.pressure().limit != 256*memoryGuardMiB || len(cpu) != 2 || cpu[0] == "max" || cpu[0] != cpu[1] ||
		memoryGuardCIRead(t, group.dir, "memory.swap.max") != "0" {
		t.Fatal("fixture requires a hard 256 MiB memory cap, one CPU and no swap")
	}
	oomBefore := memoryGuardCIOOM(t, group.dir)
	t.Run("isolated-stop", func(t *testing.T) {
		memoryGuardCIStop(t, group, standIn)
	})
	if oomAfter := memoryGuardCIOOM(t, group.dir); oomAfter != oomBefore {
		t.Fatalf("oom_kill changed from %d to %d", oomBefore, oomAfter)
	}
	t.Logf("oom_kill_before=%d oom_kill_after=%d", oomBefore, oomBefore)
	for _, leaders := range []int{0, 128, 256} {
		t.Run(fmt.Sprintf("scan-%d", leaders), func(t *testing.T) {
			memoryGuardCIScan(t, leaders)
		})
	}
}

type memoryGuardCIOutput struct {
	line string
	at   time.Time
}

func memoryGuardCINext(t *testing.T, ctx context.Context, lines <-chan memoryGuardCIOutput) memoryGuardCIOutput {
	t.Helper()
	select {
	case got, ok := <-lines:
		if !ok {
			t.Fatal("provider stand-in exited early")
		}
		return got
	case <-ctx.Done():
		t.Fatal("provider stand-in did not answer within the fixture deadline")
		return memoryGuardCIOutput{}
	}
}

func memoryGuardCIStop(t *testing.T, group *memoryGuardCgroup, standIn string) {
	ctx, cancel := context.WithTimeout(t.Context(), 22*time.Second)
	defer cancel()
	allocator := filepath.Join(filepath.Dir(standIn), "allocator")
	images, err := memoryGuardImageExecutables(standIn, "/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, standIn, allocator)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	ask := func(command string) {
		t.Helper()
		if _, err := io.WriteString(input, command+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	lines := make(chan memoryGuardCIOutput, 16)
	go func() {
		defer close(lines)
		scan := bufio.NewScanner(out)
		for scan.Scan() {
			select {
			case lines <- memoryGuardCIOutput{scan.Text(), time.Now()}:
			case <-ctx.Done():
				return
			}
		}
	}()
	expect := func(want string) {
		t.Helper()
		if got := memoryGuardCINext(t, ctx, lines); got.line != want {
			t.Fatalf("provider said %q; want %q", got.line, want)
		}
	}
	expect("ready")
	ask("ping")
	expect("provider pong")
	expect("sibling pong")

	runtime.GC()
	const baseline = 96 * memoryGuardMiB
	working := group.pressure().working
	if working >= baseline {
		t.Fatalf("cannot set bounded baseline from %d MiB working set", working/memoryGuardMiB)
	}
	ballast, err := unix.Mmap(-1, 0, int(baseline-working), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Munmap(ballast) }()
	for i := 0; i < len(ballast); i += unix.Getpagesize() {
		ballast[i] = 1
	}
	// Include the full address-space cap and 8 MiB for ramp overhead.
	current := memoryGuardCINumber(t, memoryGuardCIRead(t, group.dir, "memory.current"))
	if current+(128+8)*memoryGuardMiB >= 240*memoryGuardMiB {
		t.Fatalf("baseline cannot keep the full bounded ramp below 240 MiB: current=%d MiB", current/memoryGuardMiB)
	}
	working = group.pressure().working
	t.Logf("baseline_working_mib=%.2f baseline_current_mib=%.2f", float64(working)/memoryGuardMiB, float64(current)/memoryGuardMiB)

	dir := t.TempDir()
	runtimeDir, err := os.MkdirTemp("/run/dev-env-memory-guard-fixture", "runtime-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(runtimeDir) }()
	runtimeFD := memoryGuardFixtureDir(t, runtimeDir)
	readers := realMemoryGuardArmReaders(memoryGuardCIInit)
	if !readers.markerAbsent(runtimeDir, runtimeFD) {
		t.Fatal("fixture runtime directory did not pass the production checks")
	}
	marker := filepath.Join(runtimeDir, memoryGuardOffMarker)
	if err := os.Symlink("missing", marker); err != nil {
		t.Fatal(err)
	}
	if readers.markerAbsent(runtimeDir, runtimeFD) {
		t.Fatal("a dangling symlink must disable the guard")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runtimeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if readers.markerAbsent(runtimeDir, runtimeFD) {
		t.Fatal("unsafe runtime directory mode accepted")
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	pid := cmd.Process.Pid
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer memoryGuardClose(fd)
	const boot = "ci-fixture-boot"
	log := filepath.Join(dir, "guard.log")
	if err := writeJSONFile(filepath.Join(dir, bootFile), bootRecord{BootID: boot}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(dir, pidFile), agentPid{Pid: pid, Start: procStartTime(pid)}); err != nil {
		t.Fatal(err)
	}
	guardCtx, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runAgentMemoryGuard(guardCtx, Launch{BootID: boot, TUI: true, LogPath: log}, dir, runtimeDir, pid, fd, io.Discard, readers, images)
	}()
	defer func() { stop(); <-stopped }()
	ask("go")
	var crossed, exited time.Time
	for count := 0; count <= 63; count++ {
		got := memoryGuardCINext(t, ctx, lines)
		if got.line == "allocator stopped" {
			exited = got.at
			break
		}
		n, ok := strings.CutPrefix(got.line, "allocated ")
		if !ok {
			t.Fatalf("unexpected fixture progress %q", got.line)
		}
		// The minimum size is 102.4 MiB. Allocation reports arrive after
		// pages are faulted, and the prior scan is already available.
		if crossed.IsZero() && memoryGuardCINumber(t, n) >= 104 && group.pressure().atLeastAction() {
			crossed = got.at
		}
	}
	if crossed.IsZero() || exited.IsZero() {
		t.Fatal("missing threshold-crossing or exit evidence")
	}
	until := exited.Add(150 * time.Millisecond)
	for group.pressure().atLeastAction() && time.Now().Before(until) {
		time.Sleep(5 * time.Millisecond)
	}
	reclaimed := time.Now()
	t.Logf("stop_ms=%.2f stop_and_reclaim_ms=%.2f", float64(exited.Sub(crossed))/float64(time.Millisecond), float64(reclaimed.Sub(crossed))/float64(time.Millisecond))
	if reclaimed.Sub(crossed) > 500*time.Millisecond || group.pressure().atLeastAction() {
		t.Fatal("missed 500 ms stop and reclaim budget with previous samples")
	}

	ask("ping")
	expect("provider pong")
	expect("sibling pong")
	deadline := time.Now().Add(time.Second)
	for {
		raw, err := os.ReadFile(log)
		notice, armed := strings.CutPrefix(string(raw), "[agentd] Memory guard armed\n")
		if err == nil && armed && strings.HasPrefix(notice, "[agentd] Memory guard stopped unknown (") &&
			strings.HasSuffix(notice, " MiB anonymous resident)\n") && strings.Count(notice, "\n") == 1 {
			t.Log(strings.TrimSpace(string(raw)))
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing confirmed local notice")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ask("quit")
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func memoryGuardCIThreadCPU(t *testing.T) time.Duration {
	t.Helper()
	var used unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_THREAD, &used); err != nil {
		t.Fatal(err)
	}
	return time.Duration(used.Utime.Nano() + used.Stime.Nano())
}

func memoryGuardCIRSS(t *testing.T) uint64 {
	t.Helper()
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if field, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			rss, err := memoryGuardKiB([]byte(field))
			if err == nil {
				return rss
			}
			break
		}
	}
	t.Fatal("fixture has no process RSS measurement")
	return 0
}

func memoryGuardCIScan(t *testing.T, leaders int) {
	dir := t.TempDir()
	const limit = 8 * memoryGuardTestGiB
	if err := os.Mkdir(filepath.Join(dir, "proc"), 0o700); err != nil {
		t.Fatal(err)
	}
	proc := filepath.Join(dir, "proc")
	uid := strconv.Itoa(os.Geteuid())
	p := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, proc), uid: uint64(os.Geteuid()), cgroup: "/fixture"}
	f := newMemoryGuardFake(memoryGuardPressure{limit, limit * 82 / 100}, time.Now())
	g := &f.g
	g.now = time.Now
	g.close = memoryGuardClose
	g.scan = p.scan
	g.pss, g.name = p.anonymousPSS, p.displayName
	var provider, target memoryGuardProcess
	for pid := 2; pid < leaders+2; pid++ {
		kb := uint64(100)
		if pid == 3 {
			kb = limit / (2 * 1024)
		}
		path := memoryGuardFakeProc(t, proc, pid, 2, uid, "/fixture", "42", kb)
		switch pid {
		case 2:
			memoryGuardWriteFixture(t, filepath.Join(path, "stat"), memoryGuardFakeStat(2, os.Getpid(), "provider", "42"))
			provider = memoryGuardTestProc(pid, os.Getpid(), memoryGuardFixtureDir(t, path), 0, time.Time{})
			p.images = memoryGuardFixtureImages(t, dir, filepath.Join(path, "node"))
		case 3:
			target = memoryGuardTestProc(pid, 2, memoryGuardFixtureDir(t, path), limit*49/100, time.Time{})
		}
	}
	g.lineage = func(ctx context.Context, target memoryGuardProcess, deadline time.Time) memoryGuardLineage {
		return p.lineage(ctx, provider, "claude", target, deadline, g.now)
	}
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.max"), strconv.FormatUint(limit, 10)+"\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.stat"), "inactive_file 0\n")
	working := f.p.working
	if leaders == 0 {
		working = limit / 2
	}
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.current"), strconv.FormatUint(working, 10)+"\n")
	group := &memoryGuardCgroup{dir: memoryGuardFixtureDir(t, dir)}
	g.pressure = group.pressure
	var actions int
	g.send = func(int, unix.Signal) error { // No real signals in the scanner measurement.
		actions++
		return unix.EPERM
	}
	runtime.GC()
	baseRSS := memoryGuardCIRSS(t)
	peakRSS := baseRSS
	ticker := time.NewTicker(memoryGuardInterval)
	defer ticker.Stop()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const samples = 100
	walls := make([]time.Duration, 0, samples)
	var cpu time.Duration
	next := make(map[int]memoryGuardProcess, memoryGuardLeaders)
	prev := memoryGuardReading{
		memoryGuardPressure: memoryGuardPressure{limit, limit * 81 / 100},
		processes:           make(map[int]memoryGuardProcess, 1),
	}
	for i := 0; i < samples; i++ {
		<-ticker.C
		start := time.Now()
		prev.at = start.Add(-memoryGuardInterval)
		target.sampledAt = prev.at
		if leaders > 0 {
			prev.processes[3] = target
		}
		cpuStart := memoryGuardCIThreadCPU(t)
		g.tick(t.Context(), prev, next)
		g.release(next, prev.processes)
		cpu += memoryGuardCIThreadCPU(t) - cpuStart
		walls = append(walls, time.Since(start))
		peakRSS = max(peakRSS, memoryGuardCIRSS(t))
	}
	slices.Sort(walls)
	p99 := walls[98]
	millicores := 1000 * float64(cpu) / float64(samples*memoryGuardInterval)
	budget := map[int]float64{0: 2, 128: 25, 256: 50}[leaders]
	extraRSS := float64(peakRSS-baseRSS) / memoryGuardMiB
	t.Logf("leaders=%d scan_millicores=%.3f p99_ms=%.3f rss_growth_mib=%.3f actionable=%d/%d", leaders, millicores, float64(p99)/float64(time.Millisecond), extraRSS, actions, samples)
	if millicores >= budget || p99 >= memoryGuardScanTime || extraRSS >= 10 || leaders > 0 && actions < 99 || leaders == 0 && actions != 0 {
		t.Fatal("scanner exceeded its CPU, memory or actionable latency budget")
	}
}
