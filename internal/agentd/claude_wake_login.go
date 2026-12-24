package agentd

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

var errClaudeWakeBusy = errors.New("claude wake state is busy")

// The login file is also the lock inode. Agentd clears its verdict before
// applying the projection and publishes a complete verdict under the same
// lock. A hook cannot claim through a failed write or an interrupted sync.
func openClaudeWakeLogin(stateDir string, create bool) (*os.File, error) {
	if err := noSymlinkComponents(stateDir); err != nil {
		return nil, err
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(filepath.Join(stateDir, claudeWakeLoginFile), flags, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		_ = file.Close()
		return nil, errors.New("invalid Claude wake login file")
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

func readClaudeWakeLogin(file *os.File) (claudeWakeLogin, error) {
	var login claudeWakeLogin
	raw, err := io.ReadAll(io.LimitReader(file, claudeWakeStateSize+1))
	if err != nil || len(raw) > claudeWakeStateSize || codexauth.DecodeStrict(raw, &login) != nil ||
		login.Version != 1 || login.Generation == 0 ||
		(login.Ready && (login.ConfirmedAt.IsZero() || login.WrittenAt.After(login.ConfirmedAt))) {
		return claudeWakeLogin{}, errors.New("invalid Claude wake login")
	}
	return login, nil
}

func writeClaudeWakeLogin(file *os.File, login claudeWakeLogin) error {
	raw, err := json.Marshal(login)
	if err != nil {
		return err
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	_, err = file.WriteAt(raw, 0)
	return err
}

func (d *Daemon) applyClaudeAccessForWake() error {
	return d.applyClaudeAccessWithWriter(writeClaudePrivateAtomic)
}

func (d *Daemon) applyClaudeAccessWithWriter(writeCredentials func(string, []byte) error) error {
	syncProjection := func() error {
		return syncClaudeAccess(d.S, d.now(), d.now, writeCredentials)
	}
	file, err := openClaudeWakeLogin(d.S.StateDir, true)
	if errors.Is(err, errClaudeWakeBusy) {
		// A hook is finishing its claim. Try again on the next poll.
		return err
	}
	if err != nil {
		// Wake state is optional. A hook must open this same private file
		// for writing and hold its lock before it can claim.
		return syncProjection()
	}
	defer func() { _ = file.Close() }()
	previous, _ := readClaudeWakeLogin(file)
	if err := file.Truncate(0); err != nil {
		// An unusable wake file is fenced off while projection still proceeds.
		if removeErr := os.Remove(file.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return ErrClaudeAccess
		}
		return syncProjection()
	}
	syncErr := syncProjection()
	login := d.claudeWakeAppliedLogin(previous, syncErr == nil)
	if login.Generation != 0 {
		if err := writeClaudeWakeLogin(file, login); err != nil && d.Log != nil {
			d.Log.Warn("Claude wake login state could not be written")
		}
	}
	return syncErr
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
