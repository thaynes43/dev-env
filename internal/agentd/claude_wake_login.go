package agentd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

var errClaudeWakeBusy = errors.New("claude wake state is busy")

// Keep the claim lock on its own inode so the verdict can be replaced or
// withdrawn atomically without creating another lock.
const claudeWakeLockFile = "claude-wake.lock"

func lockClaudeWakeState(stateDir string, create bool) (*os.File, error) {
	return lockClaudeState(stateDir, claudeWakeLockFile, create)
}

func lockClaudeState(stateDir, name string, create bool) (*os.File, error) {
	if err := noSymlinkComponents(stateDir); err != nil {
		return nil, err
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(filepath.Join(stateDir, name), flags, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		_ = file.Close()
		return nil, errors.New("invalid Claude wake lock file")
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errClaudeWakeBusy
		}
		return nil, err
	}
	return file, nil
}

func readClaudeWakeLogin(stateDir string) (claudeWakeLogin, error) {
	var login claudeWakeLogin
	if err := readClaudeWakeJSON(stateDir, claudeWakeLoginFile, &login); err != nil {
		return claudeWakeLogin{}, err
	}
	if login.Version != 1 || login.Generation == 0 ||
		(login.Ready && (login.ConfirmedAt.IsZero() || login.WrittenAt.After(login.ConfirmedAt))) {
		return claudeWakeLogin{}, errors.New("invalid Claude wake login")
	}
	return login, nil
}

// The projection advances its own receipt before it changes credentials.
// This fences an older verdict while agentd is applying the next generation.
func currentClaudeWakeLogin(stateDir string, login claudeWakeLogin) bool {
	current, err := readClaudeWakeLogin(stateDir)
	if err != nil || current != login {
		return false
	}
	var receipt claudeReceipt
	return readClaudeWakeJSON(stateDir, "claude-access-generation.json", &receipt) == nil &&
		receipt.Generation == login.Generation
}

func (d *Daemon) applyClaudeAccessForWake() error {
	return d.applyClaudeAccessWithWriter(writeClaudePrivateAtomic)
}

func (d *Daemon) applyClaudeAccessWithWriter(writeCredentials func(string, []byte) error) error {
	observed := false
	syncErr := applyClaudeProjection(d.S, d.now(), d.now, writeCredentials, func(applied claudeProjectionApplication) {
		observed = true
		d.pollClaudeHold(applied)
	})
	if !observed {
		d.pollClaudeHold(claudeProjectionApplication{})
	}
	held := d.publishClaudeWakeLogin(syncErr == nil) != nil
	if held {
		// The projection receipt can still match a stale verdict for this generation.
		if noSymlinkComponents(d.S.StateDir) == nil {
			_ = os.Remove(d.S.statePath(claudeWakeLoginFile))
		}
		if !d.claudeWakePublicationHeld && d.Log != nil {
			d.Log.Warn("Claude wake is held because the login verdict could not be published")
		}
	}
	d.claudeWakePublicationHeld = held
	return syncErr
}

func (d *Daemon) publishClaudeWakeLogin(applied bool) error {
	previous, _ := readClaudeWakeLogin(d.S.StateDir)
	login := d.claudeWakeAppliedLogin(previous, applied)
	if login == previous {
		return nil
	}
	lock, err := lockClaudeWakeState(d.S.StateDir, true)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	path := d.S.statePath(claudeWakeLoginFile)
	if login.Generation == 0 {
		return os.Remove(path)
	}
	raw, err := json.Marshal(login)
	if err != nil {
		return err
	}
	return writeClaudePrivateAtomic(path, raw)
}

