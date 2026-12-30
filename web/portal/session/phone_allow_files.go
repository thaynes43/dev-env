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
		} else {
			err = portal.ErrUnavailable
		}
		if err != nil && abandon != nil && dir != nil {
			abandon(dir)
		}
		select {
		case done <- err:
		case <-wait.Done():
			// In particular, a late O_EXCL success cannot leave an allow
			// file for an enrollment that has already failed.
			if err == nil && abandon != nil {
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
	err := a.run(ctx, func(dir *os.File) error {
		fd := int(dir.Fd())
		var stat unix.Stat_t
		if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if stat.Mode&unix.S_IFMT != unix.S_IFREG {
			return portal.ErrDenied
		}
		return unix.Faccessat(fd, name, unix.R_OK, unix.AT_EACCESS|unix.AT_SYMLINK_NOFOLLOW)
	}, nil)
	if ctx.Err() != nil {
		return portal.ErrUnavailable
	}
	if errors.Is(err, portal.ErrDenied) || errors.Is(err, unix.ENOENT) {
		return portal.ErrDenied
	}
	if err != nil {
		return portal.ErrUnavailable
	}
	return nil
}

func (a *phoneAllowFiles) create(ctx context.Context, id Handle) error {
	name := a.name(id)
	created := false
	err := a.run(ctx, func(dir *os.File) error {
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		created = true
		syncErr := unix.Fsync(fd)
		closeErr := unix.Close(fd)
		if err := errors.Join(syncErr, closeErr); err != nil {
			return err
		}
		return dir.Sync()
	}, func(dir *os.File) {
		if created {
			_ = unlinkPhoneAllowFile(dir, name)
		}
	})
	if err != nil {
		return portal.ErrUnavailable
	}
	return nil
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
	if err := a.run(ctx, func(dir *os.File) error { return unlinkPhoneAllowFile(dir, name) }, nil); err != nil {
		return portal.ErrUnavailable
	}
	return nil
}

func (a *phoneAllowFiles) prune(ctx context.Context, now time.Time) {
	_ = a.run(ctx, func(dir *os.File) error {
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if len(entry.Name()) != sha256.Size*2 || !entry.Type().IsRegular() {
				continue
			}
			if _, err := hex.DecodeString(entry.Name()); err != nil {
				continue
			}
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > phoneAllowLifetime {
				_ = unlinkPhoneAllowFile(dir, entry.Name())
			}
		}
		return nil
	}, nil)
}
