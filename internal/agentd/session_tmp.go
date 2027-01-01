package agentd

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	sessionTmpEvery   = 30 * time.Second
	sessionTmpBudget  = 2 * time.Second
	sessionTmpEntries = 250_000
	sessionTmpDepth   = 128
)

type tmpFolder struct {
	name  string
	bytes int64
}

type tmpSnapshot struct {
	usedBytes int64
	complete  bool
	folders   [3]tmpFolder
}

type sessionTmpMonitor struct {
	running atomic.Bool
	reading atomic.Pointer[protocol.SessionTmp]
	notice  *claudeTmpNotices
}

func (m *sessionTmpMonitor) run(ctx context.Context, limit int64, now func() time.Time) {
	tick := time.NewTicker(sessionTmpEvery)
	defer tick.Stop()
	scan := newTmpScan(sessionTmpEntries)
	for {
		m.start(ctx, "/tmp", limit, now(), sessionTmpBudget, scan)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *sessionTmpMonitor) start(parent context.Context, path string, limit int64, now time.Time, budget time.Duration, scan tmpScan) {
	if limit <= 0 || parent.Err() != nil || !m.running.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	progress := &tmpProgress{}
	publish := sync.OnceFunc(func() {
		if parent.Err() != nil {
			return
		}
		snapshot := progress.snapshot()
		if m.notice != nil {
			m.notice.observe(snapshot, limit, now)
		}
		m.reading.Store(&protocol.SessionTmp{
			UsedBytes: snapshot.usedBytes, LimitBytes: limit, Complete: snapshot.complete, ObservedAt: now.UTC(),
		})
	})
	// Publish the lower bound even if one filesystem call has stalled. The
	// scan still owns the worker slot until that call comes back.
	stop := context.AfterFunc(ctx, publish)
	go func() {
		defer m.running.Store(false)
		defer cancel()
		scan.walk(ctx, path, progress)
		stop()
		publish()
	}()
}

// Only the walker writes progress. The deadline can read it, so keep each
// change small and make every filesystem call outside this lock.
type tmpProgress struct {
	mu      sync.Mutex
	result  tmpSnapshot
	current tmpFolder
}

func (p *tmpProgress) add(blocks int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	bytes := blocks * 512
	p.result.usedBytes += bytes
	if p.current.name != "" {
		p.current.bytes += bytes
	}
}

func (p *tmpProgress) enter(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current = tmpFolder{name: name}
}

func (p *tmpProgress) leave() {
	p.mu.Lock()
	defer p.mu.Unlock()
	rankTmpFolder(&p.result.folders, p.current)
	p.current = tmpFolder{}
}

func (p *tmpProgress) snapshot() tmpSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	got := p.result
	rankTmpFolder(&got.folders, p.current)
	return got
}

func rankTmpFolder(top *[3]tmpFolder, folder tmpFolder) {
	if folder.name == "" {
		return
	}
	for i, other := range top {
		if other.name == "" || folder.bytes > other.bytes || (folder.bytes == other.bytes && folder.name < other.name) {
			copy(top[i+1:], top[i:])
			top[i] = folder
			return
		}
	}
}

type tmpScan struct {
	maxEntries int
	statAt     func(int, string, *unix.Stat_t, int) error
}

func newTmpScan(maxEntries int) tmpScan {
	return tmpScan{maxEntries: maxEntries, statAt: unix.Fstatat}
}

type tmpWalk struct {
	ctx      context.Context
	statAt   func(int, string, *unix.Stat_t, int) error
	progress *tmpProgress
	visits   int
	dev      uint64
	links    map[uint64]struct{}
	complete bool
}

const openTmpDir = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func (s tmpScan) walk(ctx context.Context, path string, progress *tmpProgress) {
	fd, err := unix.Open(path, openTmpDir, 0)
	if err != nil {
		return
	}
	root := os.NewFile(uintptr(fd), path)
	defer func() { _ = root.Close() }()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || ctx.Err() != nil {
		return
	}
	w := tmpWalk{ctx: ctx, statAt: s.statAt, progress: progress, visits: s.maxEntries,
		dev: stat.Dev, links: make(map[uint64]struct{}), complete: true}
	w.progress.add(stat.Blocks)
	w.dir(root, fd, 0)
	progress.mu.Lock()
	progress.result.complete = w.complete && ctx.Err() == nil
	progress.mu.Unlock()
}

func (w *tmpWalk) dir(dir *os.File, fd, depth int) {
	for w.ctx.Err() == nil && w.visits > 0 {
		// Read names in batches. Looking up each entry from the open directory
		// avoids traversing a symlink if an ancestor gets replaced mid-walk.
		names, err := dir.Readdirnames(min(128, w.visits))
		for _, name := range names {
			if w.ctx.Err() != nil || w.visits == 0 {
				w.complete = false
				return
			}
			w.visits--
			w.entry(fd, name, depth)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				w.complete = false
			}
			return
		}
	}
	w.complete = false
}

func (w *tmpWalk) entry(fd int, name string, depth int) {
	var stat unix.Stat_t
	if err := w.statAt(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		w.missing(err)
		return
	}
	if w.ctx.Err() != nil || stat.Dev != w.dev {
		return
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		if stat.Nlink > 1 {
			if _, seen := w.links[stat.Ino]; seen {
				return
			}
			w.links[stat.Ino] = struct{}{}
		}
		w.progress.add(stat.Blocks)
		return
	}

	if depth == 0 {
		w.progress.enter(name)
		defer w.progress.leave()
	}
	w.progress.add(stat.Blocks)
	if depth+1 >= sessionTmpDepth {
		w.complete = false
		return
	}
	child, err := unix.Openat(fd, name, openTmpDir, 0)
	if err != nil {
		w.missing(err)
		return
	}
	dir := os.NewFile(uintptr(child), name)
	defer func() { _ = dir.Close() }()
	var opened unix.Stat_t
	if unix.Fstat(child, &opened) != nil || opened.Dev != stat.Dev || opened.Ino != stat.Ino {
		w.complete = false
		return
	}
	w.dir(dir, child, depth+1)
}

func (w *tmpWalk) missing(err error) {
	if !errors.Is(err, unix.ENOENT) {
		w.complete = false
	}
}
