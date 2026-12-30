package keeper

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
	"github.com/thaynes43/dev-env/internal/pages"
	"github.com/thaynes43/dev-env/web/portal/session"
)

type approvalPushFake struct {
	codes     []int
	payloads  []declarativePush
	deadlines []time.Time
	before    func()
}

func (s *approvalPushFake) Send(_ context.Context, _ apiv1.ApprovalPushSubscription, payload []byte, deadline time.Time) approvalpush.Delivery {
	if s.before != nil {
		s.before()
	}
	s.deadlines = append(s.deadlines, deadline)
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
		both: both, portal: f.n.portalOrigin, principal: approvalpush.Principal{Issuer: "https://issuer.example", SubjectSHA256: approvalpush.SubjectSHA256("fixture-reader")},
		key: private, store: store, sender: sender, log: f.n.log,
	}
	f.n.push = p
	return p, store, sender, public
}

func saveApprovalPushFixture(t *testing.T, store approvalpush.Store, public hpke.PublicKey, p approvalpush.Principal, id byte) {
	t.Helper()
	subject := "fixture-reader"
	if !p.Is(p.Issuer, subject) {
		subject = "another-person"
	}
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding
	value := apiv1.ApprovalPushRequest{
		PhoneID: encoded.EncodeToString(append([]byte{id}, make([]byte, 15)...)),
		Issuer:  p.Issuer, Subject: subject,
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

type approvalPushUnreadableStore struct{ approvalPushStore }

func (approvalPushUnreadableStore) Slots(context.Context) (map[string]string, error) {
	return nil, approvalpush.ErrUnavailable
}

func TestApprovalPushModesAndGoneSlots(t *testing.T) {
	for _, both := range []bool{false, true} {
		mode := "own-first"
		if both {
			mode = "both"
		}
		for _, tc := range []struct {
			name      string
			codes     []int
			remaining int
			accepted  bool
		}{
			{"accepted", []int{201}, 1, true},
			{"no phones", nil, 0, false},
			{"store unreadable", nil, 0, false},
			{"record unreadable", nil, 1, false},
			{"wrong person", nil, 1, false},
			{"403 refusal", []int{403}, 1, false},
			{"429 refusal", []int{429}, 1, false},
			{"5xx refusal", []int{503}, 1, false},
			{"expired", []int{404, 410}, 0, false},
			{"redirect refused", []int{307}, 1, false},
			{"DNS failure", []int{0}, 1, false},
			{"dial failure", []int{0}, 1, false},
			{"TLS failure", []int{0}, 1, false},
			{"timeout", []int{0}, 1, false},
			{"unknown response", []int{202}, 1, false},
			{"one accepted despite another failure", []int{0, 201, 410}, 2, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := newAskNoticeFixture(t)
				id := f.add(1, "one")
				p, store, sender, public := installApprovalPushFixture(t, f, both, tc.codes...)
				for i := range tc.codes {
					saveApprovalPushFixture(t, store, public, p.principal, byte(i+1))
				}
				switch tc.name {
				case "store unreadable":
					p.store = approvalPushUnreadableStore{store}
				case "record unreadable":
					key := types.NamespacedName{Namespace: store.Namespace, Name: approvalpush.ConfigMapName}
					var cm corev1.ConfigMap
					if err := store.Reader.Get(f.ctx, key, &cm); err != nil {
						t.Fatal(err)
					}
					cm.Data = map[string]string{"v1-AAAAAAAAAAAAAAAAAAAAAA": "invalid-ciphertext"}
					if err := store.Writer.Update(f.ctx, &cm); err != nil {
						t.Fatal(err)
					}
				case "wrong person":
					saveApprovalPushFixture(t, store, public, approvalpush.Principal{Issuer: p.principal.Issuer}, 1)
				}
				pushover := 1
				if !both && tc.accepted {
					pushover = 0
				}
				f.n.tick(f.ctx)
				if len(f.sender.notices) != pushover || len(sender.payloads) != len(tc.codes) {
					t.Fatalf("delivery counts Apple=%d Pushover=%d, want Apple=%d Pushover=%d", len(sender.payloads), len(f.sender.notices), len(tc.codes), pushover)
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
				record := f.ledger(t).Pages.Find(askNoticeKind + ":" + id)
				if record == nil || record.State != pages.StateSent || (record.Source == pages.SourceAskWebPush) != (pushover == 0) {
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
}

func TestApprovalPushRecordsPushoverBeforeApple(t *testing.T) {
	for _, kind := range []apiv1.AskType{apiv1.AskTypeInfo, apiv1.AskTypeApproval, apiv1.AskTypeGrant} {
		t.Run(string(kind), func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.opts.ApprovalOrigin = "https://separate-phone.example"
			f.restart(t)
			id := f.addApproval(1, "requester")
			ask := f.reader.asks[id]
			ask.Type = kind
			if kind == apiv1.AskTypeGrant {
				ask.ExpiresAt = time.Time{}
			}
			f.reader.asks[id] = ask
			p, store, sender, public := installApprovalPushFixture(t, f, kind == apiv1.AskTypeInfo, 201)
			saveApprovalPushFixture(t, store, public, p.principal, 1)
			sender.before = func() {
				record := f.ledger(t).Pages.Find(askNoticeKind + ":" + id)
				if len(f.sender.notices) != 1 || record == nil ||
					record.State != pages.StateSent || record.Source != askNoticeKind {
					t.Fatal("Apple started before Pushover was sent and recorded")
				}
				url := f.opts.PortalOrigin + askNoticePath + "?ask=" + id
				if kind != apiv1.AskTypeInfo {
					url = f.opts.ApprovalOrigin + askNoticePath + "/" + id
				}
				if f.sender.notices[0].URL != url {
					t.Fatal("incorrect Pushover destination")
				}
			}
			f.n.tick(f.ctx)
			if len(f.sender.notices) != 1 || len(sender.deadlines) != 1 ||
				!sender.deadlines[0].Equal(ask.ExpiresAt) {
				t.Fatal("Pushover or Apple delivery missing, or wrong Apple deadline")
			}
		})
	}
}

func TestApprovalPushUsesConfirmedReservationWhenOutcomeWriteFails(t *testing.T) {
	f := newAskNoticeFixture(t)
	id := f.add(1, "requester")
	f.n.store = &failingAskNotificationStore{askNotificationStore: f.store, failAt: 2}
	p, store, sender, public := installApprovalPushFixture(t, f, true, 201)
	saveApprovalPushFixture(t, store, public, p.principal, 1)
	sender.before = func() {
		if len(f.sender.notices) != 1 {
			t.Fatal("Pushover must still be attempted first")
		}
	}
	f.n.tick(f.ctx)
	record := f.ledger(t).Pages.Find(askNoticeKind + ":" + id)
	if len(sender.payloads) != 1 || record == nil || record.State != pages.StateRecorded {
		t.Fatal("the confirmed reservation must cover Apple while the lost outcome stays unknown")
	}
	f.restart(t)
	f.n.push = p
	f.clock.Step(time.Hour)
	f.n.tick(f.ctx)
	if len(sender.payloads) != 1 || len(f.sender.notices) != 1 {
		t.Fatal("an unrecorded outcome was replayed on restart")
	}
}

func TestApprovalPushOwnFirstCrashStillSendsPushover(t *testing.T) {
	for name, crash := range map[string]bool{"crash during Apple": true, "accepted by Apple": false} {
		t.Run(name, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.add(1, "requester")
			p, store, sender, public := installApprovalPushFixture(t, f, false, 201)
			saveApprovalPushFixture(t, store, public, p.principal, 1)
			if crash {
				sender.before = func() { panic("fixture keeper stopped") }
			}
			func() {
				defer func() {
					if stopped := recover() != nil; stopped != crash {
						t.Errorf("keeper stopped = %t, want %t", stopped, crash)
					}
				}()
				f.n.tick(f.ctx)
			}()
			want := 0
			if crash {
				want = 1
			}
			for range 3 {
				f.restart(t)
				sender.before = nil
				f.n.push = p
				f.clock.Step(2 * askRequesterInterval)
				f.n.tick(f.ctx)
				if len(f.sender.notices) != want {
					t.Fatalf("Pushover sends = %d, want %d", len(f.sender.notices), want)
				}
			}
			if crash == (len(sender.payloads) == 1) {
				t.Fatal("Apple delivery was repeated or missing")
			}
		})
	}
}

func TestApprovalPushSharesAskReservationAcrossRestart(t *testing.T) {
	f := newAskNoticeFixture(t)
	f.opts.ApprovalOrigin = "https://separate-phone.example"
	f.restart(t)
	approval := f.addApproval(1, "requester")
	later := f.addApproval(2, "requester")
	ask := f.reader.asks[later]
	ask.ExpiresAt = ask.ExpiresAt.Add(time.Hour)
	ask.Scope.ExpiresAt = ask.ExpiresAt
	f.reader.asks[later] = ask
	p, store, sender, public := installApprovalPushFixture(t, f, true, 201, 201)
	saveApprovalPushFixture(t, store, public, p.principal, 1)

	// Pushover's pre-send credential failure is retried on the existing
	// schedule, while the confirmed Apple delivery must not be repeated.
	f.sender.err = errPushoverCredentials
	f.n.tick(f.ctx)
	if len(sender.payloads) != 1 || len(f.sender.notices) != 1 ||
		sender.payloads[0].Notification.Navigate != p.portal+session.OpenRequestsPath ||
		!sender.deadlines[0].Equal(ask.ExpiresAt) ||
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
	f.clock.Step(askRequesterInterval + approvalPushHorizon + noticeHTTPTimeout + 2*noticeStoreTimeout + time.Second)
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

func TestApprovalPushStartupLogsPublicKeysAndFingerprint(t *testing.T) {
	f := newAskNoticeFixture(t)
	// The public test vector from internal/approvalpush.
	seed := []byte("public-test-vector-0123456789-abcdefghijklmnopqrstuvwxyz-ABCDEFG")
	file := filepath.Join(t.TempDir(), "seed")
	if err := os.WriteFile(file, seed, 0600); err != nil {
		t.Fatal(err)
	}
	opts := ApprovalPushOptions{
		Mode: "both", SeedFile: file,
		Principal: approvalpush.Principal{Issuer: "https://issuer.example", SubjectSHA256: approvalpush.SubjectSHA256("fixture-reader")},
	}
	if opts.setup(f.n.portalOrigin, nil, f.n.log) == nil {
		t.Fatal("public test vector did not start Web Push")
	}
	var log map[string]any
	if json.Unmarshal(f.logs.Bytes(), &log) != nil ||
		log["sealingPublicKey"] != "kTYPqoPI0KU_Wl-ZEicdPU5kCmyw78KA17aZbUN7ChA" ||
		log["vapidPublicKey"] != "BCSb6NqWNoIKdb9zrxSQSmG1m1laZI9XoKUSg_IBorYex2rIL854z8E1wVpzU75nW77vu8756nXkA2TBfSdsJv4" ||
		log["fingerprint"] != "5615c019d9de/a5dc5e08f65e" ||
		strings.Contains(f.logs.String(), file) || strings.Contains(f.logs.String(), "fixture-reader") {
		t.Fatal("startup log did not contain the expected public material only")
	}
}

func TestApprovalPushOffPreservesKeeperOperations(t *testing.T) {
	legacy := newAskNoticeFixture(t)
	disabled := newAskNoticeFixture(t)
	opts := ApprovalPushOptions{
		SeedFile: "/does-not-exist",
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
