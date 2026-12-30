package keeper

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	phoneNoticePoll     = 5 * time.Second
	phoneNoticeRetryMin = 10 * time.Second
	phoneNoticeRetryMax = 5 * time.Minute
)

// PhoneNoticeOptions enables the phone notice worker independently of Ask and
// login notices. Link leads to the approval app's phone removal page.
type PhoneNoticeOptions struct {
	Enabled bool
	Link    string
}

func (o PhoneNoticeOptions) Validate(notices NoticeOptions, leaderElect bool) error {
	if !o.Enabled {
		return nil
	}
	if !leaderElect {
		return errors.New("phone notices require keeper leader election")
	}
	if !phoneNoticeHTTPS(o.Link) || len(o.Link) > 512 {
		return errors.New("phone notices require an absolute HTTPS removal URL of at most 512 bytes")
	}
	notices = notices.withDefaults()
	if !phoneNoticeHTTPS(notices.URL) {
		return errors.New("phone notices require an HTTPS Pushover endpoint")
	}
	if _, err := time.LoadLocation(notices.Zone); err != nil {
		return errors.New("phone notices require a valid notice timezone")
	}
	return nil
}

func phoneNoticeHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

type phoneNotifier struct {
	store  PhoneNoticeStore
	sender *PushoverSender
	clock  clock.Clock
	log    logr.Logger
	link   string
	zone   *time.Location

	retries  map[string]phoneNoticeRetry
	accepted *acceptedPhoneNotice
}

type phoneNoticeRetry struct {
	delay time.Duration
	at    time.Time
}

type acceptedPhoneNotice struct {
	ledgerUID types.UID
	id        string
	record    phoneNoticeRecord
	sentAt    time.Time
}

func phoneNotifierFor(o Options, c client.Client) (*phoneNotifier, error) {
	if !o.PhoneNotices.Enabled {
		return nil, nil
	}
	if err := o.PhoneNotices.Validate(o.Notices, o.LeaderElect); err != nil {
		return nil, err
	}
	notices := o.Notices.withDefaults()
	zone, _ := time.LoadLocation(notices.Zone)
	clk := o.Clock
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &phoneNotifier{
		store:  PhoneNoticeStore{Namespace: o.Namespace, Reader: c, Writer: c},
		sender: &PushoverSender{URL: notices.URL, TokenFile: notices.TokenFile, UserFile: notices.UserFile},
		clock:  clk, log: o.Log.WithName("phone-notices"), link: o.PhoneNotices.Link, zone: zone,
		retries: make(map[string]phoneNoticeRetry),
	}, nil
}

func (*phoneNotifier) NeedLeaderElection() bool { return true }

func (n *phoneNotifier) Start(ctx context.Context) error {
	for ctx.Err() == nil {
		n.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-n.clock.After(phoneNoticePoll):
		}
	}
	return nil
}

func (n *phoneNotifier) tick(ctx context.Context) {
	readCtx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
	cm, entries, err := n.store.load(readCtx)
	cancel()
	if err != nil {
		n.log.V(1).Info("phone notice ledger unavailable")
		return
	}

	now := n.clock.Now()
	changed := entries.prune(now)
	for id := range n.retries {
		if entry, exists := entries[id]; !exists || !entry.SentAt.IsZero() {
			delete(n.retries, id)
		}
	}
	// Keep at most one accepted push awaiting a durable receipt. If the
	// update conflicts or the API times out, try recording it on the next
	// poll before sending another push. A process restart may repeat it.
	if n.accepted == nil && ctx.Err() == nil {
		n.deliver(ctx, cm.UID, entries, now)
	}
	if ack := n.accepted; ack != nil && ack.ledgerUID == cm.UID {
		if entry, ok := entries[ack.id]; ok && entry.SentAt.IsZero() &&
			entry.StoredAt.Equal(ack.record.StoredAt) && entry.AddedAt.Equal(ack.record.AddedAt) {
			entry.SentAt = ack.sentAt
			entries[ack.id] = entry
			changed = true
		}
	}
	if changed {
		writeCtx, cancel := context.WithTimeout(ctx, noticeStoreTimeout)
		err := n.store.save(writeCtx, cm, entries)
		cancel()
		if err != nil {
			n.log.V(1).Info("phone notice ledger update will retry")
			return
		}
	}
	n.accepted = nil
}

func (entries phoneNoticeLedger) prune(now time.Time) bool {
	changed := false
	for id, entry := range entries {
		if !entry.SentAt.IsZero() && !entry.SentAt.After(now.Add(-phoneNoticeRetention)) {
			delete(entries, id)
			changed = true
		}
	}
	return changed
}

func (n *phoneNotifier) deliver(ctx context.Context, ledgerUID types.UID, entries phoneNoticeLedger, now time.Time) {
	var chosen string
	var oldest phoneNoticeRecord
	for id, entry := range entries {
		if !entry.SentAt.IsZero() || now.Before(n.retries[id].at) {
			continue
		}
		if chosen == "" || entry.StoredAt.Before(oldest.StoredAt) || (entry.StoredAt.Equal(oldest.StoredAt) && id < chosen) {
			chosen, oldest = id, entry
		}
	}
	if chosen == "" {
		return
	}

	local := oldest.AddedAt.In(n.zone).Format("2006-01-02 15:04:05 MST -07:00")
	receipt, err := n.sender.SendReceipt(ctx, Notice{
		Title:   "New approval phone",
		Message: "A phone was set up to approve agent requests at " + local + ". If this was not you, remove it now.",
		URL:     n.link, URLTitle: "Manage approval phones", Priority: 1,
	})
	finished := n.clock.Now().UTC()
	if err != nil || !receipt.Confirmed {
		delay := min(max(2*n.retries[chosen].delay, phoneNoticeRetryMin), phoneNoticeRetryMax)
		n.retries[chosen] = phoneNoticeRetry{delay: delay, at: finished.Add(delay)}
		n.log.V(1).Info("phone notice push unconfirmed, retry scheduled")
		return
	}
	if finished.Before(oldest.StoredAt) {
		finished = oldest.StoredAt
	}
	delete(n.retries, chosen)
	n.accepted = &acceptedPhoneNotice{ledgerUID: ledgerUID, id: chosen, record: oldest, sentAt: finished}
}
