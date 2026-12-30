package session

import (
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

var phoneConfigFiles = map[string]struct{}{
	"config.json": {}, "issuer-ca.crt": {}, "operator-ca.crt": {}, "db-ca.crt": {},
	"tls.crt": {}, "tls.key": {}, "oidc-secret": {}, "operator-token": {},
	"db-password": {}, "phone-key": {}, "phone-generation": {},
}

// Kubelet's AtomicWriter publishes a relative ..data link to a timestamp
// directory. Each visible key links to ..data/<key>.
var phoneProjectionDir = regexp.MustCompile(`^\.\.\d{4}_\d{2}_\d{2}_\d{2}_\d{2}_\d{2}\.\d{1,10}$`)

type phoneConfigMount struct {
	root      string
	projected bool
}

func loadPhoneConfigMount(root string) (phoneConfigMount, string, error) {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return phoneConfigMount{}, "", errPhoneRuntime
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return phoneConfigMount{}, "", errPhoneRuntime
	}
	m := phoneConfigMount{root: root}
	for _, entry := range entries {
		if entry.Name() == "..data" {
			m.projected = true
			break
		}
	}
	dataDir, err := m.dataDir()
	if err != nil {
		return phoneConfigMount{}, "", err
	}
	if m.projected {
		if len(entries) != len(phoneConfigFiles)+2 {
			return phoneConfigMount{}, "", errPhoneRuntime
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == "..data" || name == filepath.Base(dataDir) {
				continue
			}
			target, err := os.Readlink(filepath.Join(root, name))
			if _, allowed := phoneConfigFiles[name]; !allowed || err != nil || target != "..data/"+name {
				return phoneConfigMount{}, "", errPhoneRuntime
			}
		}
		entries, err = os.ReadDir(dataDir)
		if err != nil {
			return phoneConfigMount{}, "", errPhoneRuntime
		}
	}
	if len(entries) != len(phoneConfigFiles) {
		return phoneConfigMount{}, "", errPhoneRuntime
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if _, allowed := phoneConfigFiles[entry.Name()]; !allowed || err != nil || !phoneConfigRegular(info) {
			return phoneConfigMount{}, "", errPhoneRuntime
		}
	}
	return m, dataDir, nil
}

func (m phoneConfigMount) dataDir() (string, error) {
	if !m.projected {
		return m.root, nil
	}
	target, err := os.Readlink(filepath.Join(m.root, "..data"))
	if err != nil || !phoneProjectionDir.MatchString(target) {
		return "", errPhoneRuntime
	}
	dir := filepath.Join(m.root, target)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return "", errPhoneRuntime
	}
	return dir, nil
}

func (m phoneConfigMount) operatorTokenPath() (string, error) {
	if m.projected {
		link, err := os.Readlink(filepath.Join(m.root, "operator-token"))
		if err != nil || link != "..data/operator-token" {
			return "", errPhoneRuntime
		}
	}
	dir, err := m.dataDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "operator-token")
	info, err := os.Lstat(path)
	if err != nil || !phoneConfigRegular(info) {
		return "", errPhoneRuntime
	}
	return path, nil
}

func phoneConfigRegular(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && ok && stat.Nlink == 1
}
