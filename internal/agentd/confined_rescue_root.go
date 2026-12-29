package agentd

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

var errConfinedRescueNotMounted = errors.New("the confined rescue claim " + protocol.ConfinedRescueClaim + " is not mounted in the shelf")

func confinedShelfRoot(s Settings) (string, error) {
	root := filepath.Clean(s.ConfinedRescueDir)
	rel, err := filepath.Rel(s.SharedDir, root)
	inside, insideErr := filepath.Rel(root, s.SharedDir)
	if err != nil || insideErr != nil || !filepath.IsAbs(root) || root == "/" ||
		filepath.IsLocal(rel) || filepath.IsLocal(inside) ||
		(s.Getenv != nil && s.Getenv(protocol.ConfinedEnv) == "true") ||
		confinedMountCheck(root, s.SharedDir) != nil {
		return "", errConfinedRescueNotMounted
	}
	return root, nil
}

// Compare mount IDs, not device numbers: network filesystems may use the
// same device for several separately mounted claims.
var confinedMountCheck = func(root, ordinary string) error {
	dir, err := openBeneath("/", root, historyDirFlags)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	var mount, parent, shared unix.Statx_t
	if err := unix.Statx(int(dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &mount); err != nil {
		return err
	}
	for _, check := range []struct {
		path string
		stat *unix.Statx_t
	}{{filepath.Dir(root), &parent}, {ordinary, &shared}} {
		if err := unix.Statx(unix.AT_FDCWD, check.path, 0, unix.STATX_MNT_ID, check.stat); err != nil {
			return err
		}
		if check.stat.Mask&unix.STATX_MNT_ID == 0 || mount.Mnt_id == check.stat.Mnt_id {
			return errConfinedRescueNotMounted
		}
	}
	if mount.Mask&unix.STATX_MNT_ID == 0 {
		return errConfinedRescueNotMounted
	}
	return nil
}

// Old ordinary sessions could use the reserved spelling before C3. A
// reservation never claims such a name while its ordinary rescue exists.
func legacyOrdinaryRescue(s Settings, name string) (bool, error) {
	_, err := os.Lstat(filepath.Join(s.SharedDir, protocol.RescueRoot, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// A confined shelf command selects the dedicated claim once. A failed read
// never retries on the other claim.
func confinedShelfSettings(s Settings, session string) (Settings, error) {
	if !protocol.IsConfinedSessionName(session) {
		return s, errors.New("invalid confined rescue session name")
	}
	root, err := confinedShelfRoot(s)
	if err == nil {
		s.SharedDir = root
	}
	return s, err
}
