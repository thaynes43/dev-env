package keeper

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
	"github.com/thaynes43/dev-env/internal/pages"
)

type approvalPushFake struct {
	codes    []int
	payloads []declarativePush
}

func (s *approvalPushFake) Send(_ context.Context, _ apiv1.ApprovalPushSubscription, payload []byte) approvalpush.Delivery {
	var push declarativePush
	if json.Unmarshal(payload, &push) != nil {
		return approvalpush.Delivery{}
	}
	s.payloads = append(s.payloads, push)
	i := len(s.payloads) - 1
	if i >= len(s.codes) {
		return approvalpush.Delivery{}
	}
	return approvalpush.Delivery{Status: s.codes[i]}
}

func installApprovalPushFixture(t *testing.T, f *askNoticeFixture, both bool, codes ...int) (*askApprovalPush, approvalpush.Store, *approvalPushFake, hpke.PublicKey) {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := hpke.NewDHKEMPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	private, err := hpke.NewDHKEMPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cl := f.store.client
	if err := cl.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.store.name.Namespace, Name: approvalpush.ConfigMapName},
	}); err != nil {
		t.Fatal(err)
	}
	store := approvalpush.Store{Reader: cl, Writer: cl, Namespace: f.store.name.Namespace}
	sender := &approvalPushFake{codes: codes}
	p := &askApprovalPush{
		both: both, portal: f.n.portalOrigin, principal: approvalpush.Principal{Issuer: "https://issuer.example", Subject: "fixture-reader"},
		key: private, store: store, sender: sender, log: f.n.log,
	}
	f.n.push = p
	return p, store, sender, public
}

