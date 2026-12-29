//go:build linux

package agentd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const memoryGuardTestGiB = 1 << 30

func memoryGuardTestProc(pid, parent, ref int, anon uint64, at time.Time) memoryGuardProcess {
	return memoryGuardProcess{
		codexRemoteProcess: codexRemoteProcess{pid: pid, parent: parent, start: "42", state: "S"},
		anon:               anon,
		sampledAt:          at,
		ref:                ref,
		owned:              true,
	}
}

func memoryGuardTestPair(limit uint64) (memoryGuardReading, memoryGuardReading) {
	now := time.Unix(42, 0)
	prev := memoryGuardReading{at: now, memoryGuardPressure: memoryGuardPressure{limit, limit * 79 / 100}}
	cur := memoryGuardReading{at: now.Add(memoryGuardInterval), memoryGuardPressure: memoryGuardPressure{limit, memoryGuardCeilRatio(limit, 80, 100)}}
	prev.processes = map[int]memoryGuardProcess{3: memoryGuardTestProc(3, 2, 33, limit*39/100, prev.at)}
	cur.processes = map[int]memoryGuardProcess{3: memoryGuardTestProc(3, 2, 33, memoryGuardCeilRatio(limit, 40, 100), cur.at)}
	return prev, cur
}

func TestMemoryGuardChoice(t *testing.T) {
	for _, size := range []uint64{4, 8, 24} {
		t.Run(fmt.Sprintf("%dGiB", size), func(t *testing.T) {
			prev, cur := memoryGuardTestPair(size * memoryGuardTestGiB)
			p, ok := chooseMemoryGuardProcess(prev, cur, 2, nil)
			if !ok || p.pid != 3 || !memoryGuardConfirmsAnon(cur.memoryGuardPressure, p.anon, p.anon) {
				t.Fatal("dominant allocator at threshold did not qualify")
			}
			cur.working--
			if _, ok := chooseMemoryGuardProcess(prev, cur, 2, nil); ok {
				t.Fatal("allocator qualified below the pressure threshold")
			}
		})
	}
	tests := []struct {
		name string
		edit func(*memoryGuardReading, *memoryGuardReading)
		want int
	}{
		{"incident-shaped", func(a, b *memoryGuardReading) {
			a.working = b.working - 168*memoryGuardMiB
			p := b.processes[3]
			p.anon = b.limit / 2
			b.processes[3] = p
			p.anon -= 90 * memoryGuardMiB
			p.sampledAt = a.at
			a.processes[3] = p
		}, 3},
		{"limit-change", func(a, b *memoryGuardReading) { a.limit-- }, 0},
		{"stale-pair", func(a, b *memoryGuardReading) { a.at = b.at.Add(-251 * time.Millisecond) }, 0},
		{"stale-process-pair", func(a, b *memoryGuardReading) {
			p := a.processes[3]
			p.sampledAt = b.at.Add(-251 * time.Millisecond)
			a.processes[3] = p
		}, 0},
		{"missed-burst-from-below-sampling-floor", func(a, b *memoryGuardReading) {
			a.processes = nil
			b.working = b.limit
		}, 0},
		{"steady-builder", func(a, b *memoryGuardReading) {
			p := a.processes[3]
			p.anon = b.processes[3].anon
			a.processes[3] = p
		}, 0},
		{"slow-growth-with-actual-elapsed", func(a, b *memoryGuardReading) {
			a.working = b.working - 2
			p := a.processes[3]
			p.sampledAt = b.at.Add(-248 * time.Millisecond)
			p.anon = b.processes[3].anon - b.limit/400
			a.processes[3] = p
		}, 0},
		{"too-small-a-share-of-growth", func(a, b *memoryGuardReading) {
			a.working = b.working - b.limit/20
		}, 0},
		{"distributed-renderers", func(a, b *memoryGuardReading) {
			delete(b.processes, 3)
			for pid := 4; pid < 9; pid++ {
				a.processes[pid] = memoryGuardTestProc(pid, 2, pid, b.limit/9, a.at)
				b.processes[pid] = memoryGuardTestProc(pid, 2, pid, b.limit/8, b.at)
			}
		}, 0},
		{"reused-pid", func(a, b *memoryGuardReading) {
			p := b.processes[3]
			p.ref++
			b.processes[3] = p
		}, 0},
		{"changed-start-ticks", func(a, b *memoryGuardReading) {
			p := b.processes[3]
			p.start = "43"
			b.processes[3] = p
		}, 0},
		{"protected-cli", func(a, b *memoryGuardReading) {
			p := b.processes[3]
			p.protected = true
			b.processes[3] = p
		}, 0},
		{"reparented-outside-provider", func(a, b *memoryGuardReading) {
			p := b.processes[3]
			p.parent = 1
			b.processes[3] = p
		}, 0},
		{"mcp-below-nested-cli", func(a, b *memoryGuardReading) {
			p := b.processes[3]
			p.parent = 4
			b.processes[3] = p
			nested := memoryGuardTestProc(4, 2, -1, 0, b.at)
			nested.protected = true
			b.processes[4] = nested
		}, 3},
		{"unowned-intermediate", func(a, b *memoryGuardReading) {
			p := b.processes[3]
			p.parent = 4
			b.processes[3] = p
			middle := memoryGuardTestProc(4, 2, -1, 0, b.at)
			middle.owned = false
			b.processes[4] = middle
		}, 0},
		{"exact-tie", func(a, b *memoryGuardReading) {
			for _, r := range []*memoryGuardReading{a, b} {
				r.processes[4] = memoryGuardTestProc(4, 2, 44, r.processes[3].anon, r.at)
			}
		}, 0},
		{"larger-anon-wins", func(a, b *memoryGuardReading) {
			a.processes[4] = memoryGuardTestProc(4, 2, 44, b.limit*49/100, a.at)
			b.processes[4] = memoryGuardTestProc(4, 2, 44, b.limit/2, b.at)
		}, 4},
		{"higher-growth-breaks-tie", func(a, b *memoryGuardReading) {
			a.processes[4] = memoryGuardTestProc(4, 2, 44, a.processes[3].anon-1, a.at)
			b.processes[4] = memoryGuardTestProc(4, 2, 44, b.processes[3].anon, b.at)
		}, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prev, cur := memoryGuardTestPair(24 * memoryGuardTestGiB)
			tc.edit(&prev, &cur)
			p, ok := chooseMemoryGuardProcess(prev, cur, 2, nil)
			if ok != (tc.want != 0) || ok && p.pid != tc.want {
				t.Fatalf("choice = %d, %t; want %d", p.pid, ok, tc.want)
			}
		})
	}
	p := memoryGuardPressure{limit: 1000}
	if memoryGuardConfirmsAnon(p, 600, 479) || memoryGuardConfirmsAnon(p, 400, 399) {
		t.Fatal("shared pages passed the proportional memory gates")
	}
}

