package agentd

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestSessionTmpCountsAllocatedBlocksOnce(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	large, small := filepath.Join(root, "large"), filepath.Join(root, "small")
	for _, path := range []string{large, small} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	full := filepath.Join(large, "full")
	tmpTestFile(t, full, 100<<10)
	tmpTestFile(t, filepath.Join(small, "file"), 8<<10)
	tmpTestFile(t, filepath.Join(outside, "outside"), 128<<10)
	sparse := filepath.Join(large, "sparse")
	tmpTestFile(t, sparse, 0)
	if err := os.Truncate(sparse, 4<<30); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(full, filepath.Join(large, "hardlink")); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(root, "symlink")
	if err := os.Symlink(outside, symlink); err != nil {
		t.Fatal(err)
	}

	largeBytes := tmpTestBlocks(t, large, full, sparse)
	smallBytes := tmpTestBlocks(t, small, filepath.Join(small, "file"))
	got := scanTmpTest(t, root, newTmpScan(100))
	if want := tmpTestBlocks(t, root, symlink) + largeBytes + smallBytes; !got.complete || got.usedBytes != want {
		t.Fatalf("scan complete=%v, used=%d, want %d", got.complete, got.usedBytes, want)
	}
	if want := [3]tmpFolder{{"large", largeBytes}, {"small", smallBytes}}; got.folders != want {
		t.Fatalf("folders = %+v, want %+v", got.folders, want)
	}
}

func TestSessionTmpSkipsOtherFilesystemsAndMissingEntries(t *testing.T) {
	root := t.TempDir()
	mount := filepath.Join(root, "mounted")
	if err := os.Mkdir(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	tmpTestFile(t, filepath.Join(mount, "below-mount"), 8<<10)
	tmpTestFile(t, filepath.Join(root, "disappearing"), 8<<10)
	keep := filepath.Join(root, "keep")
	tmpTestFile(t, keep, 4<<10)

	scan := newTmpScan(100)
	scan.statAt = func(fd int, name string, stat *unix.Stat_t, flags int) error {
		switch name {
		case "below-mount":
			t.Fatal("scan entered a different filesystem")
		case "disappearing":
			if err := unix.Unlinkat(fd, name, 0); err != nil {
				t.Fatal(err)
			}
		}
		err := unix.Fstatat(fd, name, stat, flags)
		if name == "mounted" {
			// Emulate a mount boundary without needing a privileged test.
			stat.Dev++
		}
		return err
	}
	got := scanTmpTest(t, root, scan)
	if want := tmpTestBlocks(t, root, keep); !got.complete || got.usedBytes != want || got.folders[0].name != "" {
		t.Fatalf("scan = %+v, want complete and %d bytes", got, want)
	}
}

func TestSessionTmpSkipsExistingTmpfsMount(t *testing.T) {
	// Linux already mounts /dev/shm below /dev. Use it without mounting
	// anything ourselves or counting unrelated /dev entries.
	const root, mount = "/dev", "/dev/shm"
	var parent, child unix.Stat_t
	if unix.Stat(root, &parent) != nil || unix.Stat(mount, &child) != nil || child.Dev == parent.Dev {
		t.Skip("no distinct /dev/shm mount")
	}
	marker, err := os.MkdirTemp(mount, "op251-test-")
	if err != nil {
		t.Skipf("no writable /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(marker) })
	sawMount := false
	scan := newTmpScan(1000)
	scan.statAt = func(fd int, name string, stat *unix.Stat_t, flags int) error {
		switch name {
		case "shm":
			sawMount = true
			return unix.Fstatat(fd, name, stat, flags)
		case filepath.Base(marker):
			t.Fatal("scan visited a file in the mounted filesystem")
		}
		return unix.ENOENT
	}
	if got := scanTmpTest(t, root, scan); !sawMount || !got.complete || got.usedBytes != parent.Blocks*512 {
		t.Fatalf("scan failed to skip the mount: saw it=%t, reading=%+v", sawMount, got)
	}
}

func TestSessionTmpUnreadableFolderAndEntryBoundArePartial(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "unreadable")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	file := filepath.Join(dir, "hidden")
	tmpTestFile(t, file, 8<<10)
	keep := filepath.Join(root, "keep")
	tmpTestFile(t, keep, 8<<10)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}

	scan := newTmpScan(100)
	scan.statAt = func(fd int, name string, stat *unix.Stat_t, flags int) error {
		if name == "hidden" && os.Geteuid() == 0 {
			// A root test process can open mode 000; simulate the read error.
			return unix.EACCES
		}
		return unix.Fstatat(fd, name, stat, flags)
	}
	got := scanTmpTest(t, root, scan)
	if want := tmpTestBlocks(t, root, dir, keep); got.complete || got.usedBytes != want {
		t.Fatalf("unreadable scan = %+v, want partial and %d bytes", got, want)
	}

	scan.maxEntries = 1
	stats := 0
	statAt := scan.statAt
	scan.statAt = func(fd int, name string, stat *unix.Stat_t, flags int) error {
		stats++
		return statAt(fd, name, stat, flags)
	}
	got = scanTmpTest(t, root, scan)
	if got.complete || stats != 1 || got.usedBytes >= tmpTestBlocks(t, root, dir, keep, keep) {
		t.Fatalf("bounded scan = %+v with %d entries", got, stats)
	}
}

func TestSessionTmpLimitSettings(t *testing.T) {
	for raw, want := range map[string]int64{"": 0, "0": 0, "-1": 0, "8Gi": 0, "68719476737": 0, "8589934592": 8 << 30} {
		s, err := LoadSettings(func(name string) string {
			return map[string]string{"HOME": "/home/dev", protocol.TmpLimitEnv: raw}[name]
		})
		if err != nil || s.TmpLimit != want {
			t.Fatalf("limit %q = %d, %v, want %d", raw, s.TmpLimit, err, want)
		}
	}
}

func TestDaemonStartsSessionTmpScanAndNotice(t *testing.T) {
	scrubClusterEnv(t)
	dir, err := os.MkdirTemp("/tmp", "op251-daemon-scan-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	file := filepath.Join(dir, "allocated")
	tmpTestFile(t, file, 8<<10)
	allocated := tmpTestBlocks(t, file)

	r := newDaemonRig(t, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "static"})
	r.d.Session.Mode = protocol.ModeLocal
	r.d.S.TmpLimit, r.d.S.PodUID, r.d.S.RuntimeDir = 4096, "fixture-pod", tmpNoticeRuntime(t)
	stop := r.start(t)
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool {
		st, _ := r.beats.last()
		return st.SessionTmp != nil && st.SessionTmp.LimitBytes == 4096 && st.SessionTmp.UsedBytes >= allocated
	})
	var text string
	waitFor(t, func() bool {
		text = runTmpNotice(t, r.d.S.RuntimeDir, "PostToolBatch")
		return text != ""
	})
	if !strings.Contains(text, "90% warning") {
		t.Fatalf("daemon scan did not queue the warning: %q", text)
	}
}