func saveApprovalPushFixture(t *testing.T, store approvalpush.Store, public hpke.PublicKey, p approvalpush.Principal, id byte) {
	t.Helper()
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding
	value := apiv1.ApprovalPushRequest{
		PhoneID: encoded.EncodeToString(append([]byte{id}, make([]byte, 15)...)),
		Issuer:  p.Issuer, Subject: p.Subject,
		Subscription: &apiv1.ApprovalPushSubscription{
			Endpoint: "https://web.push.apple.com/private-fixture-push-address",
			P256DH:   encoded.EncodeToString(phone.PublicKey().Bytes()),
			Auth:     encoded.EncodeToString(make([]byte, 16)),
		},
	}
	if err := store.Save(t.Context(), public, value); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalPushModesAndGoneSlots(t *testing.T) {
	for _, tc := range []struct {
		name        string
		both        bool
		codes       []int
		otherPerson bool
		pushover    int
		remaining   int
		want        pages.State
	}{
		{"both", true, []int{201}, false, 1, 1, pages.StateSent},
		{"own-first accepted", false, []int{201}, false, 0, 1, pages.StateSent},
		{"no phones", false, nil, false, 1, 0, pages.StateSent},
		{"all refused", false, []int{403, 429, 503}, false, 1, 3, pages.StateSent},
		{"expired", false, []int{404, 410}, false, 1, 0, pages.StateSent},
		{"one accepted", false, []int{403, 201, 410}, false, 0, 2, pages.StateSent},
		{"unknown timeout", false, []int{0, 403}, false, 0, 2, pages.StateAmbiguous},
		{"redirect refused", false, []int{307}, false, 1, 1, pages.StateSent},
		{"wrong person", false, nil, true, 0, 1, pages.StateAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			id := f.add(1, "one")
			p, store, sender, public := installApprovalPushFixture(t, f, tc.both, tc.codes...)
			for i := range tc.codes {
				saveApprovalPushFixture(t, store, public, p.principal, byte(i+1))
			}
			if tc.otherPerson {
				saveApprovalPushFixture(t, store, public, approvalpush.Principal{Issuer: p.principal.Issuer, Subject: "another-person"}, 1)
			}
			f.n.tick(f.ctx)
			if len(f.sender.notices) != tc.pushover || len(sender.payloads) != len(tc.codes) {
				t.Fatalf("delivery counts Apple=%d Pushover=%d", len(sender.payloads), len(f.sender.notices))
			}
			for _, payload := range sender.payloads {
				if payload.Format != 8030 || payload.Notification.Title != askNoticeTitle ||
					payload.Notification.Body != askNoticeBody || payload.Notification.Navigate != p.portal+askNoticePath+"/"+id {
					t.Fatal("wrong declarative navigation or notification text")
				}
			}
			slots, err := store.Slots(f.ctx)
			if err != nil || len(slots) != tc.remaining {
				t.Fatal("wrong remaining Apple subscriptions")
			}
			ledger, err := f.store.load(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			record := ledger.Pages.Find(askNoticeKind + ":" + id)
			if record == nil || record.State != tc.want || (record.Source == pages.SourceAskWebPush) != (tc.pushover == 0) {
				t.Fatal("unexpected shared ledger outcome or delivery source")
			}
			for _, value := range []string{"private-fixture-push-address", "fixture-reader", p.portal, askNoticeBody} {
				if strings.Contains(f.logs.String(), value) {
					t.Fatal("Apple subscription or payload appeared in log")
				}
			}
		})
	}
}

func TestApprovalPushSharesAskReservationAcrossRestart(t *testing.T) {
	f := newAskNoticeFixture(t)
	f.opts.ApprovalOrigin = "https://separate-phone.example"
	f.restart(t)
	approval := f.addApproval(1, "requester")
	f.addApproval(2, "requester")
	p, store, sender, public := installApprovalPushFixture(t, f, true, 201, 201)
	saveApprovalPushFixture(t, store, public, p.principal, 1)

	// Pushover's pre-send credential failure is retried on the existing
	// schedule, while the confirmed Apple delivery must not be repeated.
	f.sender.err = errPushoverCredentials
	f.n.tick(f.ctx)
	if len(sender.payloads) != 1 || len(f.sender.notices) != 1 ||
		sender.payloads[0].Notification.Navigate != p.portal+askNoticePath ||
		sender.payloads[0].Notification.Body != askApprovalNoticeBody ||
		f.sender.notices[0].URL != f.opts.ApprovalOrigin+askNoticePath+"/"+approval {
		t.Fatal("group or destination order changed")
	}
	f.restart(t)
	// Same persisted records with new notifier and fresh delivery client.
	restarted := &approvalPushFake{codes: []int{201}}
	p.sender = restarted
	f.n.push = p
	f.sender.err = nil
	f.clock.Step(askRequesterInterval + approvalPushHorizon + 10*time.Second)
	f.n.tick(f.ctx)
	if len(restarted.payloads) != 0 || len(f.sender.notices) != 2 {
		t.Fatal("group retry should attempt Pushover only")
	}
	single := f.add(3, "another-requester")
	f.clock.Step(time.Minute)
	f.n.tick(f.ctx)
	if len(restarted.payloads) != 1 || restarted.payloads[0].Notification.Navigate != p.portal+askNoticePath+"/"+single {
		t.Fatal("new keeper did not use the persisted subscription and exact request")
	}

	// A keeper running the pre-feature configuration uses the same ledger
	// and leaves the separately stored subscriptions alone.
	f.restart(t)
	f.add(4, "old-keeper")
	f.n.tick(f.ctx)
	slots, err := store.Slots(f.ctx)
	if err != nil || len(slots) != 1 || len(f.sender.notices) != 4 || len(restarted.payloads) != 1 {
		t.Fatal("legacy keeper path did not coexist with enrollment")
	}
}

func TestApprovalPushOffPreservesKeeperOperations(t *testing.T) {
	legacy := newAskNoticeFixture(t)
	disabled := newAskNoticeFixture(t)
	opts := ApprovalPushOptions{
		OpeningKeyFile: "/does-not-exist", VAPIDKeyFile: "/also-does-not-exist",
	}
	disabled.n.push = opts.setup(disabled.n.portalOrigin, nil, disabled.n.log)
	if disabled.n.push != nil {
		t.Fatal("unset mode enabled delivery")
	}
	for _, f := range []*askNoticeFixture{legacy, disabled} {
		f.add(1, "fixture")
		f.sender.err = errors.New("offline fixture")
		f.n.tick(f.ctx)
	}
	a, errA := legacy.store.load(legacy.ctx)
	b, errB := disabled.store.load(disabled.ctx)
	if errA != nil || errB != nil || !reflect.DeepEqual(a.cm.Data, b.cm.Data) ||
		!reflect.DeepEqual(legacy.sender.notices, disabled.sender.notices) ||
		legacy.logs.String() != disabled.logs.String() {
		t.Fatal("disabled delivery changed existing notices, ledger or logs")
	}
}