type memoryGuardFake struct {
	g           memoryGuard
	at          time.Time
	p           memoryGuardPressure
	signals     []unix.Signal
	waits       []time.Duration
	notices     []string
	statuses    []string
	termExited  bool
	killExited  bool
	afterTerm   func()
	signalError error
}

func newMemoryGuardFake(p memoryGuardPressure, at time.Time) *memoryGuardFake {
	f := &memoryGuardFake{p: p, at: at}
	f.g = memoryGuard{
		root: 2, now: func() time.Time { return f.at },
		alive: func() bool { return true }, enabled: func() bool { return true },
		sameBoot: func() bool { return true },
		pressure: func() memoryGuardPressure { return f.p },
		scope:    func(uint64) bool { return true },
		lineage: func(context.Context, memoryGuardProcess, time.Time) memoryGuardLineage {
			return memoryGuardLineageProven
		},
		pss:   func(int) (uint64, error) { return f.p.limit / 2, nil },
		name:  func(int) string { return "node" },
		pin:   func(int) (int, error) { return 99, nil },
		close: func(int) {},
		wait: func(fd int, d time.Duration) (bool, error) {
			if fd != 99 {
				panic("wrong fake pidfd")
			}
			if d == 0 {
				return false, nil
			}
			f.waits = append(f.waits, d)
			f.at = f.at.Add(d)
			if d == memoryGuardTermWait {
				if f.afterTerm != nil {
					f.afterTerm()
				}
				return f.termExited, nil
			}
			return f.killExited, nil
		},
		send: func(fd int, sig unix.Signal) error {
			if fd != 99 {
				panic("wrong fake pidfd")
			}
			f.signals = append(f.signals, sig)
			return f.signalError
		},
		notify: func(line string) { f.notices = append(f.notices, line) },
		status: func(line string) { f.statuses = append(f.statuses, line) },
	}
	return f
}

