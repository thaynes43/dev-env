package keeper

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/utils/clock"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/pages"
)

const (
	DefaultAskNotificationConfigMap = "dev-env-keeper-ask-notifications"
	askNoticeTitle                  = "An agent needs your answer"
	askNoticeBody                   = "An agent needs your answer. The link opens on your home network."
	askApprovalNoticeBody           = "An agent needs your answer. Tap to approve or deny."
	askNoticeKind                   = "ask-new"
	askNotifyEvery                  = 30 * time.Second
	askRequesterInterval            = 5 * time.Minute
	askRecipientInterval            = time.Hour
	askRecipientCap                 = 6
	askNotifyMaxIDs                 = 4096
)

// The agent image builds keeper without the portal sources. A test ties
// this path to session.AsksPath, which is used by the approval app.
const askNoticePath = "/portal/projects/dev-env/environments/internal/asks"

var errAskNotifications = errors.New("ask notifications unavailable")

// AskNotificationOptions is independent of login notice windows. An empty
// Window permits all hours. A configured window limits delivery to those local hours.
type AskNotificationOptions struct {
	Enabled        bool
	PortalOrigin   string
	ApprovalOrigin string
	Window         string // e.g. 09:00-21:00, empty by default
	Timezone       string // America/New_York by default
	StateConfigMap string
	ApprovalPush   ApprovalPushOptions
}

func (o AskNotificationOptions) Validate() error {
	if !o.Enabled {
		return nil
	}
	if !httpsOrigin(o.PortalOrigin) {
		return errors.New("ask notifications require a configured HTTPS portal origin without credentials, path, query or fragment")
	}
	if o.ApprovalOrigin != "" {
		if !httpsOrigin(o.ApprovalOrigin) {
			return errors.New("ask notification approval origin must be HTTPS without credentials, path, query or fragment")
		}
		portalHost, portalPort := askOriginHostPort(o.PortalOrigin)
		approvalHost, approvalPort := askOriginHostPort(o.ApprovalOrigin)
		if strings.EqualFold(portalHost, approvalHost) && portalPort == approvalPort {
			return errors.New("ask notification approval origin must differ from the portal origin")
		}
	}
	if _, err := o.window(); err != nil {
		return err
	}
	return nil
}

func askOriginHostPort(origin string) (string, string) {
	u, _ := url.Parse(origin) // validated HTTPS origin
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	}
	return host, strings.TrimLeft(cmp.Or(u.Port(), "443"), "0")
}

// DisableInvalid keeps optional notification configuration from stopping the
// credential keeper. Command and direct Run callers share this validation;
// disabled options pass through without logging again. Never log flag values.
func (o AskNotificationOptions) DisableInvalid(notices NoticeOptions, leaderElect bool, log logr.Logger) AskNotificationOptions {
	if !o.Enabled {
		return o
	}
	notices = notices.withDefaults()
	name := o.StateConfigMap
	if name == "" {
		name = DefaultAskNotificationConfigMap
	}
	if !leaderElect || o.Validate() != nil || !strings.HasPrefix(notices.URL, "https://") || name == notices.StateConfigMap {
		o.Enabled = false
		if log.GetSink() != nil {
			log.Error(nil, "ask notifications disabled: invalid configuration")
		}
	}
	return o
}

type askNoticeWindow struct {
	zone       *time.Location
	start, end time.Duration
	allHours   bool
}

func (o AskNotificationOptions) window() (askNoticeWindow, error) {
	zone := o.Timezone
	if zone == "" {
		zone = DefaultNoticeZone
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return askNoticeWindow{}, errors.New("ask notification timezone is unknown")
	}
	w := askNoticeWindow{zone: loc, allHours: o.Window == ""}
	if w.allHours {
		return w, nil
	}
	parts := strings.Split(o.Window, "-")
	if len(parts) != 2 {
		return w, errors.New("ask notification window must be HH:MM-HH:MM")
	}
	w.start, err = ParseClockOfDay(parts[0])
	if err != nil {
		return w, errors.New("ask notification window start must be HH:MM")
	}
	w.end, err = ParseClockOfDay(parts[1])
	if err != nil || w.start == w.end {
		return w, errors.New("ask notification window end must be HH:MM and differ from its start")
	}
	return w, nil
}

