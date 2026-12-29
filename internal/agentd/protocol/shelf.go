package protocol

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// What the shelf (D-67) and the operator exchange: the list of rescues on the
// shared volume, and a prune. The shelf is a pod that mounts only the shared
// volume and runs `agentd shelf`; the operator reaches it by exec.

// LogsRoot is the shared volume's directory of session logs (D-65):
// logs/<session>.log.
const LogsRoot = "logs"

// ConfinedRescueClaim is the only claim used by the confined pod's rescue mount.
const ConfinedRescueClaim = "dev-env-duet-rescue"

// ConfinedRescueDirEnv is set only in the shelf, to the root of its dedicated mount.
const ConfinedRescueDirEnv = "AGENTD_CONFINED_RESCUE_DIR"

// ShelfLockFile is the lock on the shared volume's root that a prune and a
// restore's hold take, so neither runs halfway through the other (D-67).
const ShelfLockFile = ".shelf.lock"

// MinPruneAge is the youngest age a prune may remove. A prune asked to remove
// anything younger is refused: a misread retention must not empty the shelf.
const MinPruneAge = 24 * time.Hour

// rescueName is a rescue directory's name: the report's stamp (20060102-1504),
// with -2, -3 and so on for a later rescue in the same minute (D-48).
var rescueName = regexp.MustCompile(`^[0-9]{8}-[0-9]{4}(-[0-9]+)?$`)

var confinedName = regexp.MustCompile(`^duet-[a-f0-9]{32}$`)
var confinedAttempt = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// ConfinedSessionName derives the separate name space used for shelf
// reservations. An invalid attempt gives no name.
func ConfinedSessionName(attempt string) string {
	if !confinedAttempt.MatchString(attempt) {
		return ""
	}
	return "duet-" + strings.ReplaceAll(attempt, "-", "")
}

// IsConfinedSessionName selects the shelf rules for server-generated Duet
// names, including after a Session object has been removed.
func IsConfinedSessionName(name string) bool { return confinedName.MatchString(name) }

// ValidSessionName reports whether name can be a session's: an RFC 1123 label
// of at most 63 characters.
func ValidSessionName(name string) bool {
	return len(name) > 0 && len(name) <= 63 && dnsLabel.MatchString(name)
}

// ValidRescueName reports whether name is a rescue directory's name.
func ValidRescueName(name string) bool { return rescueName.MatchString(name) }

// RescueID is a rescue's id, <session>/<name>: its directory under rescue/.
func RescueID(session, name string) string { return session + "/" + name }

// ParseRescueID splits <session>/<name> and checks both parts, so the id can
// never name a path outside rescue/.
func ParseRescueID(id string) (session, name string, err error) {
	session, name, ok := strings.Cut(id, "/")
	if !ok || !ValidSessionName(session) || !ValidRescueName(name) {
		return "", "", fmt.Errorf("rescue %q is not <session>/<stamp>, such as dev-env-1008-001530/20261008-0024", id)
	}
	return session, name, nil
}

// RescueEntry is one rescue directory, as `agentd ctl rescues` lists it.
type RescueEntry struct {
	// ID is <session>/<name>.
	ID      string `json:"id"`
	Session string `json:"session"`
	Name    string `json:"name"`
	// Dir is rescue/<session>/<name>, relative to the shared volume's root.
	Dir string `json:"dir"`
	// Confined and GoneAt describe the shelf's retention for a confined rescue.
	Confined bool       `json:"confined,omitempty"`
	GoneAt   *time.Time `json:"goneAt,omitempty"`
	// CreatedAt is the manifest's, or the directory's modification time for a
	// rescue that wrote no manifest.
	CreatedAt time.Time `json:"createdAt"`
	// ModifiedAt is the directory's modification time. A prune counts a
	// rescue's age from the later of the two.
	ModifiedAt time.Time `json:"modifiedAt"`
	// Finished: the directory holds a manifest. A directory without one is a
	// rescue that did not finish (D-48), and nothing in it can be restored.
	Finished bool `json:"finished"`
	// Manifest is the manifest as written; Error says why it could not be read.
	Manifest *RescueManifest `json:"manifest,omitempty"`
	Error    string          `json:"error,omitempty"`
	// Bytes is the size of the files in the directory.
	Bytes int64 `json:"bytes"`
}

