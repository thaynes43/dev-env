package agentd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// Shared, read-only rescue checks. The history export guard scans this file
// along with its other readers.
// sessionRescueMounted verifies the durable mount before bundle creation or
// export. In a confined pod the parent is emptyDir, so checking only that
// parent would accept a bundle that disappears when kubelet deletes the pod.
func sessionRescueMounted(s Settings, session string) error {
	if s.Getenv == nil || s.Getenv(protocol.ConfinedEnv) != "true" {
		return sharedIsMounted(s.SharedDir, s.Home)
	}
	if !protocol.ValidSessionName(session) {
		return errors.New("invalid session rescue directory")
	}
	root := filepath.Join(s.SharedDir, protocol.RescueRoot)
	dir := filepath.Join(root, session)
	for _, p := range []string{root, dir} {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() {
			return errors.New("the confined session's rescue directory is not mounted")
		}
	}
	if err := sharedIsMounted(dir, s.SharedDir); err != nil {
		return fmt.Errorf("the confined session's rescue directory is not mounted: %w", err)
	}
	return nil
}

// Only regular single-link files are read. openHistoryFile walks from the
// trusted mount through directory descriptors and never follows a link below it.
func readConfinedManifest(shared, session, stamp string) (protocol.RescueManifest, []byte, error) {
	var manifest protocol.RescueManifest
	rel := protocol.RescueDir(session, stamp)
	f, info, err := openHistoryFile(shared, filepath.Join(shared, filepath.FromSlash(rel), protocol.ManifestFile))
	if err != nil {
		return manifest, nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxConfinedManifestSize {
		return manifest, nil, errTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfinedManifestSize+1))
	if err != nil {
		return manifest, nil, err
	}
	if len(raw) > maxConfinedManifestSize {
		return manifest, nil, errTooLarge
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return manifest, nil, errors.New("invalid confined rescue manifest")
	}
	if manifest.Version != protocol.ManifestVersion || manifest.Session != session || manifest.Dir != rel ||
		!protocol.ValidRescueName(manifest.Stamp) ||
		(stamp != manifest.Stamp && !strings.HasPrefix(stamp, manifest.Stamp+"-")) ||
		len(manifest.Repos) >= protocol.MaxHistoryGitFiles ||
		manifest.Complete && (len(manifest.Repos) == 0 || len(manifest.Refused) != 0) {
		return manifest, nil, errors.New("confined rescue manifest has an invalid session, directory or repository set")
	}
	seen := map[string]bool{}
	var total int64
	saved := manifest.Repos[:0]
	for _, repo := range manifest.Repos {
		b := repo.Bundle
		name := path.Base(b.File)
		validPath := b.File == path.Join(rel, name) && name != protocol.ManifestFile && protocol.ValidHistoryGitFileName(name)
		// Older incomplete manifests included the details of failed writes
		// as bundle records. Keep the refusal and list only the saved files.
		if !manifest.Complete && !b.Verified && b.Error != "" && (b.File == "" || validPath) {
			manifest.Refused = append(manifest.Refused, repo.Path+": "+b.Error)
			continue
		}
		if !validPath || !b.Verified || b.Error != "" || seen[b.File] || b.Size < 0 ||
			b.Size > historyBounds.totalBytes-total || !protocol.ValidSHA256(b.SHA256) {
			return manifest, nil, errors.New("confined rescue manifest has an invalid bundle reference")
		}
		saved = append(saved, repo)
		seen[b.File] = true
		total += b.Size
	}
	manifest.Repos = saved
	return manifest, raw, nil
}

func boundedRescueNames(dir *os.File, limit int) ([]string, error) {
	names, err := dir.Readdirnames(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > limit {
		return nil, errConfinedEntries
	}
	return names, nil
}

func openConfinedRescueFile(shared, abs string, limit int64) (*os.File, fs.FileInfo, error) {
	f, info, err := openHistoryFile(shared, abs)
	if err != nil {
		return nil, nil, err
	}
	if info.Size() > limit {
		_ = f.Close()
		return nil, nil, errTooLarge
	}
	return f, info, nil
}

func hashConfinedRescueFile(shared, abs string, limit int64) (fs.FileInfo, string, error) {
	f, info, err := openConfinedRescueFile(shared, abs, limit)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, info.Size()+1))
	if err != nil {
		return nil, "", err
	}
	if n != info.Size() {
		return nil, "", errors.New("confined rescue file changed while it was read")
	}
	return info, hex.EncodeToString(hash.Sum(nil)), nil
}
