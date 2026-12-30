package keeper

import (
	"context"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
)

const (
	approvalPushTimeout = 18 * time.Second
	approvalPushHorizon = 20 * time.Second
)

type ApprovalPushOptions struct {
	Mode      string // empty, both, own-first
	SeedFile  string
	Principal approvalpush.Principal
}

type approvalPushStore interface {
	Slots(context.Context) (map[string]string, error)
	RemoveExpired(context.Context, string, string) error
}

type approvalPushSender interface {
	Send(context.Context, apiv1.ApprovalPushSubscription, []byte, time.Time) approvalpush.Delivery
}

type askApprovalPush struct {
	both      bool
	portal    string
	principal approvalpush.Principal
	key       hpke.PrivateKey
	store     approvalPushStore
	sender    approvalPushSender
	log       logr.Logger
}

func (o ApprovalPushOptions) setup(origin string, store approvalPushStore, log logr.Logger) *askApprovalPush {
	if o.Mode == "" {
		return nil
	}
	if (o.Mode != "both" && o.Mode != "own-first") ||
		!apiv1.ValidPushPrincipal(o.Principal.Issuer, o.Principal.Subject) {
		log.Error(nil, "approval push disabled: invalid configuration")
		return nil
	}
	key, signing, err := approvalpush.LoadSeed(o.SeedFile)
	if err != nil {
		log.Error(nil, "approval push disabled: seed unavailable")
		return nil
	}
	portal := strings.TrimSuffix(origin, "/")
	sender, err := approvalpush.NewSender(signing, portal)
	if err != nil {
		log.Error(nil, "approval push disabled: key unavailable")
		return nil
	}
	sealing := key.PublicKey().Bytes()
	vapid, _ := base64.RawURLEncoding.DecodeString(sender.PublicKey())
	log.Info("approval push public keys",
		"sealingPublicKey", base64.RawURLEncoding.EncodeToString(sealing),
		"vapidPublicKey", sender.PublicKey(),
		"fingerprint", approvalpush.Fingerprint(sealing)+"/"+approvalpush.Fingerprint(vapid))
	return &askApprovalPush{
		both: o.Mode == "both", portal: portal, principal: o.Principal,
		key: key, store: store, sender: sender, log: log,
	}
}

type declarativePush struct {
	Format       int `json:"web_push"`
	Notification struct {
		Title    string `json:"title"`
		Body     string `json:"body"`
		Navigate string `json:"navigate"`
	} `json:"notification"`
}

func (p *askApprovalPush) deliver(ctx context.Context, id string, multiple, approvalLink bool, deadline time.Time) bool {
	ctx, cancel := context.WithTimeout(ctx, approvalPushTimeout)
	defer cancel()
	slots, err := p.store.Slots(ctx)
	if err != nil {
		p.log.Error(nil, "approval push subscription store unavailable")
		return false
	}
	url := p.portal + askNoticePath + "/" + id
	if multiple {
		url = p.portal + askNoticePath + "/open"
	}
	push := declarativePush{Format: 8030}
	push.Notification.Title = askNoticeTitle
	push.Notification.Body = askNoticeBody
	if approvalLink {
		push.Notification.Body = askApprovalNoticeBody
	}
	push.Notification.Navigate = url
	payload, err := json.Marshal(push)
	if err != nil {
		return false
	}

	accepted := false
	for _, slot := range slices.Sorted(maps.Keys(slots)) {
		record, err := approvalpush.Open(p.key, slot, slots[slot])
		if err != nil || !p.principal.Matches(record) {
			p.log.Error(nil, "approval push subscription refused")
			continue
		}
		status := p.sender.Send(ctx, *record.Subscription, payload, deadline).Status
		switch {
		case status == http.StatusCreated:
			accepted = true
			p.log.Info("approval push accepted", "status", status)
		case status == http.StatusNotFound || status == http.StatusGone:
			if err := p.store.RemoveExpired(ctx, slot, slots[slot]); err != nil {
				p.log.Error(nil, "approval push subscription removal unconfirmed")
			}
		case status < 300:
			p.log.Error(nil, "approval push delivery unconfirmed", "status", status)
		default:
			p.log.Info("approval push refused", "status", status)
		}
	}
	return accepted
}