// Age is how old the entry counts as at now: from the later of its creation
// and its last change.
func (e RescueEntry) Age(now time.Time) time.Duration {
	t := e.CreatedAt
	if e.ModifiedAt.After(t) {
		t = e.ModifiedAt
	}
	return now.Sub(t)
}

// HoldResult is what `agentd ctl hold-rescue <id>` prints. A found rescue's
// directory time is now the hold's, so a prune counts its age from the hold.
type HoldResult struct {
	Found  bool         `json:"found"`
	Rescue *RescueEntry `json:"rescue,omitempty"`
}

// rescueSnapshot matches a ref a restore puts a rescue's snapshot under: a
// rescue branch (D-10 step 1's uncommitted work and untracked files) or a stash
// entry, by full name or by the short name git also resolves.
var rescueSnapshot = regexp.MustCompile(`(^|/)rescued/(heads/rescue|agentd-rescue)/`)

// IsRescueSnapshot reports whether a base names a rescued snapshot. A session
// never branches from one (D-67): it can hold secrets, and the session's
// branch may be pushed.
func IsRescueSnapshot(ref string) bool { return rescueSnapshot.MatchString(ref) }

// RescueList is what `agentd ctl rescues` prints, newest first.
type RescueList struct {
	Rescues []RescueEntry `json:"rescues"`
	// Unrecognized are paths under rescue/ that do not fit the layout. They
	// are listed so a human sees them, and never pruned.
	Unrecognized []string `json:"unrecognized,omitempty"`
}

// PruneRequest is what the operator sends `agentd ctl prune` on stdin.
type PruneRequest struct {
	// OlderThan is the retention, a Go duration such as 720h (D-09's 30
	// days, the templates' lifecycle.bundleRetention). It must be at least
	// MinPruneAge.
	OlderThan string `json:"olderThan"`
	// Keep lists every session that still exists. Nothing of theirs is
	// removed, however old: a suspended session's archive relies on its
	// bundle, and an archived one is restored from it.
	Keep []string `json:"keep"`
	// DryRun reports what a prune would remove and removes nothing.
	DryRun bool `json:"dryRun,omitempty"`
}

// PruneReport is what `agentd ctl prune` prints.
type PruneReport struct {
	OlderThan string `json:"olderThan"`
	DryRun    bool   `json:"dryRun,omitempty"`
	// Removed are the rescue directories and logs removed (or, on a dry run,
	// that would be), relative to the shared volume's root.
	Removed []PrunedPath `json:"removed"`
	// Kept counts rescue directories and logs left in place.
	Kept int `json:"kept"`
	// Errors are paths that could not be removed, with the reason.
	Errors []string `json:"errors,omitempty"`
}

// PrunedPath is one removed rescue directory or log.
type PrunedPath struct {
	Path    string `json:"path"`
	Session string `json:"session"`
	// Age is how old it was, as a Go duration string.
	Age   string `json:"age"`
	Bytes int64  `json:"bytes"`
}

// RescueDirOf is RescueDir for an id that ParseRescueID accepted.
func RescueDirOf(id string) (string, error) {
	session, name, err := ParseRescueID(id)
	if err != nil {
		return "", err
	}
	return path.Join(RescueRoot, session, name), nil
}

// RescueVerifyVersion is the version of the document `agentd ctl
// rescue-verify` prints (DESIGN-061 section 3).
const RescueVerifyVersion = 1

