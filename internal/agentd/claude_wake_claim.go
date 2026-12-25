package agentd

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"time"
)

const (
	claudeWakeClaimsPrefix = "claude-wake-claims-"
	claudeWakeMaxFailures  = 32
	claudeWakeReportDelay  = time.Minute
	claudeWakeHookDelay    = 15 * time.Second
)

type claudeWakeReport uint8

const (
	wakeNextLogin claudeWakeReport = 1 << iota
	wakeOwner
	wakeExpired
	wakeUncertain
	wakeHookAbsent
	wakeLedgerFull
)

func (r claudeWakeReport) message() string {
	switch r {
	case wakeNextLogin:
		return "Claude login was rejected; the wake is waiting for a newer login"
	case wakeOwner:
		return "Claude wake is held for the session owner"
	case wakeExpired:
		return "Claude wake is held after its 24-hour limit"
	case wakeUncertain:
		return "Claude wake was claimed but no later turn was observed"
	case wakeHookAbsent:
		return "Claude wake is held without a live hook"
	case wakeLedgerFull:
		return "Claude wake is held because its claims ledger is full"
	default:
		return ""
	}
}

type claudeWakeFailure struct {
	At         time.Time        `json:"at"`
	RequestAt  time.Time        `json:"requestAt,omitzero"`
	Watching   string           `json:"watching,omitempty"`
	Watcher    agentPid         `json:"watcher,omitzero"`
	Generation uint64           `json:"generation,omitempty"`
	ClaimedAt  time.Time        `json:"claimedAt,omitzero"`
	Reported   claudeWakeReport `json:"reported,omitempty"`
}

type claudeWakeClaims struct {
	Version        int                          `json:"version"`
	Conversation   string                       `json:"conversation"`
	Generation     uint64                       `json:"generation,omitempty"`
	RetiredThrough time.Time                    `json:"retiredThrough,omitzero"`
	Failures       map[string]claudeWakeFailure `json:"failures"`
}

func claudeWakeClaimsName(conversation string) string {
	return claudeWakeClaimsPrefix + conversation + ".json"
}

// All changes to the claims run under the login lock. The conversation's
// highest claimed generation survives pruning of expired failure IDs.
func readClaudeWakeClaims(dir, conversation string) (claudeWakeClaims, error) {
	var claims claudeWakeClaims
	err := readClaudeWakeJSON(dir, claudeWakeClaimsName(conversation), &claims)
	if err != nil {
		return claudeWakeClaims{}, err
	}
	if claims.Version != 1 || claims.Conversation != conversation || claims.Failures == nil ||
		len(claims.Failures) > claudeWakeMaxFailures {
		return claudeWakeClaims{}, errors.New("invalid Claude wake claims")
	}
	for _, failure := range claims.Failures {
		if failure.Generation > claims.Generation || (failure.Generation == 0) != failure.ClaimedAt.IsZero() ||
			failure.RequestAt.After(failure.At) {
			return claudeWakeClaims{}, errors.New("inconsistent Claude wake claim")
		}
	}
	return claims, nil
}

// Match the exact failure before using an earlier watcher's request time.
func (c claudeWakeClaims) requestAt(id string, failedAt time.Time) time.Time {
	failure := c.Failures[id]
	if failure.At.Equal(failedAt) {
		return failure.RequestAt
	}
	return time.Time{}
}

func newClaudeWakeClaims(conversation string) claudeWakeClaims {
	return claudeWakeClaims{Version: 1, Conversation: conversation, Failures: make(map[string]claudeWakeFailure)}
}

func (c claudeWakeClaims) save(stateDir string) error {
	raw, err := json.Marshal(c)
	if err != nil || len(raw) > claudeWakeStateSize || len(c.Failures) > claudeWakeMaxFailures {
		return errors.New("claude wake claims exceed the bound")
	}
	return writeFileDurable(filepath.Join(stateDir, claudeWakeClaimsName(c.Conversation)), raw, 0o600)
}

func (c *claudeWakeClaims) prune(current string, now time.Time) {
	for id, failure := range c.Failures {
		if id != current && (failure.At.IsZero() || !now.Before(failure.At.Add(claudeWakeLimit))) {
			c.retire(id, failure.At)
		}
	}
}

// Reserve a slot for a new failure. The timestamp fence prevents retired
// failures from being registered again, even against a later generation.
func (c *claudeWakeClaims) makeRoom(at time.Time) bool {
	if len(c.Failures) < claudeWakeMaxFailures {
		return true
	}
	for id, failure := range c.Failures {
		if failure.At.Before(at) {
			c.retire(id, failure.At)
		}
	}
	return len(c.Failures) < claudeWakeMaxFailures
}

func (c *claudeWakeClaims) retire(id string, at time.Time) {
	delete(c.Failures, id)
	c.RetiredThrough = maxWakeTime(c.RetiredThrough, at)
}

func claudeWakeFailureKey(turn lastTurn) string {
	if conversationIDPattern.MatchString(turn.ID) {
		return turn.ID
	}
	// A timestamp can identify a report. Only a transcript UUID can be claimed.
	return "undated-entry." + strconv.FormatInt(turn.At.UnixNano(), 10)
}

