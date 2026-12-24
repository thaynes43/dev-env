//go:build linux

package agentd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type memoryGuardArmFixture struct {
	readers                memoryGuardArmReaders
	launch                 Launch
	state, runtime, proc   string
	cgroup, ancestor, root string
	pid                    int
	images                 memoryGuardExecutables
	runtimeFS, procFS      unix.Statfs_t
}

func newMemoryGuardArmFixture(t *testing.T) *memoryGuardArmFixture {
	t.Helper()
	dir := t.TempDir()
	f := &memoryGuardArmFixture{
		launch: Launch{BootID: "fixture-boot", Provider: "claude"},
		state:  dir, runtime: filepath.Join(dir, "runtime"), proc: filepath.Join(dir, "proc"),
		ancestor: filepath.Join(dir, "group"), cgroup: filepath.Join(dir, "group", "leaf"),
		pid: os.Getpid() + 1, runtimeFS: unix.Statfs_t{Type: unix.TMPFS_MAGIC},
		procFS: unix.Statfs_t{Type: unix.PROC_SUPER_MAGIC},
	}
	for _, dir := range []string{f.runtime, f.proc, f.ancestor, f.cgroup} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Some test roots inherit setgid. The production runtime must be 0700.
	if err := os.Chmod(f.runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := strconv.Itoa(os.Geteuid())
	self := os.Getpid()
	const membership = "/pod/leaf"
	memoryGuardFakeProc(t, f.proc, self, 1, uid, membership, "41", 0)
	memoryGuardFakeProc(t, f.proc, 1, 0, uid, membership, "40", 0)
	f.root = memoryGuardFakeProc(t, f.proc, f.pid, self, uid, membership, "42", 0)
	if err := os.Symlink(strconv.Itoa(self), filepath.Join(f.proc, "self")); err != nil {
		t.Fatal(err)
	}
	f.images = memoryGuardFixtureImages(t, dir, filepath.Join(f.root, "node"))
	memoryGuardWriteFixture(t, filepath.Join(f.state, pidFile), fmt.Sprintf(`{"pid":%d,"start":"42"}`, f.pid))
	memoryGuardWriteFixture(t, filepath.Join(f.state, bootFile), `{"bootId":"fixture-boot"}`)
	memoryGuardWriteFixture(t, filepath.Join(f.cgroup, "cgroup.procs"), fmt.Sprintf("1\n%d\n", self))
	memoryGuardWriteFixture(t, filepath.Join(f.cgroup, "memory.max"), "1000\n")
	memoryGuardWriteFixture(t, filepath.Join(f.cgroup, "memory.current"), "129\n")
	memoryGuardWriteFixture(t, filepath.Join(f.cgroup, "memory.stat"), "inactive_file 0\n")
	memoryGuardWriteFixture(t, filepath.Join(f.ancestor, "memory.max"), "max\n")

	procFD := -1
	f.readers = realMemoryGuardArmReaders(func() bool { return true })
	f.readers.openProc = func() (int, error) {
		var err error
		procFD, err = memoryGuardOpenAbsoluteDir(f.proc)
		return procFD, err
	}
	f.readers.statfs = func(fd int, st *unix.Statfs_t) error {
		if fd == procFD {
			*st = f.procFS
		} else {
			*st = f.runtimeFS
		}
		return nil
	}
	f.readers.mountinfo = func() ([]byte, error) {
		return fmt.Appendf(nil, "17 10 0:30 /pod %s ro - cgroup2 cgroup ro\n", f.ancestor), nil
	}
	f.readers.openCgroup = func(mount memoryGuardMount, path string) (*memoryGuardCgroup, error) {
		if mount.point != f.ancestor || path != f.cgroup {
			t.Fatal("opened a different cgroup from the fixture")
		}
		leaf, err := memoryGuardOpenAbsoluteDir(path)
		if err != nil {
			t.Fatal(err)
		}
		ancestor, err := memoryGuardOpenAbsoluteDir(mount.point)
		if err != nil {
			memoryGuardClose(leaf)
			t.Fatal(err)
		}
		return &memoryGuardCgroup{dir: leaf, ancestors: []int{ancestor}}, nil
	}
	f.readers.pidfdAlive = func(int) bool { return true }
	return f
}

func TestMemoryGuardArming(t *testing.T) {
	const armed = "[agentd] Memory guard armed\n"
	for _, tc := range []struct {
		name, reason string
		edit         func(*testing.T, *memoryGuardArmFixture)
	}{
		{"armed", "", func(*testing.T, *memoryGuardArmFixture) {}},
		{"runtime-open", "runtime", func(_ *testing.T, f *memoryGuardArmFixture) { f.runtime = "" }},
		{"runtime-marker", "runtime", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.runtime, memoryGuardOffMarker), "")
		}},
		{"runtime-owner-on-tmpfs", "runtime", func(_ *testing.T, f *memoryGuardArmFixture) { f.readers.uid++ }},
		{"runtime-mode", "runtime", func(t *testing.T, f *memoryGuardArmFixture) {
			if err := os.Chmod(f.runtime, 0o750); err != nil {
				t.Fatal(err)
			}
		}},
		{"runtime-not-tmpfs", "runtime", func(_ *testing.T, f *memoryGuardArmFixture) { f.runtimeFS.Type = unix.EXT4_SUPER_MAGIC }},
		{"runtime-read-only", "runtime", func(_ *testing.T, f *memoryGuardArmFixture) { f.runtimeFS.Flags = unix.ST_RDONLY }},
		{"runtime-access", "runtime", func(_ *testing.T, f *memoryGuardArmFixture) {
			f.readers.access = func(int, string, uint32, int) error { return unix.EACCES }
		}},
		{"session-init", "namespace", func(_ *testing.T, f *memoryGuardArmFixture) {
			f.readers.isSessionInit = func() bool { return false }
		}},
		{"open-procfs", "procfs", func(_ *testing.T, f *memoryGuardArmFixture) {
			f.readers.openProc = func() (int, error) { return -1, unix.EACCES }
		}},
		{"procfs-type", "procfs", func(_ *testing.T, f *memoryGuardArmFixture) { f.procFS.Type = unix.TMPFS_MAGIC }},
		{"pid-namespace", "namespace", func(_ *testing.T, f *memoryGuardArmFixture) {
			f.readers.readlink = func(_ int, _ string, buf []byte) (int, error) { return copy(buf, "1"), nil }
		}},
		{"cgroup-resolution", "cgroup", func(_ *testing.T, f *memoryGuardArmFixture) {
			f.readers.mountinfo = func() ([]byte, error) { return []byte("invalid mountinfo"), nil }
		}},
		{"cgroup-init", "cgroup", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.proc, "1", "cgroup"), "0::/elsewhere\n")
		}},
		{"cgroup-direct", "cgroup", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.cgroup, "cgroup.procs"), "1\n")
		}},
		{"cgroup-limit", "limit", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.cgroup, "memory.max"), "max\n")
		}},
		{"cgroup-ancestor-limit", "limit", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.ancestor, "memory.max"), "999\n")
		}},
		{"receipt", "receipt", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.state, pidFile), `{"pid":1,"start":"44"}`)
		}},
		{"boot", "boot", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.state, bootFile), `{"bootId":"different"}`)
		}},
		{"root", "root", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardWriteFixture(t, filepath.Join(f.root, "stat"), memoryGuardFakeStat(f.pid, 1, "fixture", "42"))
		}},
		{"provider", "provider", func(_ *testing.T, f *memoryGuardArmFixture) { f.launch.Provider = "cursor" }},
		{"executable", "executable", func(t *testing.T, f *memoryGuardArmFixture) {
			memoryGuardFixtureExe(t, f.root, filepath.Join(f.state, "codex"))
		}},
		{"pidfd", "pidfd", func(_ *testing.T, f *memoryGuardArmFixture) {
			f.readers.pidfdAlive = func(int) bool { return false }
		}},
		{"canceled", "canceled", func(*testing.T, *memoryGuardArmFixture) {}},
		{"canceled-before-start", "canceled", func(*testing.T, *memoryGuardArmFixture) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemoryGuardArmFixture(t)
			tc.edit(t, f)
			// Bound the run if a regression omits the armed line that normally cancels it.
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			switch tc.name {
			case "canceled":
				cancel()
			case "canceled-before-start":
				f.readers.pidfdAlive = func(int) bool {
					cancel()
					return true
				}
			}
			var lines []string
			f.readers.run(ctx, f.launch, f.state, f.runtime, f.pid, 99, f.images,
				func(string) { t.Fatal("unexpected stop") }, func(line string) {
					lines = append(lines, line)
					cancel()
				})
			want := armed
			if tc.reason != "" {
				want = "[agentd] Memory guard not armed: " + tc.reason + "\n"
			}
			if !slices.Equal(lines, []string{want}) {
				t.Fatalf("status %q, want %q", lines, want)
			}
		})
	}
}