func TestMemoryGuardStop(t *testing.T) {
	tests := []struct {
		name string
		edit func(*memoryGuardFake)
		sent []unix.Signal
		wait []time.Duration
		verb string
	}{
		{"term", func(f *memoryGuardFake) { f.termExited = true }, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stopped"},
		{"kill", func(f *memoryGuardFake) { f.killExited = true }, []unix.Signal{unix.SIGTERM, unix.SIGKILL}, []time.Duration{100 * time.Millisecond, 150 * time.Millisecond}, "stopped"},
		{"exit-after-kill-wait", func(f *memoryGuardFake) {
			wait := f.g.wait
			f.g.wait = func(fd int, d time.Duration) (bool, error) {
				if d == 0 && slices.Equal(f.waits, []time.Duration{memoryGuardTermWait, memoryGuardKillWait}) {
					return true, nil
				}
				return wait(fd, d)
			}
		}, []unix.Signal{unix.SIGTERM, unix.SIGKILL}, []time.Duration{100 * time.Millisecond, 150 * time.Millisecond}, "stopped"},
		{"exit-after-term-wait-without-escalation", func(f *memoryGuardFake) {
			f.afterTerm = func() { f.p.working = f.p.limit * 79 / 100 }
			wait := f.g.wait
			f.g.wait = func(fd int, d time.Duration) (bool, error) {
				if d == 0 && slices.Equal(f.waits, []time.Duration{memoryGuardTermWait}) {
					return true, nil
				}
				return wait(fd, d)
			}
		}, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stopped"},
		{"stuck", func(f *memoryGuardFake) {}, []unix.Signal{unix.SIGTERM, unix.SIGKILL}, []time.Duration{100 * time.Millisecond, 150 * time.Millisecond}, "stop unconfirmed for"},
		{"less-pressure", func(f *memoryGuardFake) { f.afterTerm = func() { f.p.working = f.p.limit * 79 / 100 } }, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stop unconfirmed for"},
		{"limit-change-before-kill", func(f *memoryGuardFake) { f.afterTerm = func() { f.p.limit-- } }, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stop unconfirmed for"},
		{"marker-before-kill", func(f *memoryGuardFake) { f.afterTerm = func() { f.g.enabled = func() bool { return false } } }, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stop unconfirmed for"},
		{"new-boot", func(f *memoryGuardFake) { f.afterTerm = func() { f.g.sameBoot = func() bool { return false } } }, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stop unconfirmed for"},
		{"outside-cgroup", func(f *memoryGuardFake) { f.g.scope = func(uint64) bool { return false } }, nil, nil, ""},
		{"denied", func(f *memoryGuardFake) { f.signalError = unix.EPERM }, []unix.Signal{unix.SIGTERM}, nil, ""},
		{"vanished-before-send", func(f *memoryGuardFake) { f.signalError = unix.ESRCH }, []unix.Signal{unix.SIGTERM}, nil, ""},
		{"pidfd-unavailable", func(f *memoryGuardFake) { f.g.pin = func(int) (int, error) { return -1, unix.ENOSYS } }, nil, nil, ""},
		{"root-exited", func(f *memoryGuardFake) { f.g.alive = func() bool { return false } }, nil, nil, ""},
		{"target-pidfd-exited", func(f *memoryGuardFake) {
			f.g.wait = func(int, time.Duration) (bool, error) { return true, nil }
		}, nil, nil, ""},
		{"unreadable-pss", func(f *memoryGuardFake) { f.g.pss = func(int) (uint64, error) { return 0, os.ErrPermission } }, nil, nil, ""},
		{"insufficient-pss", func(f *memoryGuardFake) {
			f.g.pss = func(int) (uint64, error) { return f.p.limit / 3, nil }
		}, nil, nil, ""},
		{"scan-overrun", func(f *memoryGuardFake) {
			f.g.lineage = func(context.Context, memoryGuardProcess, time.Time) memoryGuardLineage {
				f.at = f.at.Add(memoryGuardScanTime)
				return memoryGuardLineageProven
			}
		}, nil, nil, ""},
		{"slow-pss-within-confirmation-budget", func(f *memoryGuardFake) {
			f.termExited = true
			f.g.pss = func(int) (uint64, error) {
				f.at = f.at.Add(75 * time.Millisecond)
				return f.p.limit / 2, nil
			}
		}, []unix.Signal{unix.SIGTERM}, []time.Duration{100 * time.Millisecond}, "stopped"},
		{"pss-overrun", func(f *memoryGuardFake) {
			f.g.pss = func(int) (uint64, error) {
				f.at = f.at.Add(memoryGuardConfirmTime)
				return f.p.limit / 2, nil
			}
			f.g.pin = func(int) (int, error) { panic("confirmation expired before opening a pidfd") }
		}, nil, nil, ""},
		{"final-check-overrun", func(f *memoryGuardFake) {
			f.g.enabled = func() bool {
				f.at = f.at.Add(memoryGuardConfirmTime)
				return true
			}
		}, nil, nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, cur := memoryGuardTestPair(8 * memoryGuardTestGiB)
			f := newMemoryGuardFake(cur.memoryGuardPressure, cur.at)
			tc.edit(f)
			f.g.intervene(t.Context(), cur.memoryGuardPressure, cur.processes[3], cur.at.Add(memoryGuardScanTime))
			if !slices.Equal(f.signals, tc.sent) || !slices.Equal(f.waits, tc.wait) {
				t.Fatalf("signals %v, waits %v; want %v, %v", f.signals, f.waits, tc.sent, tc.wait)
			}
			if tc.verb == "" && len(f.notices) != 0 || tc.verb != "" &&
				!slices.Equal(f.notices, []string{"[agentd] Memory guard " + tc.verb + " node (4096 MiB anonymous resident)\n"}) {
				t.Fatalf("notice %q", f.notices)
			}
			var status []string
			switch tc.name {
			case "marker-before-kill":
				if !f.g.off {
					t.Fatal("observed marker did not latch the invocation off")
				}
				status = []string{"[agentd] Memory guard disarmed: runtime\n"}
			}
			if !slices.Equal(f.statuses, status) {
				t.Fatalf("status %q, want %q", f.statuses, status)
			}
		})
	}
}

func TestMemoryGuardOnePerEpisode(t *testing.T) {
	prev, cur := memoryGuardTestPair(8 * memoryGuardTestGiB)
	f := newMemoryGuardFake(cur.memoryGuardPressure, cur.at)
	f.termExited = true
	f.g.scan = func(_ context.Context, _ time.Time, _ uint64, _, next map[int]memoryGuardProcess, now func() time.Time) bool {
		p := cur.processes[3]
		p.sampledAt = now()
		next[3] = p
		return true
	}
	tick := func() {
		f.g.tick(t.Context(), prev, make(map[int]memoryGuardProcess))
	}
	tick()
	// Present another fully qualifying pair in the same episode.
	prev.at = f.at
	p := prev.processes[3]
	p.sampledAt = prev.at
	prev.processes[3] = p
	f.at = prev.at.Add(memoryGuardInterval)
	tick()
	if len(f.signals) != 1 {
		t.Fatalf("more than one intervention in one episode: %v", f.signals)
	}
	f.p.working = f.p.limit / 2
	for i := 0; i < 20; i++ {
		f.at = f.at.Add(memoryGuardInterval)
		tick()
	}
	f.at = f.at.Add(time.Second) // Unknown interval breaks continuous quiet.
	for i := 0; i < 25; i++ {
		f.at = f.at.Add(memoryGuardInterval)
		tick()
	}
	if !f.g.episode.spent {
		t.Fatal("rearmed with a gap in the quiet interval")
	}
	f.at = f.at.Add(memoryGuardInterval)
	tick()
	if f.g.episode.spent {
		t.Fatal("did not rearm after five continuous quiet seconds")
	}
}

func TestMemoryGuardSlowConfirmation(t *testing.T) {
	const slowLine = "[agentd] Memory guard skipped: confirmation-timeout\n"
	for _, nextAction := range []string{"retry", "independent", "alternative", "reused-pid", "departed", "new-episode"} {
		t.Run(nextAction, func(t *testing.T) {
			const limit = 1000
			at := time.Unix(42, 0)
			f := newMemoryGuardFake(memoryGuardPressure{limit, 790}, at)
			f.termExited = true
			processes := map[int]memoryGuardProcess{
				3: memoryGuardTestProc(3, 2, 33, 440, at),
				4: memoryGuardTestProc(4, 2, 44, 400, at),
			}
			var confirmations []int
			f.g.pss = func(ref int) (uint64, error) {
				confirmations = append(confirmations, ref)
				if len(confirmations) == 1 || len(confirmations) == 2 && nextAction != "retry" {
					f.at = f.at.Add(memoryGuardConfirmTime)
				}
				return 500, nil
			}
			f.g.scan = func(_ context.Context, _ time.Time, _ uint64, _, next map[int]memoryGuardProcess, now func() time.Time) bool {
				for pid, proc := range processes {
					proc.sampledAt = now()
					next[pid] = proc
				}
				return true
			}
			prev := memoryGuardReading{at: at, memoryGuardPressure: f.p, processes: processes}
			tick := func(working uint64) {
				at = at.Add(memoryGuardInterval)
				f.at, f.p.working = at, working
				prev = f.g.tick(t.Context(), prev, make(map[int]memoryGuardProcess))
			}
			grow := func(pid int, size uint64) {
				p := processes[pid]
				p.anon += size
				processes[pid] = p
			}
			grow(3, 10)
			tick(800)
			grow(3, 10)
			tick(810)
			if !slices.Equal(confirmations, []int{33}) || len(f.statuses) != 0 || len(f.signals) != 0 {
				t.Fatalf("confirmations %v, statuses %q, signals %v", confirmations, f.statuses, f.signals)
			}

			if nextAction == "retry" {
				grow(3, 10)
				tick(820)
				if !slices.Equal(confirmations, []int{33, 33}) || len(f.statuses) != 0 ||
					!slices.Equal(f.signals, []unix.Signal{unix.SIGTERM}) {
					t.Fatalf("first overrun prevented a retry: confirmations %v, statuses %q, signals %v", confirmations, f.statuses, f.signals)
				}
				return
			}
			if nextAction == "independent" {
				grow(4, 10)
				tick(820)
				if !slices.Equal(confirmations, []int{33, 44}) || len(f.statuses) != 0 || len(f.signals) != 0 {
					t.Fatalf("first overrun counted against another process: confirmations %v, statuses %q, signals %v", confirmations, f.statuses, f.signals)
				}
				grow(4, 10)
				tick(830)
				if !slices.Equal(confirmations, []int{33, 44, 44}) || len(f.statuses) != 0 ||
					!slices.Equal(f.signals, []unix.Signal{unix.SIGTERM}) {
					t.Fatalf("other process did not get its retry: confirmations %v, statuses %q, signals %v", confirmations, f.statuses, f.signals)
				}
				return
			}

			grow(3, 10)
			tick(820)
			if !slices.Equal(confirmations, []int{33, 33}) || !slices.Equal(f.statuses, []string{slowLine}) || len(f.signals) != 0 {
				t.Fatalf("second overrun: confirmations %v, statuses %q, signals %v", confirmations, f.statuses, f.signals)
			}
			wantRef := 33
			switch nextAction {
			case "alternative":
				grow(3, 10)
				grow(4, 10)
				tick(830)
				wantRef = 44
			case "reused-pid":
				p := processes[3]
				p.start = "43"
				p.ref = 34
				processes[3] = p
				tick(820)
				grow(3, 10)
				tick(830)
				wantRef = 34
			case "departed":
				delete(processes, 3)
				tick(820)
				if _, found := f.g.episode.slow[3]; found {
					t.Fatal("complete scan retained a departed process's exclusion")
				}
				return
			case "new-episode":
				for i := 0; i <= int(memoryGuardQuiet/memoryGuardInterval); i++ {
					tick(500)
				}
				tick(790) // Establish a usable prior sample after quiet.
				grow(3, 10)
				tick(800)
			}
			if !slices.Equal(confirmations, []int{33, 33, wantRef}) || !slices.Equal(f.statuses, []string{slowLine}) ||
				!slices.Equal(f.signals, []unix.Signal{unix.SIGTERM}) {
				t.Fatalf("confirmations %v, statuses %q, signals %v", confirmations, f.statuses, f.signals)
			}
		})
	}
}

func TestMemoryGuardDefaultOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guard.log")
	for _, setting := range []string{"", "0", "true", " 1"} {
		stop := startMemoryGuardWorker(setting, func() func(context.Context) {
			t.Fatal("the off path attempted guard setup")
			return nil
		})
		stop()
		t.Setenv("DEV_ENV_MEMORY_GUARD", setting)
		startAgentMemoryGuard(Launch{LogPath: path}, "", nil, false, nil)()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("off setting %q touched the guard log: %v", setting, err)
		}
	}
	t.Setenv("DEV_ENV_MEMORY_GUARD", "1")
	startAgentMemoryGuard(Launch{LogPath: path}, "", nil, false, nil)()
	memoryGuardWaitLog(t, path, "[agentd] Memory guard not armed: receipt\n")
}

func memoryGuardWaitLog(t *testing.T, path, line string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil && string(raw) == line {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("guard log = %q, want %q", raw, line)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func memoryGuardWriteFixture(t testing.TB, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func memoryGuardFakeStat(pid, parent int, name, start string) string {
	return fmt.Sprintf("%d (%s) S %d%s %s\n", pid, name, parent, strings.Repeat(" 0", 17), start)
}

func memoryGuardFakeProc(t testing.TB, root string, pid, parent int, uid, group, start string, kb uint64) string {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	memoryGuardWriteFixture(t, filepath.Join(dir, "stat"), memoryGuardFakeStat(pid, parent, "candidate", start))
	memoryGuardWriteFixture(t, filepath.Join(dir, "status"), fmt.Sprintf("Uid:\t%s\t%s\t%s\t%s\nRssAnon:\t%d kB\n", uid, uid, uid, uid, kb))
	memoryGuardWriteFixture(t, filepath.Join(dir, "cgroup"), "0::"+group+"\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "comm"), "MainThread\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "node"), "fixture executable")
	memoryGuardFixtureExe(t, dir, "node")
	memoryGuardWriteFixture(t, filepath.Join(dir, "smaps_rollup"), fmt.Sprintf("Pss_Anon:\t%d kB\n", kb))
	return dir
}

func memoryGuardFixtureExe(t testing.TB, dir, executable string) {
	t.Helper()
	link := filepath.Join(dir, "exe")
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, link); err != nil {
		t.Fatal(err)
	}
}

func memoryGuardFixtureImages(t testing.TB, dir, claude string) memoryGuardExecutables {
	t.Helper()
	codex := filepath.Join(dir, "codex")
	memoryGuardWriteFixture(t, codex, "second fixture executable")
	images, err := memoryGuardImageExecutables(claude, codex)
	if err != nil {
		t.Fatal(err)
	}
	return images
}

func memoryGuardFixtureDir(t testing.TB, path string) int {
	t.Helper()
	fd, err := memoryGuardOpenAbsoluteDir(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

func TestMemoryGuardImageExecutable(t *testing.T) {
	dir := t.TempDir()
	bin, err := os.ReadFile("/bin/cat")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, body []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, body, 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	claude, codex, copyInHome := write("claude", bin), write("codex", bin), write("home-copy", bin)
	script := write("script", []byte("#!/bin/sh\nread line\n"))
	shim := write("shim", []byte("#!/bin/sh\n\"$1\" \"$2\" \"$3\" &\nprintf 'child %s\\n' \"$!\"\nwait\n"))
	ready := filepath.Join(dir, "ready")
	memoryGuardWriteFixture(t, ready, "ready\n")
	fifo := filepath.Join(dir, "hold")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	images, err := memoryGuardImageExecutables(claude, codex)
	if err != nil {
		t.Fatal(err)
	}
	proc := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, "/proc"), images: images}
	for _, tc := range []struct {
		name, provider, path string
		want                 bool
	}{
		{"real-claude", "claude", claude, true},
		{"legacy-claude", "", claude, true},
		{"real-codex", "codex", codex, true},
		{"wrong-provider", "claude", codex, false},
		{"home-copy", "claude", copyInHome, false},
		{"script", "claude", script, false},
		{"shim-with-cli-child", "claude", shim, false},
		{"cursor", "cursor", claude, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			if tc.path == shim {
				args = []string{claude, ready, fifo}
			}
			cmd := exec.Command(tc.path, args...)
			cmd.Env = []string{"PATH=/usr/bin:/bin"}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stdin.Close() }()
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL) // Only this test's new process group.
				_ = cmd.Wait()
			}()
			if tc.path == shim {
				if err := stdout.(*os.File).SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				lines := bufio.NewScanner(stdout)
				var child int
				hasReady := false
				for i := 0; i < 2 && lines.Scan(); i++ {
					if raw, ok := strings.CutPrefix(lines.Text(), "child "); ok {
						child, err = strconv.Atoi(raw)
						if err != nil {
							t.Fatal(err)
						}
					} else {
						hasReady = lines.Text() == "ready"
					}
				}
				if child <= 1 || !hasReady {
					t.Fatalf("shim did not start its real CLI child: %v", lines.Err())
				}
				childFD, err := proc.open(child)
				if err != nil {
					t.Fatal(err)
				}
				defer memoryGuardClose(childFD)
				if proc.providerExecutableFailure(childFD, "claude") != "" {
					t.Fatal("shim child did not exec the fixture CLI")
				}
			}
			fd, err := proc.open(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			defer memoryGuardClose(fd)
			if got := proc.providerExecutableFailure(fd, tc.provider) == ""; got != tc.want {
				t.Fatalf("executable eligible = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMemoryGuardLiveChecks(t *testing.T) {
	for _, name := range []string{
		"allowed", "rename", "identity", "lineage", "lineage-changes-during-walk", "uid", "cgroup", "intermediate-cgroup",
		"exit", "login-helper", "marker", "cancel", "reused-during-pin", "provider-root", "root-identity", "root-parent", "root-exec",
		"nested-claude", "nested-codex", "exec-after-term", "unreadable-exe-after-term",
	} {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			const root, victim, nested = 101, 103, 105
			const uid, group, start = "1000", "/fixture", "42"
			rootPath := memoryGuardFakeProc(t, proc, root, os.Getpid(), uid, group, start, 1024)
			victimPath := memoryGuardFakeProc(t, proc, victim, nested, uid, group, start, 5*memoryGuardTestGiB/1024)
			nestedPath := memoryGuardFakeProc(t, proc, nested, root, uid, group, start, 1024)
			memoryGuardFakeProc(t, proc, 107, 1, uid, group, start, 1024) // Separate platform helper.
			claude := filepath.Join(rootPath, "node")
			images := memoryGuardFixtureImages(t, proc, claude)
			memoryGuardFixtureExe(t, nestedPath, claude) // A tool below a CLI remains eligible.
			fs := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, proc), uid: 1000, cgroup: group, images: images}
			provider := memoryGuardTestProc(root, os.Getpid(), memoryGuardFixtureDir(t, rootPath), 0, time.Time{})
			target := memoryGuardTestProc(victim, nested, memoryGuardFixtureDir(t, victimPath), 4*memoryGuardTestGiB, time.Time{})
			at := time.Unix(42, 0)
			f := newMemoryGuardFake(memoryGuardPressure{8 * memoryGuardTestGiB, 7 * memoryGuardTestGiB}, at)
			checkingKill := false
			f.g.lineage = func(ctx context.Context, target memoryGuardProcess, deadline time.Time) memoryGuardLineage {
				calls := 0
				return fs.lineage(ctx, provider, "claude", target, deadline, func() time.Time {
					calls++
					if checkingKill && name == "lineage-changes-during-walk" && calls == 2 {
						// The intermediate was read on the upward walk. Reparent it
						// after validating the root, before the downward checks.
						memoryGuardWriteFixture(t, filepath.Join(nestedPath, "stat"), memoryGuardFakeStat(nested, 1, "intermediate", start))
					}
					return f.g.now()
				})
			}
			f.g.pss, f.g.name = fs.anonymousPSS, fs.displayName
			f.killExited = true
			if name == "reused-during-pin" {
				f.g.pin = func(int) (int, error) {
					// The retained directory loses its original process while
					// pidfd_open is resolving the now-reused numeric PID.
					if err := os.Remove(filepath.Join(victimPath, "stat")); err != nil {
						t.Fatal(err)
					}
					return 99, nil
				}
			}
			if name == "provider-root" {
				target = provider
			}
			switch name {
			case "nested-claude":
				memoryGuardFixtureExe(t, victimPath, claude)
			case "nested-codex":
				memoryGuardFixtureExe(t, victimPath, filepath.Join(proc, "codex"))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.afterTerm = func() {
				checkingKill = true
				switch name {
				case "rename":
					memoryGuardWriteFixture(t, filepath.Join(victimPath, "stat"), memoryGuardFakeStat(victim, nested, "new ) \nname", start))
				case "identity":
					memoryGuardWriteFixture(t, filepath.Join(victimPath, "stat"), memoryGuardFakeStat(victim, nested, "replacement", "43"))
				case "lineage":
					memoryGuardWriteFixture(t, filepath.Join(proc, "105", "stat"), memoryGuardFakeStat(nested, 1, "intermediate", start))
				case "uid":
					memoryGuardWriteFixture(t, filepath.Join(victimPath, "status"), "Uid:\t1001\t1001\t1001\t1001\nRssAnon:\t5242880 kB\n")
				case "cgroup":
					memoryGuardWriteFixture(t, filepath.Join(victimPath, "cgroup"), "0::/elsewhere\n")
				case "intermediate-cgroup":
					memoryGuardWriteFixture(t, filepath.Join(nestedPath, "cgroup"), "0::/elsewhere\n")
				case "root-identity":
					memoryGuardWriteFixture(t, filepath.Join(rootPath, "stat"), memoryGuardFakeStat(root, os.Getpid(), "provider", "43"))
				case "root-parent":
					memoryGuardWriteFixture(t, filepath.Join(rootPath, "stat"), memoryGuardFakeStat(root, 1, "provider", start))
				case "root-exec":
					memoryGuardFixtureExe(t, rootPath, filepath.Join(victimPath, "node"))
				case "exec-after-term":
					memoryGuardFixtureExe(t, victimPath, claude)
				case "unreadable-exe-after-term":
					// The link name passes the basename fence, but its target cannot be statted.
					memoryGuardFixtureExe(t, victimPath, "missing")
				case "exit":
					if err := os.Remove(filepath.Join(victimPath, "stat")); err != nil {
						t.Fatal(err)
					}
				case "login-helper":
					memoryGuardWriteFixture(t, filepath.Join(victimPath, "stat"), memoryGuardFakeStat(victim, 107, "tool", start))
				case "marker":
					f.g.enabled = func() bool { return false }
				case "cancel":
					cancel()
				}
			}
			f.g.intervene(ctx, f.p, target, at.Add(memoryGuardScanTime))
			want := []unix.Signal{unix.SIGTERM}
			switch name {
			case "allowed", "rename":
				want = append(want, unix.SIGKILL)
			case "reused-during-pin", "provider-root", "nested-claude", "nested-codex":
				want = nil
			}
			if !slices.Equal(f.signals, want) {
				t.Fatalf("signals %v, want %v", f.signals, want)
			}
			switch name {
			case "root-identity", "root-parent", "root-exec":
				if !f.g.off || !slices.Equal(f.statuses, []string{"[agentd] Memory guard disarmed: root\n"}) {
					t.Fatalf("invalid root: guard off = %t, status %q", f.g.off, f.statuses)
				}
			case "marker":
				// The runtime marker has its own disarm reason.
			default:
				if f.g.off || len(f.statuses) != 0 {
					t.Fatalf("guard off = %t, status %q", f.g.off, f.statuses)
				}
			}
		})
	}
}

func TestMemoryGuardArmingScope(t *testing.T) {
	yes := func() bool { return true }
	if memoryGuardStartupFailure(t.Context(), yes, yes) != "" || memoryGuardStartupFailure(t.Context(), yes, func() bool { return false }) != "namespace" {
		t.Fatal("arming must require the session's PID 1")
	}
	if memoryGuardStartupFailure(t.Context(), func() bool { return false }, yes) != "runtime" {
		t.Fatal("arming ignored the off marker")
	}
	dir, ancestor := t.TempDir(), t.TempDir()
	cgroup := &memoryGuardCgroup{dir: memoryGuardFixtureDir(t, dir), ancestors: []int{memoryGuardFixtureDir(t, ancestor)}}
	memoryGuardWriteFixture(t, filepath.Join(dir, "cgroup.procs"), "1\n42\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.max"), "1000\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.current"), "800\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.stat"), "inactive_file 0\n")
	memoryGuardWriteFixture(t, filepath.Join(ancestor, "memory.max"), "max\n")
	if cgroup.armFailure(42, true) != "" || cgroup.armFailure(43, true) != "cgroup" || cgroup.armFailure(42, false) != "cgroup" {
		t.Fatal("arming must require direct membership for init and the launcher")
	}
	memoryGuardWriteFixture(t, filepath.Join(ancestor, "memory.max"), "999\n")
	if cgroup.armFailure(42, true) != "limit" {
		t.Fatal("armed with a tighter ancestor limit")
	}
}

