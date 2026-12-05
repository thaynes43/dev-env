package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the image may carry no zoneinfo; the notice window needs a zone

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/pages"
	"github.com/thaynes43/dev-env/internal/version"
)

// The keeper's notices (plan 13, story 13.1). The keeper sends straight to the
// dedicated "dev-env" Pushover application, not through Alertmanager:
//
//   - a warning from 7 days before the Claude login lapses (priority 0): at most
//     one per calendar day, only inside the daytime window;
//   - a critical notice (priority 1) when a provider reaches NeedsLogin, any
//     hour, once per incident, and one "resolved" notice (priority 0) when it
//     leaves NeedsLogin.
//
// The Pushover token and user key are read from files on every tick (the
// ExternalSecret's mount), held only for the request, and appear in no log, error,
// metric or notice. Deduplication state is a small ConfigMap of times and incident
// ids; a restart reads it back and repeats nothing.
const (
	// DefaultPushoverURL is Pushover's message endpoint. The token travels in
	// the form body, never the URL.
	DefaultPushoverURL = "https://api.pushover.net/1/messages.json"
	// DefaultPushoverTokenFile and DefaultPushoverUserFile sit in one mount
	// directory, so GitOps mounts the Secret without new arguments.
	DefaultPushoverTokenFile = "/etc/dev-env-keeper/pushover/token"
	DefaultPushoverUserFile  = "/etc/dev-env-keeper/pushover/user"
	// DefaultNoticeStateConfigMap is pre-created by GitOps in the keeper's namespace.
	DefaultNoticeStateConfigMap = "dev-env-keeper-notices"
	noticeStateKey              = "state.json"
	// noticeStoreTimeout bounds each ConfigMap call, as every other keeper API call is.
	noticeStoreTimeout = 5 * time.Second

	DefaultNoticeZone        = "America/New_York"
	DefaultNoticeWindowStart = "09:00"
	DefaultNoticeWindowEnd   = "21:00"

	// noticeWarnDays: the warning starts once the whole days left are this many or fewer.
	noticeWarnDays = 7
	noticeTick     = time.Minute
	// noticeBackoff: after a failed send nothing is sent for this long.
	noticeBackoff     = 5 * time.Minute
	noticeHTTPTimeout = 10 * time.Second
	// noticeLapseSlack: a later lapse date resets the warning only when it is
	// later than the stored one by more than this, so a provider that moves the
	// date by seconds on a refresh cannot cause a second warning in a day.
	noticeLapseSlack = time.Hour

	// NoticeLinkURL points to the Claude Code session list where the standby
	// appears on the phone. NoticeLinkTitle labels that list.
	NoticeLinkURL   = "https://claude.ai/code"
	NoticeLinkTitle = "Claude Code sessions"
)

var (
	errPushoverCredentials = errors.New("pushover credentials are not available")
	errPushoverSend        = errors.New("pushover request failed")
	errNoticeState         = errors.New("notice state is unavailable")
	// The reasons the stored state cannot be used. Fixed text, so a log line that
	// names one carries nothing from the API server.
	errNoticeStateMissing   = errors.New("the notice ConfigMap does not exist")
	errNoticeStateForbidden = errors.New("the keeper may not use the notice ConfigMap")
	errNoticeStateCorrupt   = errors.New("the notice state in the ConfigMap cannot be read")
	errPagesCorrupt         = errors.New("the pages record in the ConfigMap cannot be read")
	errPagesVersion         = errors.New("the pages record in the ConfigMap is of another schema version")
)

// The page record never blocks a send, and it bounds how long it can hold one up.
// Before a send, loading and writing the record share one budget: a slow API
// server costs at most this much extra latency, and then the page is sent with
// the record kept in memory (stored on a later pass) or not recorded at all. After
// the send the outcome gets its own budget. A failed attempt pauses further
// stores for pagesRetryAfter, so a stuck store costs a send nothing.
var (
	pagesBeforeSendBudget = time.Second
	pagesAfterSendBudget  = 2 * time.Second
)

const pagesRetryAfter = time.Minute

// Notice is one Pushover message. PageKey, Correlation and Source are not sent:
// they name the record of the page (internal/pages, DESIGN-031).
type Notice struct {
	Title, Message string
	Priority       int
	URL, URLTitle  string

	PageKey, Correlation, Source string
}

// NoticeSender sends one notice. Errors never carry the request or the credentials.
type NoticeSender interface {
	Send(ctx context.Context, n Notice) error
}

// Receipt is what Pushover answered to an accepted request. Request is its
// `request` id. Confirmed is true only for HTTP 200 with status 1.
type Receipt struct {
	Status    int
	Request   string
	Confirmed bool
}