func (w askNoticeWindow) allows(now time.Time) bool {
	if w.allHours {
		return true
	}
	t := now.In(w.zone)
	d := time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
	if w.start < w.end {
		return d >= w.start && d < w.end
	}
	return d >= w.start || d < w.end // a window crossing midnight
}

// next returns the first eligible instant, checking real minutes across DST.
// A skipped local start defers to the first real minute in the window; a
// repeated local minute is eligible in either occurrence. Rate caps use UTC.
func (w askNoticeWindow) next(now time.Time) time.Time {
	if w.allows(now) {
		return now
	}
	t := now.Truncate(time.Minute).Add(time.Minute)
	for i := 0; i < 72*60; i++ { // bounded calendar arithmetic, at most three days
		if w.allows(t) {
			return t
		}
		t = t.Add(time.Minute)
	}
	return t
}

type askNotificationReader interface {
	ListNamespace(context.Context) ([]apiv1.Ask, bool, error)
	Get(context.Context, string) (apiv1.Ask, error)
}

// askNotifier is a leader-only runnable. Each tick rereads durable state.
// No send occurs without a confirmed write-ahead CAS of dedupe, rate and page
// records. A recorded attempt with no outcome is Unknown and never replayed.
type askNotifier struct {
	reader         askNotificationReader
	store          askNotificationStore
	sender         NoticeSender
	clock          clock.Clock
	log            logr.Logger
	portalOrigin   string
	approvalOrigin string
	window         askNoticeWindow
	push           *askApprovalPush
}

func newAskNotifier(o AskNotificationOptions, reader askNotificationReader, store askNotificationStore, sender NoticeSender, clk clock.Clock, log logr.Logger) (*askNotifier, error) {
	if !o.Enabled {
		return nil, nil
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	if reader == nil || store == nil || sender == nil {
		return nil, errAskNotifications
	}
	w, _ := o.window()
	if clk == nil {
		clk = clock.RealClock{}
	}
	if log.GetSink() == nil {
		log = logr.Discard()
	}
	return &askNotifier{
		reader: reader, store: store, sender: sender, clock: clk, log: log, window: w,
		portalOrigin:   strings.TrimSuffix(o.PortalOrigin, "/"),
		approvalOrigin: strings.TrimSuffix(o.ApprovalOrigin, "/"),
	}, nil
}

func (*askNotifier) NeedLeaderElection() bool { return true }

func (n *askNotifier) Start(ctx context.Context) error {
	for {
		n.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-n.clock.After(askNotifyEvery):
		}
	}
}

func askRequesterID(a apiv1.Ask) string {
	d := sha256.Sum256([]byte(a.Context.SessionUID))
	return hex.EncodeToString(d[:])
}

func (n *askNotifier) usesApprovalOrigin(typ apiv1.AskType) bool {
	return n.approvalOrigin != "" && (typ == apiv1.AskTypeApproval || typ == apiv1.AskTypeGrant)
}