func TestMemoryGuardCgroup(t *testing.T) {
	mounts := []byte("17 10 0:30 /pod /sys/fs/cgroup ro - cgroup2 cgroup ro\n")
	member, mount, path, err := resolveMemoryGuardCgroup([]byte("0::/pod/container\n"), mounts)
	if err != nil || member != "/pod/container" || mount.root != "/pod" || path != "/sys/fs/cgroup/container" {
		t.Fatalf("cgroup resolution: %q, %+v, %q, %v", member, mount, path, err)
	}
	for _, bad := range []string{"0::/\n", "0::/pod/../foreign\n", "1:memory:/pod/container\n", "0::/pod\n0::/pod/container\n"} {
		if _, _, _, err := resolveMemoryGuardCgroup([]byte(bad), mounts); err == nil {
			t.Fatalf("accepted unsupported membership %q", bad)
		}
	}
	dir := t.TempDir()
	cgroup := &memoryGuardCgroup{dir: memoryGuardFixtureDir(t, dir)}
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.max"), "1000\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.current"), "900\n")
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.stat"), "file 600\ninactive_file 500\n")
	if p := cgroup.pressure(); p.limit != 1000 || p.working != 400 {
		t.Fatalf("file-cache-adjusted pressure %+v", p)
	}
	memoryGuardWriteFixture(t, filepath.Join(dir, "memory.stat"), "inactive_file 901\n")
	if p := cgroup.pressure(); p.limit != 1000 || p.working != 0 {
		t.Fatalf("underflow in working set %+v", p)
	}
	for _, invalid := range []string{"max", "0", "-4", "invalid"} {
		memoryGuardWriteFixture(t, filepath.Join(dir, "memory.max"), invalid+"\n")
		if cgroup.pressure().limit != 0 {
			t.Fatalf("invalid limit passed: %q", invalid)
		}
	}
}