// ReceiptSender is a NoticeSender that also reports the receipt, so the page
// record can say `sent` only for a confirmed acceptance. A sender that is not
// one is recorded as sent when it returns no error.
type ReceiptSender interface {
	NoticeSender
	SendReceipt(ctx context.Context, n Notice) (Receipt, error)
}

// PushoverSender posts to Pushover, reading the credential files on each send.
type PushoverSender struct {
	URL                 string
	TokenFile, UserFile string
	Client              *http.Client
}

// PushoverCredentialsPresent reports whether both files exist and hold a
// non-empty value. It reads and discards them.
func PushoverCredentialsPresent(tokenFile, userFile string) bool {
	_, _, ok := readPushoverCredentials(tokenFile, userFile)
	return ok
}

func readPushoverCredentials(tokenFile, userFile string) (token, user string, ok bool) {
	read := func(path string) string {
		fi, err := os.Stat(path)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > 4<<10 {
			return ""
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(raw))
	}
	token, user = read(tokenFile), read(userFile)
	return token, user, token != "" && user != ""
}

// Send implements NoticeSender.
func (p *PushoverSender) Send(ctx context.Context, n Notice) error {
	_, err := p.SendReceipt(ctx, n)
	return err
}

// SendReceipt posts the notice and, on a 2xx, reads at most 4 KiB of the answer
// for its status and request id. The error body of a refusal is still not read.
func (p *PushoverSender) SendReceipt(ctx context.Context, n Notice) (Receipt, error) {
	token, user, ok := readPushoverCredentials(p.TokenFile, p.UserFile)
	if !ok {
		return Receipt{}, errPushoverCredentials
	}
	form := url.Values{
		"token": {token}, "user": {user}, "title": {n.Title}, "message": {n.Message},
		"priority": {strconv.Itoa(n.Priority)},
	}
	if n.URL != "" {
		form.Set("url", n.URL)
		form.Set("url_title", n.URLTitle)
	}
	target := p.URL
	if target == "" {
		target = DefaultPushoverURL
	}
	c := p.Client
	if c == nil {
		c = &http.Client{Timeout: noticeHTTPTimeout}
	}
	// Never follow a redirect: the body carries the credentials.
	noRedirect := *c
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(ctx, noticeHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return Receipt{}, errPushoverSend
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := noRedirect.Do(req)
	if err != nil {
		// A transport error names the URL, which holds no secret, but nothing
		// else about the request; a fixed text keeps it that way.
		return Receipt{}, errPushoverSend
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Pushover's error body can repeat the request fields; it is not read.
		return Receipt{}, &SendError{Status: resp.StatusCode}
	}
	return readReceipt(resp), nil
}

// readReceipt decodes the accepted answer: {"status":1,"request":"..."}. A body
// that does not say so is not Confirmed, and the page is recorded `ambiguous`.
func readReceipt(resp *http.Response) Receipt {
	rc := Receipt{Status: resp.StatusCode}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return rc
	}
	var a struct {
		Status  int    `json:"status"`
		Request string `json:"request"`
	}
	if json.Unmarshal(raw, &a) != nil {
		return rc
	}
	rc.Confirmed = resp.StatusCode == http.StatusOK && a.Status == 1
	if rc.Confirmed {
		rc.Request = a.Request
	}
	return rc
}

// SendError is a non-2xx answer from Pushover. It carries the status only.
type SendError struct{ Status int }

func (e *SendError) Error() string {
	return fmt.Sprintf("%v: status %d", errPushoverSend, e.Status)
}

func (e *SendError) Unwrap() error { return errPushoverSend }

// Permanent reports a 4xx other than 429: the request itself is refused (a wrong
// token or user key), and repeating it will not help. 429 and 5xx are retried.
func (e *SendError) Permanent() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests
}

// NoticeState is the deduplication record: times and incident ids, no secret.
type NoticeState struct {
	Version   int                       `json:"version"`
	Warnings  map[string]warnRecord     `json:"warnings,omitempty"`
	Incidents map[string]incidentRecord `json:"incidents,omitempty"`
}

type warnRecord struct {
	// Day is the local calendar day of the last warning ("2006-01-02").
	Day string `json:"day"`
	// Lapse is the lapse date that warning was about (Unix seconds).
	Lapse int64 `json:"lapse"`
}

type incidentRecord struct {
	ID       string `json:"id"`
	Opened   int64  `json:"opened"`
	Notified bool   `json:"notified"`
}

// NoticeStore keeps the NoticeState across restarts.
type NoticeStore interface {
	Load(ctx context.Context) (NoticeState, error)
	Save(ctx context.Context, s NoticeState) error
}

