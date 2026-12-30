package session

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneAllowWait       = 250 * time.Millisecond
	phoneAllowWorkers    = 4
	phoneAllowLifetime   = 31 * 24 * time.Hour
	phoneAllowPruneBytes = 2 * 1024
)

// Each replica bounds outstanding filesystem calls, even if the mount
// stops responding and the kernel cannot cancel a call.
type phoneAllowFiles struct {
	dir         string
	key         [sha256.Size]byte
	generation  string
	workers     chan struct{}
	openDir     func(string) (*os.File, error)
	pruneMu     sync.Mutex
	pruneOffset int64
	pruneNames  []string
}

func (*phoneAllowFiles) String() string     { return "[phone allow files]" }
func (a *phoneAllowFiles) GoString() string { return a.String() }

func newPhoneAllowFiles(dir, sealingKey, generation string) *phoneAllowFiles {
	mac := hmac.New(sha256.New, []byte(sealingKey))
	_, _ = mac.Write([]byte("dev-env/approval/allow-file/v1"))
	return &phoneAllowFiles{
		dir: dir, key: [sha256.Size]byte(mac.Sum(nil)), generation: generation,
		workers: make(chan struct{}, phoneAllowWorkers), openDir: openPhoneAllowDir,
	}
}

func openPhoneAllowDir(dir string) (*os.File, error) {
	return os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
}

func (a *phoneAllowFiles) name(id Handle) string {
	mac := hmac.New(sha256.New, a.key[:])
	_, _ = mac.Write([]byte(a.generation))
	_, _ = mac.Write(id[:])
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *phoneAllowFiles) run(ctx context.Context, op func(context.Context, *os.File) error, abandon func(*os.File)) error {
	wait, cancel := context.WithTimeout(ctx, phoneAllowWait)
	defer cancel()
	select {
	case a.workers <- struct{}{}:
	case <-wait.Done():
		return portal.ErrUnavailable
	}
	if wait.Err() != nil {
		<-a.workers
		return portal.ErrUnavailable
	}
	done := make(chan error)
	go func() {
		defer func() { <-a.workers }()
		dir, err := a.openDir(a.dir)
		if err == nil {
			defer func() { _ = dir.Close() }()
			if err = wait.Err(); err == nil {
				err = op(wait, dir)
			}
		}
		if err == nil {
			err = wait.Err()
		}
		// Keep path and OS error details out of callers.
		if err != nil && !errors.Is(err, portal.ErrDenied) {
			err = portal.ErrUnavailable
		}
		if err != nil && abandon != nil && dir != nil {
			abandon(dir)
			abandon = nil
		}
		select {
		case done <- err:
		case <-wait.Done():
			// Clean up a creation whose success the caller could not receive.
			if dir != nil && abandon != nil {
				abandon(dir)
			}
		}
	}()
	select {
	case err := <-done:
		return err
	case <-wait.Done():
		return portal.ErrUnavailable
	}
}

func (a *phoneAllowFiles) check(ctx context.Context, id Handle) error {
	name := a.name(id)
	return a.run(ctx, func(_ context.Context, dir *os.File) error {
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) {
			return portal.ErrDenied
		}
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		return checkPhoneAllowFD(fd)
	}, nil)
}

func checkPhoneAllowFD(fd int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink == 0 {
		return portal.ErrDenied
	}
	return nil
}

func (a *phoneAllowFiles) create(ctx context.Context, id Handle) error {
	name := a.name(id)
	created := false
	return a.run(ctx, func(_ context.Context, dir *os.File) error {
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		created = true
		if err := errors.Join(unix.Fsync(fd), unix.Close(fd)); err != nil {
			return err
		}
		return dir.Sync()
	}, func(dir *os.File) {
		if created {
			_ = unlinkPhoneAllowFile(dir, name)
		}
	})
}

func unlinkPhoneAllowFile(dir *os.File, name string) error {
	err := unix.Unlinkat(int(dir.Fd()), name, 0)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	// An earlier attempt might have unlinked the file and failed to sync.
	return dir.Sync()
}

func (a *phoneAllowFiles) remove(ctx context.Context, id Handle) error {
	name := a.name(id)
	return a.run(ctx, func(_ context.Context, dir *os.File) error {
		return unlinkPhoneAllowFile(dir, name)
	}, nil)
}

func (a *phoneAllowFiles) prune(ctx context.Context, now time.Time) {
	_ = a.run(ctx, func(ctx context.Context, dir *os.File) error {
		if !a.pruneMu.TryLock() {
			return nil
		}
		defer a.pruneMu.Unlock()
		return a.pruneBatch(ctx, dir, now)
	}, nil)
}

func (a *phoneAllowFiles) pruneBatch(ctx context.Context, dir *os.File, now time.Time) error {
	fd := int(dir.Fd())
	if len(a.pruneNames) == 0 {
		if _, err := unix.Seek(fd, a.pruneOffset, io.SeekStart); err != nil {
			a.pruneOffset = 0
			return err
		}
		var entries [phoneAllowPruneBytes]byte
		n, err := unix.ReadDirent(fd, entries[:])
		if err != nil {
			return err
		}
		if n == 0 {
			a.pruneOffset = 0
			return nil
		}
		_, _, a.pruneNames = unix.ParseDirent(entries[:n], -1, nil)
		// After processing this batch, resume at the next directory cookie.
		a.pruneOffset, err = unix.Seek(fd, 0, io.SeekCurrent)
		if err != nil {
			a.pruneOffset = 0
		}
	}
	changed := false
	// Keep unvisited names for the next pass if the deadline interrupts us.
	for len(a.pruneNames) > 0 && ctx.Err() == nil {
		name := a.pruneNames[0]
		a.pruneNames = a.pruneNames[1:]
		if expiredPhoneAllowFile(fd, name, now) && unix.Unlinkat(fd, name, 0) == nil {
			changed = true
		}
	}
	if changed {
		return dir.Sync()
	}
	return nil
}

func expiredPhoneAllowFile(fd int, name string, now time.Time) bool {
	if len(name) != sha256.Size*2 {
		return false
	}
	if _, err := hex.DecodeString(name); err != nil {
		return false
	}
	var file unix.Stat_t
	if err := unix.Fstatat(fd, name, &file, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false
	}
	return file.Mode&unix.S_IFMT == unix.S_IFREG && now.Sub(time.Unix(file.Mtim.Unix())) > phoneAllowLifetime
}