func TestMemoryGuardReceiptAndRuntime(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, pidFile)
	memoryGuardWriteFixture(t, pidPath, `{"pid":101,"start":"42"}`)
	got, ok := memoryGuardReceipt(dir, 101)
	if !ok || got.Start != "42" {
		t.Fatal("matching receipt refused")
	}
	if _, ok := memoryGuardReceipt(dir, 102); ok {
		t.Fatal("mismatched receipt accepted")
	}
	if _, err := memoryGuardOpenAbsoluteDir(""); !errors.Is(err, errMemoryGuardInput) {
		t.Fatal("empty runtime directory accepted")
	}
	link := filepath.Join(dir, "runtime")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := memoryGuardOpenAbsoluteDir(link); err == nil {
		t.Fatal("runtime symlink accepted")
	}
}

func TestMemoryGuardRuntimePath(t *testing.T) {
	readers := realMemoryGuardArmReaders(nil)
	plain := t.TempDir()
	if err := os.Chmod(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	plainFD := memoryGuardFixtureDir(t, plain)
	var fs unix.Statfs_t
	if err := unix.Fstatfs(plainFD, &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type != unix.TMPFS_MAGIC && readers.markerAbsent(plain, plainFD) {
		t.Fatal("armed on a runtime directory outside tmpfs")
	}
	tmpfs, err := os.MkdirTemp("/dev/shm", "memory-guard-runtime-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpfs) })
	visible := filepath.Join(tmpfs, "visible")
	if err := os.Mkdir(visible, 0o700); err != nil {
		t.Fatal(err)
	}
	pinned := memoryGuardFixtureDir(t, visible)
	if !readers.markerAbsent(visible, pinned) {
		t.Fatal("a matching private runtime tmpfs with no marker should allow arming")
	}
	wrongOwner := readers
	wrongOwner.uid++
	if wrongOwner.markerAbsent(visible, pinned) {
		t.Fatal("runtime tmpfs owned by another UID accepted")
	}
	if err := os.Rename(visible, filepath.Join(tmpfs, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(visible, 0o700); err != nil {
		t.Fatal(err)
	}
	if readers.markerAbsent(visible, pinned) {
		t.Fatal("a replaced visible path still authorized the pinned directory")
	}
}

func TestMemoryGuardNotice(t *testing.T) {
	dir := t.TempDir()
	proc := &memoryGuardProcFS{}
	fd := memoryGuardFixtureDir(t, dir)
	memoryGuardWriteFixture(t, filepath.Join(dir, "comm"), "MainThread\n")
	memoryGuardFixtureExe(t, dir, "/test-tools/node")
	if got := proc.displayName(fd); got != "node" {
		t.Fatalf("display name = %q, want node", got)
	}
	memoryGuardWriteFixture(t, filepath.Join(dir, "comm"), "node\n")
	memoryGuardFixtureExe(t, dir, "/test-tools/private-name")
	if got := proc.displayName(fd); got != "unknown" {
		t.Fatalf("unreviewed display name %q", got)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	const line = "[agentd] Memory guard stopped node (128 MiB anonymous resident)\n"
	for _, tui := range []bool{false, true} {
		path := filepath.Join(dir, fmt.Sprintf("log-%t", tui))
		notice, status, finish := memoryGuardNoticeWorker(path, w, tui)
		const armed = "[agentd] Memory guard armed\n"
		const disarmed = "[agentd] Memory guard disarmed: root\n"
		status(armed)
		notice(line)
		status(disarmed)
		finish()
		memoryGuardWaitLog(t, path, armed+line+disarmed)
	}
	if err := unix.SetNonblock(int(r.Fd()), true); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, len(line)*2)
	n, err := unix.Read(int(r.Fd()), raw)
	if err != nil || string(raw[:max(0, n)]) != line {
		t.Fatalf("task pane should get one line and TUI none; got %q, %v", raw[:max(0, n)], err)
	}
}

func TestMemoryGuardScanCap(t *testing.T) {
	dir := t.TempDir()
	for pid := 1; pid <= memoryGuardLeaders+1; pid++ {
		memoryGuardFakeProc(t, dir, pid, 1, "1000", "/fixture", "42", 1024)
	}
	p := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, dir), uid: 1000, cgroup: "/fixture"}
	now := func() time.Time { return time.Unix(42, 0) }
	next := make(map[int]memoryGuardProcess)
	if p.scan(t.Context(), now().Add(memoryGuardScanTime), 4*memoryGuardTestGiB, nil, next, now) {
		t.Fatal("partial inventory over the cap was usable")
	}
	if len(next) != memoryGuardLeaders {
		t.Fatalf("inventory measured %d leaders; want exactly %d", len(next), memoryGuardLeaders)
	}
}

func TestMemoryGuardInterruptedPoll(t *testing.T) {
	now := time.Unix(42, 0)
	var waits []time.Duration
	exited, err := memoryGuardPoll(99, 100*time.Millisecond, func(fds []unix.PollFd, timeout *unix.Timespec, _ *unix.Sigset_t) (int, error) {
		waits = append(waits, time.Duration(timeout.Nano()))
		if len(waits) == 1 {
			now = now.Add(30 * time.Millisecond)
			return -1, unix.EINTR
		}
		fds[0].Revents = unix.POLLIN
		return 1, nil
	}, func() time.Time { return now })
	if err != nil || !exited || !slices.Equal(waits, []time.Duration{100 * time.Millisecond, 70 * time.Millisecond}) {
		t.Fatalf("interrupted wait: exited=%t, err=%v, waits=%v", exited, err, waits)
	}
}

func TestMemoryGuardInterruptedImmediatePoll(t *testing.T) {
	calls := 0
	exited, err := memoryGuardPoll(99, 0, func(fds []unix.PollFd, timeout *unix.Timespec, _ *unix.Sigset_t) (int, error) {
		if timeout.Nano() != 0 {
			t.Fatal("a liveness probe must stay nonblocking")
		}
		calls++
		if calls == 1 {
			return -1, unix.EINTR
		}
		fds[0].Revents = unix.POLLIN
		return 1, nil
	}, time.Now)
	if err != nil || !exited || calls != 2 {
		t.Fatalf("immediate retry: exited=%t, err=%v, calls=%d", exited, err, calls)
	}
	calls = 0
	exited, err = memoryGuardPoll(99, 0, func([]unix.PollFd, *unix.Timespec, *unix.Sigset_t) (int, error) {
		calls++
		return -1, unix.EINTR
	}, time.Now)
	if err == nil || exited || calls != 3 {
		t.Fatalf("bounded immediate retry: exited=%t, err=%v, calls=%d", exited, err, calls)
	}
}

func TestMemoryGuardProcessExitDuringScan(t *testing.T) {
	dir := t.TempDir()
	path := memoryGuardFakeProc(t, dir, 101, 2, "1000", "/fixture", "42", 1024)
	p := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, dir), uid: 1000, cgroup: "/fixture"}
	ref := memoryGuardFixtureDir(t, path)
	if err := os.Remove(filepath.Join(path, "stat")); err != nil {
		t.Fatal(err)
	}
	next := make(map[int]memoryGuardProcess)
	if !p.scanProcess(101, 100, nil, next, time.Now) || len(next) != 0 {
		t.Fatal("a new process that vanished should be skipped")
	}
	prev := map[int]memoryGuardProcess{101: memoryGuardTestProc(101, 2, ref, 60, time.Now())}
	if p.scanProcess(101, 100, prev, next, time.Now) {
		t.Fatal("a vanished retained process should invalidate the scan")
	}
}

func TestMemoryGuardScansProtectedExecutables(t *testing.T) {
	dir := t.TempDir()
	claude := filepath.Join(dir, "claude")
	memoryGuardWriteFixture(t, claude, "fixture image executable")
	images := memoryGuardFixtureImages(t, dir, claude)
	p := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, dir), uid: 1000, cgroup: "/fixture", images: images}
	for _, tc := range []struct {
		pid        int
		executable string
		protected  bool
	}{
		{101, claude, true},
		{102, filepath.Join(dir, "codex"), true},
		{103, "node", false},
		{104, "missing", true},
	} {
		path := memoryGuardFakeProc(t, dir, tc.pid, 2, "1000", "/fixture", "42", 1024)
		memoryGuardFixtureExe(t, path, tc.executable)
		next := make(map[int]memoryGuardProcess)
		if !p.scanProcess(tc.pid, 2*memoryGuardMiB, nil, next, time.Now) {
			t.Fatal("qualifying-size process skipped the scan")
		}
		got, ok := next[tc.pid]
		if ok && got.ref >= 0 {
			memoryGuardClose(got.ref)
		}
		if !ok || got.protected != tc.protected {
			t.Fatalf("executable %s protected = %t, want %t", filepath.Base(tc.executable), got.protected, tc.protected)
		}
	}
}