// ConfigMapNoticeStore keeps the state in the one ConfigMap GitOps created.
// Its Role grants get, update and patch on that name only: no create, no list.
type ConfigMapNoticeStore struct {
	Client client.Client
	Name   types.NamespacedName
}

// PageStore keeps the retained record of pages (DESIGN-031) beside the notice
// state, under its own key of the same ConfigMap: the keeper's Role already
// allows exactly that, and a write of one key leaves the other as it was.
type PageStore interface {
	LoadPages(ctx context.Context) (*pages.Document, error)
	SavePages(ctx context.Context, d *pages.Document) error
}

// pagesDamagedError carries a damaged pages.json for the reset's count. It
// stays in memory and is never logged or stored.
type pagesDamagedError struct{ raw []byte }

func (*pagesDamagedError) Error() string { return errPagesCorrupt.Error() }
func (*pagesDamagedError) Unwrap() error { return errPagesCorrupt }

// LoadPages reads pages.json. An absent key is an empty record, not an error.
// A damaged key is a *pagesDamagedError (the notifier resets it and counts the
// loss); a key of another schema version is errPagesVersion and is left alone.
func (c *ConfigMapNoticeStore) LoadPages(ctx context.Context) (*pages.Document, error) {
	ctx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
	defer cancel()
	var cm corev1.ConfigMap
	if err := c.Client.Get(ctx, c.Name, &cm); err != nil {
		return nil, storeError(err)
	}
	raw := cm.Data[pages.ConfigMapKey]
	if raw == "" {
		return pages.New(), nil
	}
	d, err := pages.Parse([]byte(raw))
	switch {
	case errors.Is(err, pages.ErrVersion):
		return nil, errPagesVersion
	case err != nil:
		return nil, &pagesDamagedError{raw: []byte(raw)}
	}
	return d, nil
}

