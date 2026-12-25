package agentd

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	claudeHoldFile      = "claude-hold.json"
	claudeHoldClaimFile = "claude-hold-claim.json"
	claudeHoldLockFile  = "claude-hold.lock"
	claudeRefreshAhead  = 2*time.Hour + 40*time.Minute
	claudeHoldLead      = 15 * time.Second
	claudeHoldAfterDue  = 180 * time.Second
)

type claudeLoginHold struct {
	Version    int           `json:"version"`
	Launch     string        `json:"launch"`
	Boot       string        `json:"boot"`
	Generation uint64        `json:"generation"`
	End        time.Duration `json:"endBootNs"`
}

type claudeHoldClaim struct {
	Version    int     `json:"version"`
	Generation *uint64 `json:"generation"`
	Closed     bool    `json:"closed,omitempty"`
}

type claudeHoldClaimWriter func(Settings, uint64, bool) error

type claudeHoldUpdate struct {
	generation, writtenThrough uint64
	expiresAt, now             time.Time
	elapsed                    time.Duration
	clockOK                    bool
}

// The projection path hands off only validated generation metadata. The
// worker serializes its own claim and publication without holding up the
// credentials writer, the wake verdict or launch.
type claudeHoldMonitor struct {
	boot           string
	uncertainEmpty atomic.Bool
	latest         atomic.Pointer[claudeHoldUpdate]
	lastOutcome    atomic.Pointer[protocol.ClaudeLoginHold]
	busy           atomic.Bool
	elapsed        func() (time.Duration, error)

	// Only the reconciliation worker uses these fields.
	active   claudeLoginHold
	opened   time.Duration
	late     bool
	seen     uint64
	reported uint64
	repair   uint64
}

func claudeHoldPath(runtimeDir string) string {
	if !filepath.IsAbs(runtimeDir) {
		return ""
	}
	return filepath.Join(runtimeDir, claudeHoldFile)
}