func TestMemoryGuardNestedCLI(t *testing.T) {
	dir := t.TempDir()
	uid := strconv.Itoa(os.Geteuid())
	rootPath := memoryGuardFakeProc(t, dir, 2, os.Getpid(), uid, "/fixture", "42", 0)
	images := memoryGuardFixtureImages(t, dir, filepath.Join(rootPath, "node"))
	p := &memoryGuardProcFS{root: memoryGuardFixtureDir(t, dir), uid: uint64(os.Geteuid()), cgroup: "/fixture", images: images}
	root := memoryGuardTestProc(2, os.Getpid(), memoryGuardFixtureDir(t, rootPath), 0, time.Time{})
	for _, tc := range []struct {
		name      string
		protected bool
	}{
		{"claude", true},
		{"claude.exe", true},
		{"codex", true},
		{"codex-exec-server", true},
		{"codex (deleted)", true},
		{"codex-code-mode-host", false},
		{"renamed-copy", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pid := 3
			path := memoryGuardFakeProc(t, t.TempDir(), pid, 2, uid, "/fixture", "42", 1024)
			exe := filepath.Join(t.TempDir(), tc.name)
			memoryGuardWriteFixture(t, exe, "a distinct executable inode")
			memoryGuardFixtureExe(t, path, exe)
			fd := memoryGuardFixtureDir(t, path)
			want := memoryGuardTestProc(pid, 2, fd, 0, time.Time{})
			if p.protectedExecutable(fd) {
				t.Fatal("fixture matched an image inode")
			}
			now := time.Unix(42, 0)
			proof := p.lineage(t.Context(), root, "claude", want, now.Add(time.Second), func() time.Time { return now })
			if allowed := proof == memoryGuardLineageProven; allowed == tc.protected {
				t.Fatalf("lineage eligible = %t, want %t", allowed, !tc.protected)
			}
		})
	}
}

func TestMemoryGuardFullPane(t *testing.T) {
	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer memoryGuardClose(pipe[0])
	w := os.NewFile(uintptr(pipe[1]), "memory guard fixture pane")
	defer func() { _ = w.Close() }()
	size, err := unix.FcntlInt(uintptr(pipe[1]), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := unix.Write(pipe[1], make([]byte, size)); err != nil || n != size {
		t.Fatalf("fill pipe: %d of %d bytes, %v", n, size, err)
	}

	const line = "[agentd] Memory guard stopped unknown (112 MiB anonymous resident)\n"
	path := filepath.Join(t.TempDir(), "session.log")
	notice, _, finish := memoryGuardNoticeWorker(path, w, false)
	notice(line)
	finish()
	memoryGuardWaitLog(t, path, line)
}