// The refusals of `agentd ctl rescue-verify` (DESIGN-061 section 3). Each one
// means the rescue cannot stand for the work it saved, so a clean-up keeps
// the HOME.
const (
	// RescueVerifyBundleMissing: the rescue's directory, its manifest or a
	// bundle the manifest names is not on the shared volume, or is not a
	// regular file.
	RescueVerifyBundleMissing = "bundle_missing"
	// RescueVerifyBundleMismatch: the manifest cannot be trusted (unreadable,
	// not JSON, another version, incomplete, naming another session or
	// directory, or a bundle outside its directory), or a bundle's size or
	// SHA-256 differs from what the manifest says.
	RescueVerifyBundleMismatch = "bundle_mismatch"
)

// RescueVerifyResult is what `agentd ctl rescue-verify [--id
// <session>/<stamp>]` prints in the shelf: the shared volume's free and total
// bytes, and with --id the rescue's manifest digest and its bundles,
// re-hashed. OK is false only on a refusal, which then names one of the
// RescueVerify codes. On a refusal, manifestSHA256, bundles and bytes are
// what was read before it, for a person; they prove nothing.
type RescueVerifyResult struct {
	Version int `json:"version"`
	// ID is the rescue checked, <session>/<stamp>; empty without --id.
	ID string `json:"id,omitempty"`
	// Manifest is rescue/<session>/<stamp>/manifest.json.
	Manifest string `json:"manifest,omitempty"`
	// ManifestSHA256 is the SHA-256 of the manifest's bytes as read once:
	// the same bytes were parsed and their bundles re-hashed.
	ManifestSHA256 string `json:"manifestSHA256,omitempty"`
	// Bundles counts the bundle files the manifest names; Bytes is their
	// total size.
	Bundles int   `json:"bundles"`
	Bytes   int64 `json:"bytes"`
	OK      bool  `json:"ok"`
	// Refusal is RescueVerifyBundleMissing or RescueVerifyBundleMismatch.
	Refusal string `json:"refusal,omitempty"`
	// Detail says which file and why, for a person.
	Detail string `json:"detail,omitempty"`
	// SharedFreeBytes is what an unprivileged writer may still use on the
	// shared volume (statfs Bavail), and SharedTotalBytes its size.
	SharedFreeBytes  int64 `json:"sharedFreeBytes"`
	SharedTotalBytes int64 `json:"sharedTotalBytes"`
}

// DropLogResult is what `agentd ctl drop-log` prints in a hold pod
// (DESIGN-061 section 3): the session's own log copy on the shared volume,
// logs/<session>.log, and whether this call removed it.
type DropLogResult struct {
	Session string `json:"session"`
	// Path is logs/<session>.log, relative to the shared volume's root.
	Path string `json:"path"`
	// Removed is set when the file was there and this call removed it; an
	// absent copy is not an error.
	Removed bool `json:"removed"`
	// Bytes is the removed file's size; 0 when nothing was removed.
	Bytes int64 `json:"bytes"`
}

// RescueDirectoryReservation is returned by the dedicated shelf after trying
// to create one session directory. An occupied path is never overwritten.
type RescueDirectoryReservation struct {
	Session string `json:"session"`
	Created bool   `json:"created"`
}

// ConfinedPruneRequest is the shelf's two-pass prune. A nil Candidates
// observes and records absences. A non-nil slice allows removal after the
// operator has taken a fresh Keep list.
type ConfinedPruneRequest struct {
	PruneRequest
	Candidates []ConfinedPruneCandidate `json:"candidates"`
}

// ConfinedPruneCandidate identifies the directory and the shelf's own record.
type ConfinedPruneCandidate struct {
	Session string    `json:"session"`
	Inode   uint64    `json:"inode"`
	GoneAt  time.Time `json:"goneAt"`
}

type ConfinedPruneReport struct {
	PruneReport
	Candidates []ConfinedPruneCandidate `json:"candidates,omitempty"`
}