func TestSessionTmpDeadlineDoesNotHoldHeartbeat(t *testing.T) {
	root := t.TempDir()
	tmpTestFile(t, filepath.Join(root, "hanging"), 8<<10)
	rootBytes := tmpTestBlocks(t, root)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		release, entered := make(chan struct{}), make(chan struct{})
		defer close(release)
		scan := newTmpScan(2)
		scan.statAt = func(int, string, *unix.Stat_t, int) error {
			close(entered)
			<-release
			return unix.ENOENT
		}
		sent := make(chan protocol.Status)
		fixture := &Daemon{
			S: Settings{Home: root, StateDir: root}, R: &fakeRunner{},
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Interval: 3 * time.Second, Poll: time.Hour,
			writerRefused: true,
			Send: func(ctx context.Context, st protocol.Status) error {
				select {
				case sent <- st:
				case <-ctx.Done():
				}
				return nil
			},
		}
		started := time.Now()
		fixture.sessionTmp.start(ctx, root, 100<<10, started, 2*time.Second, scan)
		<-entered
		// A competing scan cannot replace the stalled worker.
		fixture.sessionTmp.start(ctx, root, 200<<10, started, time.Second, newTmpScan(2))
		done := make(chan error, 1)
		go func() { done <- fixture.supervise(ctx) }()
		select {
		case st := <-sent:
			if got := st.SessionTmp; got == nil || got.Complete || got.UsedBytes != rootBytes ||
				got.LimitBytes != 100<<10 || !got.ObservedAt.Equal(started) {
				t.Errorf("heartbeat missing the partial scan: %+v", got)
			}
		case <-time.After(4 * time.Second):
			t.Error("the supervisor missed its heartbeat while a scan hung")
		}
		if time.Since(started) != 3*time.Second || !fixture.sessionTmp.running.Load() {
			t.Error("heartbeat was late or the stalled worker lost its slot")
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func scanTmpTest(t *testing.T, path string, scan tmpScan) tmpSnapshot {
	t.Helper()
	p := &tmpProgress{}
	scan.walk(t.Context(), path, p)
	return p.snapshot()
}

func tmpTestFile(t *testing.T, path string, bytes int) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, bytes), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tmpTestBlocks(t *testing.T, paths ...string) int64 {
	t.Helper()
	var bytes int64
	for _, path := range paths {
		var stat unix.Stat_t
		if err := unix.Lstat(path, &stat); err != nil {
			t.Fatal(err)
		}
		bytes += stat.Blocks * 512
	}
	return bytes
}