func (n *askNotifier) tick(ctx context.Context) {
	now := n.clock.Now()
	if !n.window.allows(now) {
		return // defer; no persisted intent or cap consumed outside the window
	}
	ledger, err := n.store.load(ctx)
	if err != nil {
		n.log.Error(nil, "ask notification state unavailable")
		return
	}
	asks, incomplete, err := n.reader.ListNamespace(ctx)
	if err != nil || len(asks) > askNotifyMaxIDs {
		n.log.Error(nil, "ask notification scan unavailable")
		return
	}
	count := len(asks)
	asks = slices.DeleteFunc(asks, func(a apiv1.Ask) bool { return !apiv1.ValidAskID(a.ID) })
	// Treat a malformed record as unreadable, like a skipped record from the store.
	incomplete = incomplete || len(asks) != count
	sort.Slice(asks, func(i, j int) bool {
		iApproval, jApproval := n.usesApprovalOrigin(asks[i].Type), n.usesApprovalOrigin(asks[j].Type)
		if iApproval != jApproval {
			return iApproval
		}
		if !asks[i].CreatedAt.Equal(asks[j].CreatedAt) {
			return asks[i].CreatedAt.Before(asks[j].CreatedAt)
		}
		return asks[i].ID < asks[j].ID
	})
	live := make(map[string]bool, len(asks))
	for _, a := range asks {
		live[a.ID] = true
	}
	if !incomplete {
		ledger.prune(live, now)
	}
	for _, a := range asks {
		now = n.clock.Now()
		if ctx.Err() != nil || !n.window.allows(now) || a.EffectiveState(now) != apiv1.AskStateOpen {
			continue
		}
		groupID, seen := ledger.State.Seen[a.ID]
		if seen {
			g := ledger.State.Groups[groupID]
			if groupID != a.ID || len(g.Times) != 1 || g.RetryAt == 0 || now.Unix() < g.RetryAt {
				continue
			}
		} else {
			groupID = a.ID
		}
		requester := askRequesterID(a)
		if !ledger.room(requester, now) {
			continue // pending observations coalesce into the next eligible push
		}
		// Recheck selected Ask immediately before reserving the send. Terminal
		// or expired records never cause a retry. The keeper never writes Asks.
		fresh, err := n.reader.Get(ctx, a.ID)
		now = n.clock.Now()
		if err != nil || fresh.EffectiveState(now) != apiv1.AskStateOpen || !n.window.allows(now) || !ledger.room(requester, now) {
			continue
		}
		approvalLink := n.usesApprovalOrigin(fresh.Type)
		apple := n.push != nil && !seen
		appleAfter := apple && (n.push.both || approvalLink)
		appleFirst := apple && !appleAfter
		deadline := fresh.ExpiresAt
		multiple := false
		if !seen {
			// Only coalesce open Asks from this requester that use the same
			// destination. The phone page only shows approvals and grants,
			// so its push must leave info Asks pending for the home portal.
			batch := []string{a.ID}
			for _, pending := range asks {
				if pending.ID == a.ID || n.usesApprovalOrigin(pending.Type) != approvalLink {
					continue
				}
				if _, exists := ledger.State.Seen[pending.ID]; !exists && askRequesterID(pending) == requester && pending.EffectiveState(now) == apiv1.AskStateOpen {
					batch = append(batch, pending.ID)
					if apple && (pending.ExpiresAt.IsZero() || !deadline.IsZero() && pending.ExpiresAt.After(deadline)) {
						deadline = pending.ExpiresAt
					}
				}
			}
			multiple = len(batch) > 1
			if len(ledger.State.Seen)+len(batch) > askNotifyMaxIDs {
				n.log.Error(nil, "ask notification dedupe capacity reached")
				return
			}
			for _, id := range batch {
				ledger.State.Seen[id] = groupID
			}
		}
		g := ledger.State.Groups[groupID]
		g.Requester = requester
		// Reserve the latest permitted dispatch instant, not an earlier read
		// time. Saving and the dispatch read share five seconds.
		// Counting this conservative horizon keeps actual dispatches at least
		// five minutes apart even when the ConfigMap write is slow.
		dispatchBy := now.Add(noticeStoreTimeout)
		reservedBy := dispatchBy
		if apple {
			// The same rate cap must also cover the final Apple request
			// and any Pushover fallback after the bounded Apple dispatch.
			reservedBy = reservedBy.Add(approvalPushHorizon)
		}
		if appleAfter {
			reservedBy = reservedBy.Add(noticeHTTPTimeout + noticeStoreTimeout)
		}
		g.Times = append(g.Times, askNotificationSecond(reservedBy))
		g.RetryAt = 0 // write ahead: an interrupted attempt is never replayed
		if appleFirst {
			// Apple goes first here, so an interruption could cost both pushes.
			// The next keeper then sends Pushover. One duplicate is possible.
			g.RetryAt = g.Times[0] + int64(askRequesterInterval/time.Second)
		}
		ledger.State.Groups[groupID] = g
		key := askNoticeKind + ":" + groupID
		if _, err := ledger.Pages.Begin(pages.Page{Key: key, Correlation: a.ID, Sender: "dev-env-keeper", Source: askNoticeKind}, now); err != nil {
			return
		}
		if err := n.store.save(ctx, ledger); err != nil {
			n.log.Error(nil, "ask notification reservation unconfirmed", "id", a.ID)
			return
		}
		outcome, status := pages.OutcomeFailed, 0
		// The Ask may have closed after the first read while the durable
		// reservation was being saved. Check again at dispatch.
		ready, retry := n.askDispatchReady(ctx, fresh, dispatchBy)
		if ready {
			if appleFirst && n.push.deliver(ctx, a.ID, multiple, approvalLink, deadline) {
				outcome, status, retry = pages.OutcomeSent, http.StatusCreated, false
				if record := ledger.Pages.Find(key); record != nil {
					record.Source = pages.SourceAskWebPush
				}
			} else {
				outcome, status, retry = n.send(ctx, a.ID, approvalLink)
			}
		} else if !retry {
			// The selected Ask closed before dispatch. Let other Asks
			// in its batch be considered for their own notification.
			for id, group := range ledger.State.Seen {
				if group == groupID && id != a.ID {
					delete(ledger.State.Seen, id)
				}
			}
		}
		ledger.Pages.Finish(key, outcome, status, "", n.clock.Now())
		g.RetryAt = 0
		ledger.State.Groups[groupID] = g
		if retry && (!ready || len(g.Times) == 1) {
			ledger.State.Groups[groupID] = ledger.deferDispatch(g, n.clock.Now())
		}
		err = n.store.save(ctx, ledger)
		if err != nil {
			n.log.Error(nil, "ask notification outcome unconfirmed", "id", a.ID)
		}
		if ready && appleAfter {
			// Try to record Pushover's outcome before starting Apple work.
			// The confirmed reservation already covers both attempts.
			n.push.deliver(ctx, a.ID, multiple, approvalLink, deadline)
		}
		if err != nil {
			return
		}
	}
}