func (d *Daemon) observeClaudeWake() {
	if !d.projectsClaude() {
		return
	}
	login, loginErr := readClaudeWakeLogin(d.S.StateDir)
	var launch claudeWakeLaunch
	if readClaudeWakeJSON(d.S.StateDir, claudeWakeLaunchFile, &launch) != nil || launch.Version != 1 ||
		!launch.FileLogin || launch.ConfigDir != d.S.ClaudeConfigDir || !filepath.IsAbs(launch.Dir) ||
		!conversationIDPattern.MatchString(launch.Conversation) {
		d.reportUnboundClaudeWake()
		return
	}
	var live agentPid
	if readClaudeWakeJSON(d.S.StateDir, pidFile, &live) == nil && live != launch.CLI && pidAlive(live) {
		d.reportUnboundClaudeWake()
		return
	}
	turn := claudeWakeLastTurn(launch)
	if !turn.Revoked {
		if !turn.At.IsZero() {
			d.recordClaudeLoginWake(0, d.now())
		}
		return
	}
	lock, err := lockClaudeWakeState(d.S.StateDir, false)
	if err != nil {
		if !errors.Is(err, errClaudeWakeBusy) {
			d.reportUnboundClaudeWake()
		}
		return
	}
	var current claudeWakeLaunch
	if readClaudeWakeJSON(d.S.StateDir, claudeWakeLaunchFile, &current) != nil || current != launch {
		_ = lock.Close()
		return
	}
	claims, err := readClaudeWakeClaims(d.S.StateDir, launch.Conversation)
	if err != nil {
		_ = lock.Close()
		d.reportUnboundClaudeWake()
		return
	}
	key := claudeWakeFailureKey(turn)
	var reportToLog claudeWakeReport
	defer func() {
		_ = lock.Close()
		if reportToLog != 0 {
			d.logClaudeWakeReport(launch.Conversation, key, reportToLog)
		}
	}()
	now := d.now()
	claims.prune(key, now)
	failure := claims.Failures[key]
	if !failure.At.IsZero() && !failure.At.Equal(turn.At) {
		return
	}
	if turn.RequestAt.IsZero() {
		turn.RequestAt = claims.requestAt(turn.ID, turn.At)
	}
	var report claudeWakeReport
	if loginErr == nil {
		report = login.report(turn, now)
	} else if !turn.At.IsZero() && !now.Before(turn.At.Add(claudeWakeLimit)) {
		report = wakeExpired
	}
	switch {
	case failure.Generation != 0:
		report = 0
		if !pidAlive(launch.CLI) || now.Sub(failure.ClaimedAt) >= claudeWakeReportDelay {
			report = wakeUncertain
		}
	case report != wakeExpired && failure.At.IsZero() && len(claims.Failures) >= claudeWakeMaxFailures:
		report = wakeLedgerFull
	case report != wakeExpired && (failure.Watching != launch.ID || !pidAlive(failure.Watcher)) && pidAlive(launch.CLI) &&
		now.Sub(maxWakeTime(launch.StartedAt, turn.At)) >= claudeWakeHookDelay:
		report = wakeHookAbsent
	}
	observed := report
	if (observed == 0 && failure.Generation == 0 && (loginErr != nil || !login.Ready)) ||
		(d.claudeWakePublicationHeld && observed != wakeUncertain) {
		observed = wakeOwner
	}
	d.recordClaudeLoginWake(observed, now)
	if report == 0 || failure.Reported&report != 0 {
		return
	}
	failure.At = turn.At
	failure.Reported |= report
	claims.Failures[key] = failure
	// The durable report bit deduplicates across restarts when it fits in the
	// ledger. Log the hold even if every slot belongs to a prior claim.
	_ = claims.save(d.S.StateDir)
	reportToLog = report
}

func maxWakeTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// A settings or ledger write can fail while the original provider launch
// still succeeds. The ordinary launch and PID can report that held failure
// even when there is no writable wake ledger to record the report.
func (d *Daemon) reportUnboundClaudeWake() {
	l, ok := currentLaunch(d.S)
	var p agentPid
	if !ok || !l.TUI || l.ClaudeWakeConfigDir == "" || l.ClaudeWakeConfigDir != d.S.ClaudeConfigDir ||
		!claudeWakeUsesFileLogin(l) || !conversationIDPattern.MatchString(l.ConversationID) ||
		readClaudeWakeJSON(d.S.StateDir, pidFile, &p) != nil || !pidAlive(p) {
		return
	}
	turn := claudeWakeLastTurn(claudeWakeLaunch{ConfigDir: l.ClaudeWakeConfigDir, Dir: l.Dir, Conversation: l.ConversationID})
	if !turn.Revoked || d.now().Sub(maxWakeTime(l.CreatedAt, turn.At)) < claudeWakeHookDelay {
		return
	}
	d.recordClaudeLoginWake(wakeHookAbsent, d.now())
	d.logClaudeWakeReport(l.ConversationID, claudeWakeFailureKey(turn), wakeHookAbsent)
}

func (d *Daemon) logClaudeWakeReport(conversation, failure string, report claudeWakeReport) {
	key := conversation + "/" + failure
	if d.lastClaudeWakeFailure != key {
		d.lastClaudeWakeFailure = key
		d.lastClaudeWakeReports = 0
	}
	if d.lastClaudeWakeReports&report == 0 && d.Log != nil {
		d.lastClaudeWakeReports |= report
		d.Log.Info(report.message())
	}
}