// SavePages replaces pages.json only, with the same Get-then-Update as Save.
func (c *ConfigMapNoticeStore) SavePages(ctx context.Context, d *pages.Document) error {
	ctx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
	defer cancel()
	raw, err := d.Marshal()
	if err != nil {
		return errNoticeState
	}
	var cm corev1.ConfigMap
	if err := c.Client.Get(ctx, c.Name, &cm); err != nil {
		return storeError(err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[pages.ConfigMapKey] = string(raw)
	if err := c.Client.Update(ctx, &cm); err != nil {
		return storeError(err)
	}
	return nil
}

func marshalState(s NoticeState) ([]byte, error) { return json.Marshal(s) }

func unmarshalState(raw []byte) (NoticeState, error) {
	st := NoticeState{Version: 1}
	if err := json.Unmarshal(raw, &st); err != nil || st.Version != 1 {
		return NoticeState{}, errNoticeStateCorrupt
	}
	return st, nil
}

func storeError(err error) error {
	switch {
	case apierrors.IsNotFound(err):
		return errNoticeStateMissing
	case apierrors.IsForbidden(err):
		return errNoticeStateForbidden
	}
	return errNoticeState
}

func (c *ConfigMapNoticeStore) Load(ctx context.Context) (NoticeState, error) {
	ctx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
	defer cancel()
	var cm corev1.ConfigMap
	if err := c.Client.Get(ctx, c.Name, &cm); err != nil {
		return NoticeState{}, storeError(err)
	}
	if raw := cm.Data[noticeStateKey]; raw != "" {
		return unmarshalState([]byte(raw))
	}
	return NoticeState{Version: 1}, nil
}

// Save replaces state.json, whatever it holds now (so it also repairs a corrupt
// one). The Update carries the resourceVersion of the Get just before it, so it
// is a compare-and-swap against a concurrent write in that window only; the
// keeper's leader is the one writer.
func (c *ConfigMapNoticeStore) Save(ctx context.Context, s NoticeState) error {
	ctx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
	defer cancel()
	raw, err := marshalState(s)
	if err != nil {
		return errNoticeState
	}
	var cm corev1.ConfigMap
	if err := c.Client.Get(ctx, c.Name, &cm); err != nil {
		return storeError(err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[noticeStateKey] = string(raw)
	if err := c.Client.Update(ctx, &cm); err != nil {
		return storeError(err)
	}
	return nil
}

// NoticeOptions configure the notifier.
type NoticeOptions struct {
	TokenFile, UserFile string
	URL                 string // the Pushover endpoint; DefaultPushoverURL when empty
	Zone                string
	WindowStart         string // "09:00"
	WindowEnd           string // "21:00"
	StateConfigMap      string
	// Disabled is set when a notice flag failed validation. The keeper command
	// logs that failure and leaves the notifier off. Credential refresh still runs.
	Disabled bool
}

func (o NoticeOptions) withDefaults() NoticeOptions {
	if o.TokenFile == "" {
		o.TokenFile = DefaultPushoverTokenFile
	}
	if o.UserFile == "" {
		o.UserFile = DefaultPushoverUserFile
	}
	if o.URL == "" {
		o.URL = DefaultPushoverURL
	}
	if o.Zone == "" {
		o.Zone = DefaultNoticeZone
	}
	if o.WindowStart == "" {
		o.WindowStart = DefaultNoticeWindowStart
	}
	if o.WindowEnd == "" {
		o.WindowEnd = DefaultNoticeWindowEnd
	}
	if o.StateConfigMap == "" {
		o.StateConfigMap = DefaultNoticeStateConfigMap
	}
	return o
}

// ParseClockOfDay reads "HH:MM" as the time since midnight.
func ParseClockOfDay(s string) (time.Duration, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// Validate checks the window and zone flags.
func (o NoticeOptions) Validate() error {
	o = o.withDefaults()
	if _, err := time.LoadLocation(o.Zone); err != nil {
		return fmt.Errorf("notice timezone %q is unknown", o.Zone)
	}
	start, err := ParseClockOfDay(o.WindowStart)
	if err != nil {
		return fmt.Errorf("notice window start: %w", err)
	}
	end, err := ParseClockOfDay(o.WindowEnd)
	if err != nil {
		return fmt.Errorf("notice window end: %w", err)
	}
	if start >= end {
		return errors.New("notice window start must be before its end")
	}
	if !strings.HasPrefix(o.URL, "https://") {
		return errors.New("the Pushover URL must be HTTPS")
	}
	return nil
}

// WholeDaysLeft is the day count the phone notice and agent-run both use: the
// time left divided by 24 hours, rounded down. 7d23h is 7 days; under 24h is 0.
func WholeDaysLeft(left time.Duration) int {
	if left <= 0 {
		return 0
	}
	return int(left / (24 * time.Hour))
}

// Notifier turns the hub's observations into notices. It is a leader-only
// runnable; a restart rereads the state and repeats nothing.
type Notifier struct {
	Hub    *LoginHub
	Store  NoticeStore
	Sender NoticeSender
	// VerifyClaude reads the current durable journal when a hub reports
	// NeedsLogin. It returns Unknown on an unavailable or in-flight record.
	// Nil preserves the unversioned standalone notifier behavior.
	VerifyClaude func(context.Context) claudeNoticeDecision
	// ClaudeFence is the usual leader budget check; it cannot make an HTTP
	// delivery atomic with a later journal write.
	ClaudeFence func(context.Context, time.Duration) error
	// Enabled reports whether credentials exist right now. It is checked every
	// tick, so credentials that arrive later switch the notifier on.
	Enabled     func() bool
	Clock       clock.Clock
	Log         logr.Logger
	Zone        *time.Location
	WindowStart time.Duration // since local midnight
	WindowEnd   time.Duration
	// Pages records each page before it is sent (DESIGN-031); nil records nothing.
	// NewNotifier takes it from the store when the store keeps pages.
	Pages PageStore
	// Provenance names this build in each record.
	Provenance string

	pagesDoc     *pages.Document // loaded on the first send; nil until then
	pagesDirty   bool            // a change not yet stored
	pagesLogged  string          // last pages problem logged
	pagesRetryAt time.Time       // no store call before this time (one just failed)
	mu           sync.Mutex
	state        *NoticeState // authoritative after the first load
	dirty        bool         // a change not yet stored
	backoffUntil time.Time
	logged       string          // last enabled/disabled line logged
	degraded     error           // why the stored state cannot be used; nil when it can. The state is then in memory only.
	degradedLogd error           // the reason last logged
	saveLogged   bool            // the "not stored yet" line was logged and a save has not succeeded since
	gone         map[string]bool // incidents this process closed while the store was unusable
	blocked      map[string]int64
	blockedLogd  map[string]bool
}

// NewNotifier builds a Notifier from validated options.
func NewNotifier(o NoticeOptions, hub *LoginHub, store NoticeStore, sender NoticeSender, clk clock.Clock, log logr.Logger) (*Notifier, error) {
	o = o.withDefaults()
	if err := o.Validate(); err != nil {
		return nil, err
	}
	zone, _ := time.LoadLocation(o.Zone)
	start, _ := ParseClockOfDay(o.WindowStart)
	end, _ := ParseClockOfDay(o.WindowEnd)
	if clk == nil {
		clk = clock.RealClock{}
	}
	n := &Notifier{
		Hub: hub, Store: store, Sender: sender, Clock: clk, Log: log, Zone: zone, WindowStart: start, WindowEnd: end,
		Enabled: func() bool { return PushoverCredentialsPresent(o.TokenFile, o.UserFile) },
	}
	if ps, ok := store.(PageStore); ok {
		n.Pages = ps
	}
	vi := version.Get()
	n.Provenance = "dev-env-keeper " + vi.Version + " (" + vi.Commit + ")"
	return n, nil
}

// claudeNoticeDecision retains the opaque identity and local time bounds of the
// authoritative journal read. These are not metric labels or notification text.
type claudeNoticeDecision struct {
	status                    LoginStatus
	resourceVersion           string
	readStarted, readFinished time.Time
}

// verifyClaudeJournal returns only status and read metadata, never journal
// material. The decision linearizes during the uncached read, between its
// local time bounds. A later adoption can still overlap delivery.
func verifyClaudeJournal(j *claudeJournal) func(context.Context) claudeNoticeDecision {
	return func(ctx context.Context) claudeNoticeDecision {
		d := claudeNoticeDecision{status: LoginStatus{State: LoginUnknown}, readStarted: time.Now()}
		c, cancel := context.WithTimeout(ctx, claudeSaveTimeout)
		defer cancel()
		secret, r, err := j.load(c)
		d.readFinished = time.Now()
		if err != nil {
			return d
		}
		d.resourceVersion = secret.ResourceVersion
		switch r.Stage {
		case claudeReady:
			d.status = LoginStatus{State: LoginReady, LapsesAt: r.RefreshExpiresAt.UTC()}
		case claudeNeedsLogin:
			d.status = LoginStatus{State: LoginNeedsLogin}
		}
		return d
	}
}

func (*Notifier) NeedLeaderElection() bool { return true }

// Start ticks until ctx ends.
func (n *Notifier) Start(ctx context.Context) error {
	for ctx.Err() == nil {
		n.Tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-n.Clock.After(noticeTick):
		}
	}
	return nil
}

func (n *Notifier) logOnce(line string) {
	if n.logged != line {
		n.Log.Info(line)
		n.logged = line
	}
}

// inWindow reports whether local time is in [WindowStart, WindowEnd).
func (n *Notifier) inWindow(local time.Time) bool {
	// The wall clock, not the time elapsed since midnight: on a day the clocks
	// change those differ by an hour.
	since := time.Duration(local.Hour())*time.Hour + time.Duration(local.Minute())*time.Minute + time.Duration(local.Second())*time.Second
	return since >= n.WindowStart && since < n.WindowEnd
}

// Tick runs one pass. Exposed for tests with a fake clock.
func (n *Notifier) Tick(ctx context.Context) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.Enabled == nil || !n.Enabled() {
		n.logOnce("notifier disabled: no Pushover credentials")
		return
	}
	n.logOnce("notifier enabled")
	n.ensureState(ctx)
	now := n.Clock.Now()
	snap := n.Hub.Snapshot()
	providers := make([]string, 0, len(snap))
	for p := range snap {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	for _, p := range providers {
		obs := snap[p]
		if p == ProviderClaude && obs.State == LoginNeedsLogin && n.VerifyClaude != nil {
			if n.ClaudeFence != nil && n.ClaudeFence(ctx, claudeSaveTimeout+claudeSafetyMargin) != nil {
				obs = LoginStatus{State: LoginUnknown}
			} else {
				obs = n.VerifyClaude(ctx).status
			}
		}
		// Leader loss cancels this context. HTTP delivery also carries it, but
		// cancellation cannot retract a notice already accepted by the sender.
		if ctx.Err() != nil {
			return
		}
		n.incidents(ctx, p, obs, now)
		n.warning(ctx, p, obs, now)
	}
	n.persist(ctx)
}

// dropIncident forgets a closed incident, and remembers that this process did, for
// the merge when an unreadable store comes back.
func (n *Notifier) dropIncident(provider string) {
	delete(n.state.Incidents, provider)
	if n.degraded != nil {
		if n.gone == nil {
			n.gone = map[string]bool{}
		}
		n.gone[provider] = true
	}
}

func emptyNoticeState() *NoticeState {
	return &NoticeState{Version: 1, Warnings: map[string]warnRecord{}, Incidents: map[string]incidentRecord{}}
}

// ensureState loads the stored state, or falls back to this process's memory when
// it cannot be used (missing, forbidden, corrupt, unreachable). A notice, the
// critical one above all, is never silenced for want of a ConfigMap: the price
// is that a restart while the store is down may repeat one. The store is tried
// again on every later tick.
func (n *Notifier) ensureState(ctx context.Context) {
	if n.state == nil {
		st, err := n.Store.Load(ctx)
		if err != nil {
			n.state = emptyNoticeState()
			n.setDegraded(err)
			return
		}
		if st.Warnings == nil {
			st.Warnings = map[string]warnRecord{}
		}
		if st.Incidents == nil {
			st.Incidents = map[string]incidentRecord{}
		}
		st.Version = 1
		n.state = &st
		return
	}
	if n.degraded == nil {
		return
	}
	st, err := n.Store.Load(ctx)
	if err != nil {
		n.setDegraded(err)
		return
	}
	// The stored state is readable again. What this process recorded meanwhile is
	// newer than anything stored, so it wins.
	if st.Warnings == nil {
		st.Warnings = map[string]warnRecord{}
	}
	if st.Incidents == nil {
		st.Incidents = map[string]incidentRecord{}
	}
	for k, v := range n.state.Warnings {
		st.Warnings[k] = v
	}
	for p := range n.gone {
		// An incident this process already closed must not come back from the store.
		delete(st.Incidents, p)
	}
	for k, v := range n.state.Incidents {
		st.Incidents[k] = v
	}
	n.gone = nil
	st.Version = 1
	n.state, n.dirty = &st, true
	n.recovered()
}

func (n *Notifier) setDegraded(err error) {
	n.degraded = err
	if !errors.Is(n.degradedLogd, err) {
		n.Log.Info("notifier using in-memory state: " + err.Error() + "; it is retried every pass, and a restart meanwhile may repeat a notice")
		n.degradedLogd = err
	}
}

func (n *Notifier) recovered() {
	if n.degraded != nil {
		n.Log.Info("notice state is stored again")
	}
	n.degraded, n.degradedLogd = nil, nil
}

// persist stores a pending change. A failure leaves it pending: the next tick
// stores it again, and nothing is sent twice meanwhile because the in-memory
// state already records what was sent.
func (n *Notifier) persist(ctx context.Context) {
	if now := n.Clock.Now(); n.pagesDirty && n.pagesDoc != nil && n.Pages != nil && !now.Before(n.pagesRetryAt) {
		n.storePages(ctx, now)
	}
	if !n.dirty {
		return
	}
	// With the state unreadable for any reason but corruption, the next Load
	// recovers it and merges; saving over it could discard what it holds. A
	// corrupt state is repaired by saving.
	if n.degraded != nil && !errors.Is(n.degraded, errNoticeStateCorrupt) {
		return
	}
	if err := n.Store.Save(ctx, *n.state); err != nil {
		if !n.saveLogged {
			n.Log.Info("notice state not stored yet; it is retried on the next pass")
			n.saveLogged = true
		}
		return
	}
	n.dirty, n.saveLogged = false, false
	n.recovered()
}

// send posts one notice. key names the notice kind and provider, sig the state it
// is about (the incident, or the lapse date for a warning). A Pushover 4xx other
// than 429 refuses the request itself, so that kind is not sent again until the
// keeper restarts or sig moves on (a new incident, a later lapse date); 429, 5xx
// and transport errors retry after the backoff.
//
// The page is recorded before the request is made and its outcome after
// (DESIGN-031). Recording never blocks a send: a slow or unusable record store
// adds at most pagesBeforeSendBudget (1 s) of latency before the request, and
// the page is then sent with the record kept in memory or not recorded at all.
// Which notices are sent, and when, is exactly what it was before the record
// existed.
func (n *Notifier) send(ctx context.Context, key string, sig int64, notice Notice, now time.Time) bool {
	if n.isBlocked(key, sig) || now.Before(n.backoffUntil) {
		return false
	}
	notice.URL, notice.URLTitle = NoticeLinkURL, NoticeLinkTitle
	recording := n.beginPage(ctx, notice, now)
	rc, haveReceipt, err := n.dispatch(ctx, notice)
	if recording {
		n.finishPage(ctx, notice, err, rc, haveReceipt)
	}
	if err != nil {
		n.backoffUntil = now.Add(noticeBackoff)
		var se *SendError
		if errors.As(err, &se) && se.Permanent() {
			if n.blocked == nil {
				n.blocked, n.blockedLogd = map[string]int64{}, map[string]bool{}
			}
			n.blocked[key] = sig
			if !n.blockedLogd[key] {
				n.Log.Info(fmt.Sprintf("notice refused by Pushover (status %d); not retried until the keeper restarts or the state changes", se.Status), "notice", key)
				n.blockedLogd[key] = true
			}
			return false
		}
		n.Log.Info("notice not sent; it is retried later", "reason", err.Error())
		return false
	}
	return true
}

// dispatch sends through the sender, taking the receipt when the sender has one.
func (n *Notifier) dispatch(ctx context.Context, notice Notice) (Receipt, bool, error) {
	if rs, ok := n.Sender.(ReceiptSender); ok {
		rc, err := rs.SendReceipt(ctx, notice)
		return rc, true, err
	}
	return Receipt{}, false, n.Sender.Send(ctx, notice)
}

// pagesProblem logs a record-store problem once per distinct reason.
func (n *Notifier) pagesProblem(reason string) {
	if n.pagesLogged != reason {
		n.Log.Info("page record: " + reason)
		n.pagesLogged = reason
	}
}

// beginPage writes the record of the page, and stores it, before the send. It
// reports whether the page is being recorded, which it is not for a notice with
// no key, a notifier with no page store, or a record that cannot be read. The
// store calls here share pagesBeforeSendBudget, and a failure pauses them for
// pagesRetryAfter (a record already loaded is still kept in memory).
func (n *Notifier) beginPage(ctx context.Context, notice Notice, now time.Time) bool {
	if n.Pages == nil || notice.PageKey == "" {
		return false
	}
	storeOK := !now.Before(n.pagesRetryAt)
	bctx, cancel := context.WithTimeout(ctx, pagesBeforeSendBudget)
	defer cancel()
	if n.pagesDoc == nil {
		if !storeOK {
			return false
		}
		d, err := n.Pages.LoadPages(bctx)
		var damaged *pagesDamagedError
		switch {
		case errors.As(err, &damaged):
			// A damaged record would stop recording for good. Start again, and
			// say so in the record itself.
			d = pages.NewReset(damaged.raw, now)
			n.pagesProblem(fmt.Sprintf("the stored record was damaged; reset, about %d records lost", d.LostRecords))
			n.pagesDirty = true
		case err != nil:
			n.pagesRetryAt = now.Add(pagesRetryAfter)
			n.pagesProblem("not recorded: " + err.Error() + "; the page is sent anyway and is Unknown in lookups")
			return false
		}
		n.pagesDoc = d
	}
	if _, err := n.pagesDoc.Begin(pages.Page{
		Key: notice.PageKey, Correlation: notice.Correlation, Sender: "dev-env-keeper", Source: notice.Source,
		Provenance: n.Provenance, Title: notice.Title, Body: notice.Message, Priority: notice.Priority,
		URL: notice.URL, URLTitle: notice.URLTitle,
	}, now); err != nil {
		n.pagesProblem("not recorded: " + err.Error())
		return false
	}
	n.pagesDirty = true
	if storeOK {
		n.storePages(bctx, now)
	}
	return true
}

// finishPage records the attempt's outcome. The classes are the honest ones: a
// confirmed 200 is sent; a 4xx, or no request at all, is failed; a timeout, a
// transport error, a 5xx or an unconfirmed 2xx may have reached Tom: ambiguous.
func (n *Notifier) finishPage(ctx context.Context, notice Notice, err error, rc Receipt, haveReceipt bool) {
	var o pages.Outcome
	status, request := rc.Status, ""
	var se *SendError
	switch {
	case err == nil && (!haveReceipt || rc.Confirmed):
		o, request = pages.OutcomeSent, rc.Request
	case err == nil:
		o = pages.OutcomeAmbiguous
	case errors.Is(err, errPushoverCredentials):
		o, status = pages.OutcomeFailed, 0
	case errors.As(err, &se) && se.Status >= 400 && se.Status < 500:
		o, status = pages.OutcomeFailed, se.Status
	case errors.As(err, &se):
		o, status = pages.OutcomeAmbiguous, se.Status
	default:
		o, status = pages.OutcomeAmbiguous, 0
	}
	now := n.Clock.Now()
	n.pagesDoc.Finish(notice.PageKey, o, status, request, now)
	if now.Before(n.pagesRetryAt) {
		return // the store failed a moment ago; the next pass stores it
	}
	actx, cancel := context.WithTimeout(ctx, pagesAfterSendBudget)
	defer cancel()
	n.storePages(actx, now)
}

// storePages stores the record, or leaves it pending for a later pass.
func (n *Notifier) storePages(ctx context.Context, now time.Time) {
	n.pagesDirty = true
	if err := n.Pages.SavePages(ctx, n.pagesDoc); err != nil {
		n.pagesRetryAt = now.Add(pagesRetryAfter)
		n.pagesProblem("not stored yet: " + err.Error() + "; it is retried later")
		return
	}
	n.pagesDirty, n.pagesLogged = false, ""
}

// isBlocked: a refused notice stays blocked for the same sig; a warning also for
// a lapse date that moved by less than the slack.
func (n *Notifier) isBlocked(key string, sig int64) bool {
	was, ok := n.blocked[key]
	if !ok {
		return false
	}
	if strings.HasPrefix(key, "warning:") {
		if sig > was+int64(noticeLapseSlack/time.Second) {
			delete(n.blocked, key)
			delete(n.blockedLogd, key)
			return false
		}
		return true
	}
	if sig != was {
		delete(n.blocked, key)
		delete(n.blockedLogd, key)
		return false
	}
	return true
}

func capitalize(provider string) string {
	if provider == "" {
		return provider
	}
	return strings.ToUpper(provider[:1]) + provider[1:]
}

func (n *Notifier) incidents(ctx context.Context, provider string, obs LoginStatus, now time.Time) {
	inc, open := n.state.Incidents[provider]
	switch obs.State {
	case LoginNeedsLogin:
		if !open {
			inc = incidentRecord{ID: provider + "-" + strconv.FormatInt(now.Unix(), 10), Opened: now.Unix()}
			n.state.Incidents[provider] = inc
			n.dirty = true
		}
		if inc.Notified {
			return
		}
		if n.send(ctx, "critical:"+provider, inc.Opened, Notice{
			PageKey: "critical:" + provider + ":" + strconv.FormatInt(inc.Opened, 10), Correlation: inc.ID, Source: "notices/critical",
			Title: "Keeper needs login (" + provider + ")",
			Message: capitalize(provider) + " sign-in is needed before the phone sessions can start. " +
				"Open the dev-env standby session and ask it to renew the " + provider + " login so it can give you the link and walk you through the code.",
			Priority: 1,
		}, now) {
			inc.Notified = true
			n.state.Incidents[provider] = inc
			n.dirty = true
		}
	case LoginReady:
		if !open {
			return
		}
		if !inc.Notified {
			// The incident was never announced; there is nothing to resolve.
			n.dropIncident(provider)
			n.dirty = true
			return
		}
		if n.send(ctx, "resolved:"+provider, inc.Opened, Notice{
			PageKey: "resolved:" + provider + ":" + strconv.FormatInt(inc.Opened, 10), Correlation: inc.ID, Source: "notices/resolved",
			Title:    "Keeper login restored (" + provider + ")",
			Message:  capitalize(provider) + " sign-in was renewed; the keeper holds a working login again.",
			Priority: 0,
		}, now) {
			n.dropIncident(provider)
			n.dirty = true
		}
	}
	// LoginInProgress and Unknown change nothing: a ceremony in flight neither
	// opens nor closes an incident.
}

func (n *Notifier) warning(ctx context.Context, provider string, obs LoginStatus, now time.Time) {
	if obs.State != LoginReady || obs.LapsesAt.IsZero() {
		return
	}
	left := obs.LapsesAt.Sub(now)
	// The same rule as agent-run: whole days left, rounded down, is 7 or fewer.
	// A lapsed login is announced by NeedsLogin, not by a warning.
	if left <= 0 || WholeDaysLeft(left) > noticeWarnDays {
		return
	}
	local := now.In(n.Zone)
	if !n.inWindow(local) {
		return
	}
	day := local.Format("2006-01-02")
	rec := n.state.Warnings[provider]
	if obs.LapsesAt.Unix() > rec.Lapse+int64(noticeLapseSlack/time.Second) {
		// A new, later lapse date means the login was renewed: start again.
		rec = warnRecord{Lapse: obs.LapsesAt.Unix()}
	}
	if rec.Day == day {
		return
	}
	var when string
	switch days := WholeDaysLeft(left); {
	case days < 1:
		when = "in under a day"
	case days == 1:
		when = "in 1 day"
	default:
		when = fmt.Sprintf("in %d days", days)
	}
	lapseDay := obs.LapsesAt.UTC().Format("2006-01-02")
	if n.send(ctx, "warning:"+provider, obs.LapsesAt.Unix(), Notice{
		PageKey: "warning:" + provider + ":" + day + ":lapse-" + lapseDay, Correlation: provider + "-lapse-" + lapseDay, Source: "notices/warning",
		Title: capitalize(provider) + " login lapses " + when,
		Message: capitalize(provider) + " login lapses " + when + " (" + obs.LapsesAt.UTC().Format("2006-01-02 15:04 UTC") + ") — " +
			"open the dev-env standby session and ask it to renew the " + provider + " login so it can give you the link and walk you through the code.",
		Priority: 0,
	}, now) {
		if obs.LapsesAt.Unix() > rec.Lapse {
			rec.Lapse = obs.LapsesAt.Unix()
		}
		rec.Day = day
		n.state.Warnings[provider] = rec
		n.dirty = true
	}
}

// SendTestNotice sends the fixed test notice and nothing else: the one-shot
// trigger `dev-env-keeper notify-test` uses it. The error names no credential.
func SendTestNotice(ctx context.Context, s NoticeSender) error {
	return s.Send(ctx, Notice{
		Title: "dev-env test notice", Message: "dev-env test notice",
		Priority: 0, URL: NoticeLinkURL, URLTitle: NoticeLinkTitle,
	})
}