func TestMemoryGuardPidfdPreparation(t *testing.T) {
	for _, tc := range []struct {
		boot, reason string
		child        *os.Process
		receipt      bool
		wantFD       int
	}{
		{"boot", "receipt", nil, true, -1},
		{"boot", "receipt", &os.Process{Pid: 42}, false, -1},
		{"", "boot", &os.Process{Pid: 42}, true, -1},
		{"boot", "pidfd", &os.Process{Pid: 42}, true, -1},
		{"boot", "", &os.Process{Pid: 42}, true, 99},
	} {
		called := false
		gotFD, reason := prepareMemoryGuardRoot(Launch{BootID: tc.boot}, tc.child, tc.receipt, func(pid, flags int) (int, error) {
			called = true
			if pid != 42 || flags != 0 {
				t.Fatalf("pinned unexpected PID or flags: %d, %d", pid, flags)
			}
			if tc.wantFD < 0 {
				return -1, unix.EPERM
			}
			return 99, nil
		})
		if gotFD != tc.wantFD || reason != tc.reason || called != (tc.reason == "pidfd" || tc.reason == "") {
			t.Fatalf("preparation returned fd %d, reason %q, pin called %t", gotFD, reason, called)
		}
	}
}

func TestMemoryGuardRootDisarms(t *testing.T) {
	f := newMemoryGuardArmFixture(t)
	checks := 0
	f.readers.pidfdAlive = func(int) bool {
		checks++
		return checks == 1
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var lines []string
	f.readers.run(ctx, f.launch, f.state, f.runtime, f.pid, 99, f.images,
		func(string) { t.Fatal("unexpected stop") }, func(line string) { lines = append(lines, line) })
	if checks != 2 || !slices.Equal(lines, []string{"[agentd] Memory guard armed\n", "[agentd] Memory guard disarmed: root\n"}) {
		t.Fatalf("status %q after %d root checks", lines, checks)
	}
}
