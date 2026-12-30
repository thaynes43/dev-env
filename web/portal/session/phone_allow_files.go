package session

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneAllowWait     = 250 * time.Millisecond
	phoneAllowWorkers  = 4
	phoneAllowLifetime = 31 * 24 * time.Hour
)

// Each replica bounds outstanding filesystem calls, even if the mount
// stops responding and the kernel cannot cancel a call.
type phoneAllowFiles struct {
	dir        string
	key        [sha256.Size]byte
	generation string
	workers    chan struct{}
	openDir    func(string) (*os.File, error)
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

func (a *phoneAllowFiles) run(ctx context.Context, op func(*os.File) error, abandon func(*os.File)) error {
	wait, cancel := context.WithTimeout(ctx, phoneAllowWait)
	defer cancel()
	if wait.Err() != nil {
		return portal.ErrUnavailable
	}
	select {
	case a.workers <- struct{}{}:
	default:
		return portal.ErrUnavailable
	}
	done := make(chan error)
	go func() {
		defer func() { <-a.workers }()
		dir, err := a.openDir(a.dir)
		if err == nil {
			defer func() { _ = dir.Close() }()
			if err = wait.Err(); err == nil {
				err = op(dir)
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
	return a.run(ctx, func(dir *os.File) error {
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
	return a.run(ctx, func(dir *os.File) error {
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
	return a.run(ctx, func(dir *os.File) error { return unlinkPhoneAllowFile(dir, name) }, nil)
}

func (a *phoneAllowFiles) prune(ctx context.Context, now time.Time) {
	_ = a.run(ctx, func(dir *os.File) error {
		files, err := dir.Readdir(-1)
		if err != nil {
			return err
		}
		for _, file := range files {
			if len(file.Name()) == sha256.Size*2 && file.Mode().IsRegular() && now.Sub(file.ModTime()) > phoneAllowLifetime {
				if _, err := hex.DecodeString(file.Name()); err == nil {
					_ = unlinkPhoneAllowFile(dir, file.Name())
				}
			}
		}
		return nil
	}, nil)
}