func (h *claudeHoldMonitor) start(s Settings, boot string) {
	if path := claudeHoldPath(s.RuntimeDir); path != "" {
		err := noSymlinkComponents(s.RuntimeDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
		// Render creates the runtime directory on a fresh pod. A restart
		// with an existing directory removes the hold before render runs.
		_ = os.Remove(path)
		h.boot = boot
	}
}

func claudeHoldRuntimeReady(dir string) bool {
	if !filepath.IsAbs(dir) || noSymlinkComponents(dir) != nil {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir() && unix.Access(dir, unix.W_OK|unix.X_OK) == nil
}

// Render can create the directory after startup cleanup. If that still leaves
// no usable directory, report once at boot and leave the scheduler off.
func (h *claudeHoldMonitor) checkRuntime(s Settings, log *slog.Logger) {
	if h.boot != "" && claudeHoldRuntimeReady(s.RuntimeDir) {
		return
	}
	h.boot = ""
	if log != nil {
		log.Info("Claude login hold is off for this boot", "reason", "runtime directory unavailable")
	}
}

// Only the first-launch path can create the empty claim. It does so before
// launch.json. An existing claim, even an invalid one, stays for recovery.
func (h *claudeHoldMonitor) initialize(s Settings) {
	if h.boot == "" {
		return
	}
	for _, name := range []string{launchFile, resumeFile, claudeWakeLaunchFile} {
		if _, err := os.Lstat(s.statePath(name)); !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	err := writeFileOnce(s.statePath(claudeHoldClaimFile), []byte(`{"version":1,"generation":0}`), 0o600)
	h.uncertainEmpty.Store(err != nil && !errors.Is(err, os.ErrExist))
}

func claudeKernelBoot() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func claudeBootElapsed() (time.Duration, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return 0, err
	}
	return time.Duration(now.Nano()), nil
}

func (h *claudeHoldMonitor) bootElapsed() (time.Duration, error) {
	if h.elapsed != nil {
		return h.elapsed()
	}
	return claudeBootElapsed()
}

func (d *Daemon) pollClaudeHold(applied claudeProjectionApplication) {
	h := &d.claudeHold
	if h.boot == "" {
		return
	}
	var next claudeHoldUpdate
	if previous := h.latest.Load(); previous != nil {
		next = *previous
	}
	if applied.Generation >= next.generation && applied.Generation != 0 {
		next.generation, next.expiresAt = applied.Generation, applied.ExpiresAt
		if applied.Written {
			next.writtenThrough = applied.Generation
		}
	}
	if next.generation == 0 {
		return
	}
	next.now = d.now().UTC()
	elapsed, err := h.bootElapsed()
	next.elapsed, next.clockOK = elapsed, err == nil
	h.latest.Store(&next)
	if h.busy.CompareAndSwap(false, true) {
		go h.run(d.S, d.Log)
	}
}

func (h *claudeHoldMonitor) run(s Settings, log *slog.Logger) {
	for {
		update := h.latest.Load()
		h.reconcile(s, log, update, saveClaudeHoldClaim)
		h.busy.Store(false)
		if h.latest.Load() == update || !h.busy.CompareAndSwap(false, true) {
			return
		}
	}
}

func (h *claudeHoldMonitor) reconcile(s Settings, log *slog.Logger, u *claudeHoldUpdate, writeClaim claudeHoldClaimWriter) {
	path := claudeHoldPath(s.RuntimeDir)
	if h.active.Generation != 0 {
		outcome := ""
		switch {
		case !u.clockOK:
			outcome = "clock unavailable"
		case u.elapsed >= h.active.End:
			outcome = "reached limit"
		case u.writtenThrough > h.active.Generation:
			outcome = "released after credentials write"
		}
		if outcome == "" {
			return
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return // The waiter's fixed deadline still applies.
		}
		// Release the waiters before saving the terminal marker.
		closeClaudeHoldClaim(s, h.active.Generation, writeClaim)
		duration := max(0, min(u.elapsed, h.active.End)-h.opened)
		h.report(log, u.now, h.active.Generation, outcome, duration, h.late)
		h.active = claudeLoginHold{}
	}
	if h.seen != 0 && h.seen < u.generation {
		h.report(log, u.now, h.seen, "superseded before hold", 0, false)
	}
	h.seen = u.generation
	if u.generation <= h.reported && h.repair != u.generation {
		return
	}
	// A loss is repaired only after the first launch is recorded. This
	// leaves the first-launch writer the chance to establish an empty claim.
	if _, err := os.Lstat(s.statePath(launchFile)); errors.Is(err, os.ErrNotExist) {
		return
	}

	due := u.expiresAt.Add(-claudeRefreshAhead)
	end := due.Add(claudeHoldAfterDue)
	lock, err := lockClaudeState(s.StateDir, claudeHoldLockFile, true)
	if err != nil {
		if !u.now.Before(end) {
			h.report(log, u.now, u.generation, "claim state unavailable", 0, false)
		}
		return
	}
	defer func() { _ = lock.Close() }()
	var claim claudeHoldClaim
	err = readClaudeWakeJSON(s.StateDir, claudeHoldClaimFile, &claim)
	if err != nil || claim.Version != 1 || claim.Generation == nil ||
		(*claim.Generation == 0 && h.uncertainEmpty.Load()) || h.repair == u.generation {
		outcome := "claim lost; generation skipped"
		if writeClaim(s, u.generation, true) != nil {
			outcome = "lost claim could not be saved"
			h.repair = u.generation
		} else {
			h.repair = 0
		}
		h.report(log, u.now, u.generation, outcome, 0, false)
		return
	}
	if *claim.Generation >= u.generation {
		// A restart cannot spend this generation again. A pending claim
		// explains a hold whose terminal outcome was interrupted.
		if *claim.Generation == u.generation && !claim.Closed {
			_ = writeClaim(s, u.generation, true)
			h.report(log, u.now, u.generation, "claim already used before agentd restart", 0, false)
		} else {
			h.reported = u.generation
		}
		return
	}
	switch {
	case !u.now.Before(end):
		h.report(log, u.now, u.generation, "window passed", 0, false)
		return
	case u.now.Before(due.Add(-claudeHoldLead)):
		return
	case !u.clockOK:
		h.report(log, u.now, u.generation, "clock unavailable", 0, false)
		return
	}
	launch, ok := h.currentLaunch(s)
	if !ok {
		return
	}
	if claudeHoldHooksDisabled(launch) {
		h.report(log, u.now, u.generation, "hooks disabled", 0, false)
		return
	}
	boot := claudeKernelBoot()
	if boot == "" {
		h.report(log, u.now, u.generation, "boot identity unavailable", 0, false)
		return
	}
	hold := claudeLoginHold{1, launch.ID, boot, u.generation, u.elapsed + end.Sub(u.now)}
	if writeClaim(s, hold.Generation, false) != nil {
		h.report(log, u.now, u.generation, "claim could not be saved", 0, false)
		return
	}

	// The durable save can take time. Keep the original deadline and recheck
	// the launch and applied generation before making the hold visible.
	elapsed, err := h.bootElapsed()
	current, ok := h.currentLaunch(s)
	if !ok || current != launch || h.latest.Load().generation != hold.Generation {
		_ = writeClaim(s, hold.Generation, true)
		h.report(log, u.now, u.generation, "launch or login changed before publication", 0, false)
		return
	}
	if err != nil || elapsed >= hold.End {
		_ = writeClaim(s, hold.Generation, true)
		h.report(log, u.now, u.generation, "window ended before publication", 0, false)
		return
	}
	if err := writeJSONFile(path, hold); err != nil {
		_ = writeClaim(s, hold.Generation, true)
		h.report(log, u.now, u.generation, "hold could not be published", 0, false)
		return
	}
	h.active, h.opened = hold, elapsed
	h.late = u.now.Add(elapsed - u.elapsed).After(due)
}

func claudeHoldHooksDisabled(launch claudeWakeLaunch) bool {
	// Match the settings precedence for disableAllHooks. The launch file
	// adds a hook and does not set or override this preference.
	for _, path := range []string{
		"/etc/claude-code/managed-settings.json",
		filepath.Join(launch.Dir, ".claude", "settings.local.json"),
		filepath.Join(launch.Dir, ".claude", "settings.json"),
		filepath.Join(launch.ConfigDir, "settings.json"),
	} {
		var settings struct {
			DisableAllHooks *bool `json:"disableAllHooks"`
		}
		raw, err := readBounded(path, 1<<20)
		if err == nil && json.Unmarshal(raw, &settings) == nil && settings.DisableAllHooks != nil {
			return *settings.DisableAllHooks
		}
	}
	return false
}

func (h *claudeHoldMonitor) currentLaunch(s Settings) (claudeWakeLaunch, bool) {
	var l claudeWakeLaunch
	if readClaudeWakeJSON(s.StateDir, claudeWakeLaunchFile, &l) != nil || l.Version != 1 ||
		l.HoldBoot != h.boot || !l.FileLogin || l.ConfigDir != s.ClaudeConfigDir ||
		!filepath.IsAbs(l.Dir) || !conversationIDPattern.MatchString(l.ID) ||
		!pidAlive(l.CLI) || !pidAlive(l.Runner) {
		return claudeWakeLaunch{}, false
	}
	return l, true
}

func saveClaudeHoldClaim(s Settings, generation uint64, closed bool) error {
	return writeWorkspaceJSON(s.statePath(claudeHoldClaimFile), claudeHoldClaim{1, &generation, closed})
}

func closeClaudeHoldClaim(s Settings, generation uint64, writeClaim claudeHoldClaimWriter) {
	lock, err := lockClaudeState(s.StateDir, claudeHoldLockFile, false)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	var claim claudeHoldClaim
	if readClaudeWakeJSON(s.StateDir, claudeHoldClaimFile, &claim) == nil && claim.Version == 1 &&
		claim.Generation != nil && *claim.Generation == generation && !claim.Closed {
		_ = writeClaim(s, generation, true)
	}
}

func (h *claudeHoldMonitor) report(log *slog.Logger, now time.Time, generation uint64, outcome string, duration time.Duration, late bool) {
	if generation <= h.reported {
		return
	}
	h.reported = generation
	if code := claudeLoginHoldOutcome(outcome); code != "" {
		h.lastOutcome.Store(&protocol.ClaudeLoginHold{ObservedAt: claudeAuthHeartbeatTimestamp(now), Outcome: code})
	}
	if log != nil {
		log.Info("Claude login hold", "generation", generation, "outcome", outcome,
			"duration", duration, "armedLate", late)
	}
}