func (n *askNotifier) askDispatchReady(ctx context.Context, ask apiv1.Ask, by time.Time) (ready, retry bool) {
	now := n.clock.Now()
	if now.After(by) || !n.window.allows(now) || ctx.Err() != nil {
		return false, true
	}
	if ask.Type != apiv1.AskTypeGrant {
		remaining := by.Sub(now)
		if remaining <= 0 {
			return false, true
		}
		readCtx, cancel := context.WithTimeout(ctx, remaining)
		fresh, err := n.reader.Get(readCtx, ask.ID)
		readErr := readCtx.Err()
		cancel()
		if err != nil || readErr != nil || fresh.ID != ask.ID {
			return false, true
		}
		ask = fresh
	}
	now = n.clock.Now()
	if ask.EffectiveState(now) != apiv1.AskStateOpen {
		return false, false
	}
	return ctx.Err() == nil && !now.After(by) && n.window.allows(now), true
}

// Round reservations up so subsecond send times cannot shorten a rate window.
func askNotificationSecond(t time.Time) int64 {
	second := t.Unix()
	if t.Nanosecond() != 0 {
		second++
	}
	return second
}

func (n *askNotifier) send(ctx context.Context, id string, approvalLink bool) (pages.Outcome, int, bool) {
	notice := Notice{Title: askNoticeTitle, Message: askNoticeBody, Priority: 0,
		URL: n.portalOrigin + askNoticePath + "?ask=" + id, URLTitle: "Open Asks"}
	if approvalLink {
		notice.Message = askApprovalNoticeBody
		notice.URL = n.approvalOrigin + askNoticePath + "/" + id
		notice.URLTitle = "Open request"
	}
	var rc Receipt
	var err error
	if sender, ok := n.sender.(ReceiptSender); ok {
		rc, err = sender.SendReceipt(ctx, notice)
	} else {
		err = n.sender.Send(ctx, notice)
		rc.Confirmed = err == nil
	}
	var refused *SendError
	switch {
	case err == nil && rc.Confirmed:
		return pages.OutcomeSent, rc.Status, false
	case errors.Is(err, errPushoverCredentials):
		return pages.OutcomeFailed, 0, true // definitely no HTTP request; one retry
	case errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500:
		return pages.OutcomeFailed, refused.Status, false
	case errors.As(err, &refused):
		return pages.OutcomeAmbiguous, refused.Status, false
	default:
		return pages.OutcomeAmbiguous, rc.Status, false
	}
}