func (d *Daemon) claudeWakeAppliedLogin(previous claudeWakeLogin, applied bool) claudeWakeLogin {
	var receipt claudeReceipt
	if readClaudeWakeJSON(d.S.StateDir, "claude-access-generation.json", &receipt) != nil || receipt.Generation == 0 {
		return claudeWakeLogin{}
	}
	history, _, _ := readClaudeAuthHistory(d.S)
	var generation claudeAuthGeneration
	for _, g := range history.Generations {
		if g.AppliedGeneration == receipt.Generation {
			generation = g
			break
		}
	}
	verdict, account := accountVerdictFor(d.S, receipt.Generation)
	login := claudeWakeLogin{
		Version: 1, Generation: receipt.Generation,
		WrittenAt: generation.CredentialWrittenAt.UTC(), ConfirmedAt: generation.ConfirmedAt.UTC(),
		AccountChange: account.Changed,
		Ready:         applied && verdict == accountOK && !generation.ConfirmedAt.IsZero(),
	}
	if account.Changed != 0 {
		if previous.AccountChange == account.Changed {
			login.AccountSince = previous.AccountSince
		}
		if login.AccountSince.IsZero() {
			for _, g := range history.Generations {
				if g.AppliedGeneration >= account.Changed {
					login.AccountSince = g.ConfirmedAt.UTC()
					break
				}
			}
		}
	}
	rejection := lookupRejection(d.S, d.now())
	login.Rejected = generation.RejectionCount > 0 || rejection.kind != rejectionNone ||
		(d.unpersisted != nil && d.unpersisted.Generation == receipt.Generation)
	legacy, err := readLegacyClaudeContinue(d.S.StateDir, receipt.Generation)
	if err != nil {
		login.Ready = false
	}
	login.LegacyGeneration, login.LegacyThrough = legacy.Generation, legacy.Through
	return login
}

func (s claudeWakeLogin) report(turn lastTurn, now time.Time) claudeWakeReport {
	switch {
	case !turn.At.IsZero() && !now.Before(turn.At.Add(claudeWakeLimit)):
		return wakeExpired
	case !conversationIDPattern.MatchString(turn.ID) || turn.At.IsZero() ||
		turn.At.After(now):
		return wakeOwner
	case s.AccountChange != 0 && (s.AccountChange >= s.Generation || s.AccountSince.IsZero() ||
		!turn.RequestAt.After(s.AccountSince)):
		return wakeOwner
	case s.LegacyGeneration >= s.Generation || (!s.LegacyThrough.IsZero() && !turn.RequestAt.After(s.LegacyThrough)):
		return wakeOwner
	case s.Ready && attributeClaudeRejection(s.WrittenAt, turn, now) == claudeRejectionUnknown:
		return wakeOwner
	case s.Rejected || attributeClaudeRejection(s.WrittenAt, turn, now) == claudeRejectionCurrent:
		return wakeNextLogin
	default:
		return 0
	}
}

func (s claudeWakeLogin) permits(turn lastTurn, now time.Time) bool {
	return s.Ready && s.report(turn, now) == 0 &&
		attributeClaudeRejection(s.WrittenAt, turn, now) == claudeRejectionOlder
}

// A receipt left by an older image may describe an already delivered retry.
// It is read-only and has no transcript key. Fence a request that might have
// preceded that delivery, even if its failure was recorded after the receipt.
const legacyClaudeContinueFile = "claude-continue.json"

type legacyClaudeContinueFence struct {
	Generation uint64
	Through    time.Time
}

func readLegacyClaudeContinue(stateDir string, applied uint64) (legacyClaudeContinueFence, error) {
	var legacy struct {
		Generation  uint64    `json:"generation"`
		Outcome     string    `json:"outcome"`
		EvaluatedAt time.Time `json:"evaluatedAt"`
	}
	raw, err := regularPrivateBytes(filepath.Join(stateDir, legacyClaudeContinueFile), 4<<10)
	if errors.Is(err, os.ErrNotExist) {
		return legacyClaudeContinueFence{}, nil
	}
	if err != nil || codexauth.DecodeStrict(raw, &legacy) != nil ||
		legacy.Generation == 0 || legacy.Generation > applied || legacy.EvaluatedAt.IsZero() {
		return legacyClaudeContinueFence{}, errors.New("invalid legacy Claude continue receipt")
	}
	switch legacy.Outcome {
	case "skipped":
		return legacyClaudeContinueFence{Generation: legacy.Generation}, nil
	case "waiting":
		return legacyClaudeContinueFence{Through: legacy.EvaluatedAt.Add(rejectionSkew).UTC()}, nil
	case "sending", "sent", "account-changed":
		return legacyClaudeContinueFence{Generation: legacy.Generation, Through: legacy.EvaluatedAt.Add(rejectionSkew).UTC()}, nil
	default:
		return legacyClaudeContinueFence{}, errors.New("invalid legacy Claude continue outcome")
	}
}
