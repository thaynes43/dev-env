package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/pages"
	"github.com/thaynes43/dev-env/internal/testsock"
	"github.com/thaynes43/dev-env/web/portal"
	"github.com/thaynes43/dev-env/web/portal/session"
)

type askNoticeReaderFake struct {
	asks       map[string]apiv1.Ask
	reads      int
	incomplete bool
	err        error
	beforeGet  func(string)
	getError   func(context.Context, string) error
}

func (r *askNoticeReaderFake) ListNamespace(context.Context) ([]apiv1.Ask, bool, error) {
	r.reads++
	var out []apiv1.Ask
	for _, a := range r.asks {
		out = append(out, a)
	}
	return out, r.incomplete, r.err
}
func (r *askNoticeReaderFake) Get(ctx context.Context, id string) (apiv1.Ask, error) {
	r.reads++
	if r.beforeGet != nil {
		r.beforeGet(id)
	}
	a, ok := r.asks[id]
	if !ok {
		return a, errors.New("missing fixture")
	}
	if r.getError != nil {
		return a, r.getError(ctx, id)
	}
	return a, r.err
}

type askNoticeSenderFake struct {
	notices []Notice
	rc      Receipt
	err     error
	before  func()
}

func (s *askNoticeSenderFake) Send(ctx context.Context, n Notice) error {
	_, err := s.SendReceipt(ctx, n)
	return err
}
func (s *askNoticeSenderFake) SendReceipt(_ context.Context, n Notice) (Receipt, error) {
	if s.before != nil {
		s.before()
	}
	s.notices = append(s.notices, n)
	return s.rc, s.err
}

type askNoticeFixture struct {
	ctx    context.Context
	clock  *clocktesting.FakeClock
	reader *askNoticeReaderFake
	sender *askNoticeSenderFake
	store  *configMapAskNotificationStore
	opts   AskNotificationOptions
	n      *askNotifier
	logs   bytes.Buffer
}

func newAskNoticeFixture(t *testing.T) *askNoticeFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	name := types.NamespacedName{Namespace: "dev-env-system", Name: DefaultAskNotificationConfigMap}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name}}).Build()
	f := &askNoticeFixture{ctx: context.Background(),
		clock:  clocktesting.NewFakeClock(time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)),
		reader: &askNoticeReaderFake{asks: map[string]apiv1.Ask{}},
		sender: &askNoticeSenderFake{rc: Receipt{Status: 200, Confirmed: true}},
		store:  &configMapAskNotificationStore{client: c, name: name},
		opts:   AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example"},
	}
	f.restart(t)
	return f
}

func (f *askNoticeFixture) restart(t *testing.T) {
	t.Helper()
	n, err := newAskNotifier(f.opts, f.reader, f.store, f.sender, f.clock, logr.FromSlogHandler(slog.NewJSONHandler(&f.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.n = n
}

func (f *askNoticeFixture) add(i int, uid string) string {
	id := fmt.Sprintf("ask-%016x", i)
	f.reader.asks[id] = apiv1.Ask{ID: id, State: apiv1.AskStateOpen, Type: apiv1.AskTypeInfo,
		Question: "private-question-never-in-a-push", AllowFreeText: true,
		Context:   apiv1.AskContext{SessionName: "fixture-session", SessionUID: uid, Links: []string{"https://github.com/private-pr-title"}},
		CreatedAt: f.clock.Now(), ExpiresAt: f.clock.Now().Add(24 * time.Hour),
	}
	return id
}

func (f *askNoticeFixture) addApproval(i int, uid string) string {
	id := f.add(i, uid)
	a := f.reader.asks[id]
	a.Type = apiv1.AskTypeApproval
	a.Scope = &apiv1.AskScope{Action: "Run one check", Target: "Offline fixture", ExpiresAt: a.ExpiresAt}
	f.reader.asks[id] = a
	return id
}

func (f *askNoticeFixture) ledger(t *testing.T) *askNotificationLedger {
	t.Helper()
	l, err := f.store.load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestAskNotificationPushPayloads(t *testing.T) {
	const portalBody = "message=An+agent+needs+your+answer.+The+link+opens+on+your+home+network.&priority=0" +
		"&title=An+agent+needs+your+answer&token=fixture-token" +
		"&url=https%3A%2F%2Fportal.example%2Fportal%2Fprojects%2Fdev-env%2Fenvironments%2Finternal%2Fasks%3Fask%3Dask-0000000000000001" +
		"&url_title=Open+Asks&user=fixture-user"
	for _, tc := range []struct {
		name     string
		approval string
		info     bool
		want     string
	}{
		{name: "portal", want: portalBody},
		{name: "info with approval origin", approval: "https://approval.example/", info: true, want: portalBody},
		{
			name:     "approval",
			approval: "https://approval.example/",
			want: "message=An+agent+needs+your+answer.+Tap+to+approve+or+deny.&priority=0" +
				"&title=An+agent+needs+your+answer&token=fixture-token" +
				"&url=https%3A%2F%2Fapproval.example%2Fportal%2Fprojects%2Fdev-env%2Fenvironments%2Finternal%2Fasks%2Fask-0000000000000001" +
				"&url_title=Open+request&user=fixture-user",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.opts.ApprovalOrigin = tc.approval
			f.restart(t)
			add := f.addApproval
			if tc.info {
				add = f.add
			}
			id := add(1, "requester-private-uid")
			malformed := f.reader.asks[id]
			malformed.ID = id + "/answer?private=canary"
			malformed.CreatedAt = malformed.CreatedAt.Add(-time.Second)
			f.reader.asks[malformed.ID] = malformed

			dir := t.TempDir()
			token, user := filepath.Join(dir, "token"), filepath.Join(dir, "user")
			for name, value := range map[string]string{token: "fixture-token", user: "fixture-user"} {
				if err := os.WriteFile(name, []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var bodies []string
			f.n.sender = &PushoverSender{TokenFile: token, UserFile: user, URL: "https://push.example/", Client: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					defer func() { _ = r.Body.Close() }()
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					bodies = append(bodies, string(body))
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":1}`))}, nil
				}),
			}}
			f.n.tick(f.ctx)
			if len(bodies) != 1 || bodies[0] != tc.want {
				t.Fatalf("expected exactly one push with body %q, got %q", tc.want, bodies)
			}
			l := f.ledger(t)
			if len(l.State.Seen) != 1 || l.State.Seen[id] != id || len(l.Pages.Records) != 1 || l.Pages.Records[0].State != pages.StateSent {
				t.Fatal("expected only the valid Ask to be recorded as sent")
			}
			form, err := url.ParseQuery(bodies[0])
			if err != nil {
				t.Fatal(err)
			}
			if tc.approval != "" && !tc.info {
				want := strings.TrimSuffix(tc.approval, "/") + session.AsksPath + "/" + id
				if got := form.Get("url"); got != want {
					t.Fatalf("approval app expects %q, got %q", want, got)
				}
			} else {
				// Mount the portal route without a session store or operator.
				handler := session.NewAssembly(session.AssemblyConfig{
					Session: &session.Engine{}, Authorizer: &session.CurrentAuthorizer{},
					Reader: portal.UnavailableReader{}, FreshFor: time.Minute, Now: time.Now,
				})
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, form.Get("url"), nil))
				if want := session.AsksPath + "/" + id; w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
					t.Fatalf("keeper push got HTTP %d and Location %q, want 303 to %s", w.Code, w.Header().Get("Location"), want)
				}
			}
		})
	}
}

func portalAskNotice(id string) Notice {
	return Notice{Title: askNoticeTitle, Message: askNoticeBody, URLTitle: "Open Asks",
		URL: "https://portal.example" + session.AsksPath + "?ask=" + id}
}

func phoneAskNotice(id string) Notice {
	return Notice{Title: askNoticeTitle, Message: askApprovalNoticeBody, URLTitle: "Open request",
		URL: "https://approval.example" + session.AsksPath + "/" + id}
}

func (f *askNoticeFixture) expectNotices(t *testing.T, want ...Notice) {
	t.Helper()
	if !slices.Equal(f.sender.notices, want) {
		t.Fatalf("pushes = %+v, want %+v", f.sender.notices, want)
	}
}

func TestAskNotificationsSeparateKindsAndPrioritizeApprovals(t *testing.T) {
	for _, older := range []apiv1.AskType{apiv1.AskTypeInfo, apiv1.AskTypeApproval} {
		t.Run(string(older)+" first", func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.opts.ApprovalOrigin = "https://approval.example"
			f.restart(t)
			first, second := f.add, f.addApproval
			if older == apiv1.AskTypeApproval {
				first, second = second, first
			}
			firstID := first(1, "requester")
			f.clock.Step(time.Second)
			secondID := second(2, "requester")
			infoID, approvalID := firstID, secondID
			if older == apiv1.AskTypeApproval {
				infoID, approvalID = secondID, firstID
			}

			f.n.tick(f.ctx)
			f.expectNotices(t, phoneAskNotice(approvalID))
			if seen := f.ledger(t).State.Seen; len(seen) != 1 || seen[approvalID] != approvalID {
				t.Fatalf("only the approval should have been recorded, got %v", seen)
			}
			f.restart(t)
			f.clock.Step(askRequesterInterval + noticeStoreTimeout - time.Second)
			f.n.tick(f.ctx)
			f.expectNotices(t, phoneAskNotice(approvalID))
			f.clock.Step(time.Second)
			f.n.tick(f.ctx)
			f.expectNotices(t, phoneAskNotice(approvalID), portalAskNotice(infoID))
			if seen := f.ledger(t).State.Seen; len(seen) != 2 || seen[infoID] != infoID || seen[approvalID] != approvalID {
				t.Fatalf("expected two groups, got %v", seen)
			}
		})
	}
}

func TestAskNotificationsCoalesceGrantsWithApprovals(t *testing.T) {
	f := newAskNoticeFixture(t)
	f.opts.ApprovalOrigin = "https://approval.example"
	f.restart(t)
	grantID := f.add(1, "requester")
	grant := f.reader.asks[grantID]
	grant.Type = apiv1.AskTypeGrant
	f.reader.asks[grantID] = grant
	f.clock.Step(time.Second)
	approvalID := f.addApproval(2, "requester")
	f.n.tick(f.ctx)
	f.expectNotices(t, phoneAskNotice(grantID))
	if seen := f.ledger(t).State.Seen; len(seen) != 2 || seen[approvalID] != grantID || seen[grantID] != grantID {
		t.Fatalf("expected the grant and approval in one group, got %v", seen)
	}
	f.clock.Step(askRequesterInterval + noticeStoreTimeout)
	f.n.tick(f.ctx)
	f.expectNotices(t, phoneAskNotice(grantID))
}

func TestAskNotificationsUsesFreshAskType(t *testing.T) {
	f := newAskNoticeFixture(t)
	f.opts.ApprovalOrigin = "https://approval.example"
	f.restart(t)
	id := f.addApproval(1, "requester")
	infoID := f.add(2, "requester")
	f.reader.beforeGet = func(id string) {
		a := f.reader.asks[id]
		a.Type, a.Scope = apiv1.AskTypeInfo, nil
		f.reader.asks[id] = a
	}
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(id))
	if seen := f.ledger(t).State.Seen; len(seen) != 2 || seen[id] != id || seen[infoID] != id {
		t.Fatalf("expected the representative and info sibling in one group, got %v", seen)
	}
}

func TestAskNotificationsApprovalOriginSwitchKeepsLedger(t *testing.T) {
	f := newAskNoticeFixture(t)
	oldest := f.add(1, "requester")
	f.clock.Step(time.Second)
	approval := f.addApproval(2, "requester")
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(oldest))
	if l := f.ledger(t); l.State.Seen[oldest] != oldest || l.State.Seen[approval] != oldest || len(l.Pages.Records) != 1 {
		t.Fatal("expected legacy mixed grouping before enabling the flag")
	}

	infoID := f.add(3, "requester")
	approvalID := f.addApproval(4, "requester")
	f.opts.ApprovalOrigin = "https://approval.example"
	f.restart(t)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(oldest))
	f.clock.Step(askRequesterInterval + noticeStoreTimeout)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(oldest), phoneAskNotice(approvalID))

	f.opts.ApprovalOrigin = ""
	f.restart(t)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(oldest), phoneAskNotice(approvalID))
	f.clock.Step(askRequesterInterval + noticeStoreTimeout)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(oldest), phoneAskNotice(approvalID), portalAskNotice(infoID))
	f.clock.Step(askRecipientInterval)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(oldest), phoneAskNotice(approvalID), portalAskNotice(infoID))
	if seen := f.ledger(t).State.Seen; len(seen) != 4 || seen[approval] != oldest || seen[approvalID] != approvalID || seen[infoID] != infoID {
		t.Fatalf("expected the old group and both new groups to survive flag changes, got %v", seen)
	}
}

func TestAskNotificationsCoalescePrivacyAndRestart(t *testing.T) {
	f := newAskNoticeFixture(t)
	first := f.add(1, "requester-private-uid")
	for i := 2; i <= 5; i++ {
		f.add(i, "requester-private-uid")
	}
	f.sender.before = func() {
		l := f.ledger(t)
		if len(l.State.Seen) != 5 || len(l.Pages.Records) != 1 || l.Pages.Records[0].State != pages.StateRecorded {
			t.Fatal("send preceded durable dedupe, rate and page reservation")
		}
	}
	f.n.tick(f.ctx)
	f.sender.before = nil
	if !f.n.NeedLeaderElection() || len(f.sender.notices) != 1 {
		t.Fatal("missing leader gate or coalescing")
	}
	n := f.sender.notices[0]
	if n.Title != "An agent needs your answer" || n.Message != "An agent needs your answer. The link opens on your home network." ||
		n.Priority != 0 || n.URL != "https://portal.example"+askNoticePath+"?ask="+first {
		t.Fatalf("unexpected push: %+v", n)
	}
	l := f.ledger(t)
	if len(l.State.Seen) != 5 || l.Pages.Records[0].State != pages.StateSent || l.Pages.Records[0].Correlation != first || l.Pages.Records[0].Source != askNoticeKind {
		t.Fatal("missing correlation/outcome")
	}
	raw, _ := json.Marshal(l)
	for _, forbidden := range []string{"private-question", "private-pr-title", "requester-private-uid", "fixture-session", "https://portal.example"} {
		if bytes.Contains(raw, []byte(forbidden)) || strings.Contains(f.logs.String(), forbidden) {
			t.Fatalf("private content persisted/logged: %s", forbidden)
		}
	}
	if l.Pages.Records[0].Title != "" || l.Pages.Records[0].Body != "" || l.Pages.Records[0].URL != "" {
		t.Fatal("page record included push content")
	}
	f.restart(t)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 1 {
		t.Fatal("restart repeated a push")
	}
	f.add(6, "requester-private-uid")
	f.clock.Step(5*time.Minute + noticeStoreTimeout - time.Second)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 1 {
		t.Fatal("requester interval violated")
	}
	f.clock.Step(time.Second)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 2 {
		t.Fatal("pending Ask not sent at requester boundary")
	}
	f.clock.Step(time.Hour)
	f.restart(t)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 2 {
		t.Fatal("dedupe was pruned for a live Ask")
	}
}

func TestAskNotificationsRecipientCapSurvivesRestart(t *testing.T) {
	f := newAskNoticeFixture(t)
	for i := 1; i <= 7; i++ {
		f.add(i, fmt.Sprintf("requester-%d", i))
	}
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 6 {
		t.Fatalf("first hour: %d", len(f.sender.notices))
	}
	f.restart(t)
	f.clock.Step(time.Hour + noticeStoreTimeout - time.Second)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 6 {
		t.Fatal("restart lost recipient cap")
	}
	f.clock.Step(time.Second)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 7 {
		t.Fatal("seventh Ask was not deferred to the next slot")
	}
}

func TestAskNotificationsShareRecipientCapAcrossKinds(t *testing.T) {
	f := newAskNoticeFixture(t)
	f.opts.ApprovalOrigin = "https://approval.example"
	f.restart(t)
	var want []Notice
	for i := 1; i < askRecipientCap; i++ {
		want = append(want, portalAskNotice(f.add(i, fmt.Sprintf("requester-%d", i))))
	}
	deferred := portalAskNotice(f.add(askRecipientCap, "deferred-requester"))
	f.clock.Step(time.Second)
	approval := f.addApproval(askRecipientCap+1, "approval-requester")
	want = append([]Notice{phoneAskNotice(approval)}, want...)
	f.n.tick(f.ctx)
	f.expectNotices(t, want...)
	f.restart(t)
	f.clock.Step(askRecipientInterval + noticeStoreTimeout - time.Second)
	f.n.tick(f.ctx)
	f.expectNotices(t, want...)
	f.clock.Step(time.Second)
	f.n.tick(f.ctx)
	f.expectNotices(t, append(want, deferred)...)
}

func TestAskNotificationsRetryPreservesKindAndLink(t *testing.T) {
	f := newAskNoticeFixture(t)
	f.opts.ApprovalOrigin = "https://approval.example"
	f.restart(t)
	info := f.add(1, "requester")
	f.clock.Step(time.Second)
	approval := f.addApproval(2, "requester")
	f.sender.err = errPushoverCredentials
	f.n.tick(f.ctx)
	phone := phoneAskNotice(approval)
	f.expectNotices(t, phone)

	f.sender.err = nil
	f.restart(t)
	f.clock.Step(askRequesterInterval + noticeStoreTimeout - time.Second)
	f.n.tick(f.ctx)
	f.expectNotices(t, phone)
	f.clock.Step(time.Second)
	f.n.tick(f.ctx)
	f.expectNotices(t, phone, phone)
	if l := f.ledger(t); len(l.State.Seen) != 1 || len(l.Pages.Records) != 1 || l.Pages.Records[0].Attempts != 2 || l.Pages.Records[0].State != pages.StateSent {
		t.Fatal("expected only the retried approval to be recorded as sent")
	}
	f.clock.Step(askRequesterInterval + noticeStoreTimeout)
	f.n.tick(f.ctx)
	f.expectNotices(t, phone, phone, portalAskNotice(info))
}

func TestAskNotificationsApprovalOriginSwitchWithPendingRetry(t *testing.T) {
	const phoneOrigin = "https://approval.example"
	for _, tc := range []struct {
		name          string
		before, after string
		first, retry  func(string) Notice
	}{
		{name: "enable", after: phoneOrigin, first: portalAskNotice, retry: phoneAskNotice},
		{name: "disable", before: phoneOrigin, first: phoneAskNotice, retry: portalAskNotice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.opts.ApprovalOrigin = tc.before
			f.restart(t)
			approval := f.addApproval(1, "requester")
			f.clock.Step(time.Second)
			f.add(2, "requester")
			f.sender.err = errPushoverCredentials
			f.n.tick(f.ctx)
			first := tc.first(approval)
			f.expectNotices(t, first)
			seen := f.ledger(t).State.Seen

			f.sender.err = nil
			f.opts.ApprovalOrigin = tc.after
			f.restart(t)
			f.clock.Step(askRequesterInterval + noticeStoreTimeout - time.Second)
			f.n.tick(f.ctx)
			f.expectNotices(t, first)
			f.clock.Step(time.Second)
			f.n.tick(f.ctx)
			f.expectNotices(t, first, tc.retry(approval))
			l := f.ledger(t)
			if !maps.Equal(seen, l.State.Seen) || len(l.Pages.Records) != 1 || l.Pages.Records[0].Attempts != 2 || l.Pages.Records[0].State != pages.StateSent {
				t.Fatal("flag change altered retry group membership or outcome")
			}
		})
	}
}

func TestAskNotificationOutcomesAndRetryBound(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rc       Receipt
		err      error
		state    pages.State
		attempts int
	}{
		{"sent", Receipt{Status: 200, Confirmed: true}, nil, pages.StateSent, 1},
		{"timeout", Receipt{}, errors.New("private-question-token-should-not-be-logged"), pages.StateAmbiguous, 1},
		{"unconfirmed-2xx", Receipt{Status: 200}, nil, pages.StateAmbiguous, 1},
		{"server-error", Receipt{}, &SendError{Status: 500}, pages.StateAmbiguous, 1},
		{"refusal", Receipt{}, &SendError{Status: 400}, pages.StateFailed, 1},
		{"rate-refusal", Receipt{}, &SendError{Status: 429}, pages.StateFailed, 1},
		{"before-send", Receipt{}, errPushoverCredentials, pages.StateFailed, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.add(1, "requester")
			f.sender.rc, f.sender.err = tc.rc, tc.err
			f.n.tick(f.ctx)
			f.restart(t)
			f.clock.Step(5*time.Minute + noticeStoreTimeout - time.Second)
			f.n.tick(f.ctx)
			if len(f.sender.notices) != 1 {
				t.Fatal("retried too early")
			}
			f.clock.Step(time.Second)
			f.n.tick(f.ctx)
			f.clock.Step(time.Hour)
			f.restart(t)
			f.n.tick(f.ctx)
			if len(f.sender.notices) != tc.attempts {
				t.Fatalf("got %d attempts, want %d", len(f.sender.notices), tc.attempts)
			}
			l := f.ledger(t)
			if l.Pages.Records[0].State != tc.state || l.Pages.Records[0].Attempts != tc.attempts {
				t.Fatalf("dishonest page: %+v", l.Pages.Records[0])
			}
			if strings.Contains(f.logs.String(), "private-question") {
				t.Fatal("sender error leaked")
			}
		})
	}
}

func TestAskNotificationsRetryCanSucceedOrBeCancelled(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprint(closed), func(t *testing.T) {
			f := newAskNoticeFixture(t)
			id := f.add(1, "requester")
			f.sender.err = errPushoverCredentials
			f.n.tick(f.ctx)
			f.sender.err = nil
			f.clock.Step(5*time.Minute + noticeStoreTimeout)
			if closed {
				a := f.reader.asks[id]
				a.State = apiv1.AskStateAnswered
				f.reader.asks[id] = a
			}
			f.restart(t)
			f.n.tick(f.ctx)
			want := 2
			if closed {
				want = 1
			}
			if len(f.sender.notices) != want {
				t.Fatal("wrong retry count")
			}
			if !closed && f.ledger(t).Pages.Records[0].State != pages.StateSent {
				t.Fatal("successful retry was not sent")
			}
		})
	}
}

type failingAskNotificationStore struct {
	askNotificationStore
	saves  int
	failAt int
	commit bool
}

func (s *failingAskNotificationStore) save(ctx context.Context, l *askNotificationLedger) error {
	s.saves++
	if s.saves == s.failAt {
		if s.commit {
			if err := s.askNotificationStore.save(ctx, l); err != nil {
				return err
			}
		}
		return errAskNotifications
	}
	return s.askNotificationStore.save(ctx, l)
}

func TestAskNotificationsWriteAheadFailureAndUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
		commit bool
		sends  int
		page   pages.State
	}{
		{"reservation-refused", 1, false, 0, pages.StateSent},
		{"reservation-unconfirmed", 1, true, 0, pages.StateRecorded},
		{"outcome-lost", 2, false, 1, pages.StateRecorded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.add(1, "requester")
			f.n.store = &failingAskNotificationStore{askNotificationStore: f.store, failAt: tc.failAt, commit: tc.commit}
			f.n.tick(f.ctx)
			if len(f.sender.notices) != tc.sends {
				t.Fatal("sent without confirmed reservation")
			}
			f.restart(t)
			f.clock.Step(time.Hour)
			f.n.tick(f.ctx)
			want := tc.sends
			if tc.failAt == 1 && !tc.commit {
				want = 1
			} // definitely no stored reservation or send
			if len(f.sender.notices) != want || f.ledger(t).Pages.Records[0].State != tc.page {
				t.Fatal("Unknown attempt replayed or incorrectly recorded")
			}
		})
	}
}

func TestAskNotificationWindowDST(t *testing.T) {
	for _, tc := range []struct{ name, window, now, next string }{
		{"empty-all-hours", "", "2026-11-01T04:30:00Z", "2026-11-01T04:30:00Z"},
		{"fall-back-next-morning", "09:00-21:00", "2026-11-01T02:30:00Z", "2026-11-01T14:00:00Z"},
		{"spring-forward-next-morning", "09:00-21:00", "2026-03-08T03:30:00Z", "2026-03-08T13:00:00Z"},
		{"nonexistent-start", "02:30-04:00", "2026-03-08T06:45:00Z", "2026-03-08T07:00:00Z"},
		{"first-repeated-start", "01:30-02:30", "2026-11-01T05:10:00Z", "2026-11-01T05:30:00Z"},
		{"second-repeated-start", "01:30-02:30", "2026-11-01T06:10:00Z", "2026-11-01T06:30:00Z"},
		{"overnight", "21:00-09:00", "2026-10-29T14:00:00Z", "2026-10-30T01:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := AskNotificationOptions{Window: tc.window, Timezone: "America/New_York"}
			w, err := o.window()
			if err != nil {
				t.Fatal(err)
			}
			now, _ := time.Parse(time.RFC3339, tc.now)
			if got := w.next(now).UTC().Format(time.RFC3339); got != tc.next {
				t.Fatalf("next=%s want=%s", got, tc.next)
			}
		})
	}
	f := newAskNoticeFixture(t)
	f.opts.Window = "09:00-21:00"
	f.opts.Timezone = "America/New_York"
	f.clock.SetTime(time.Date(2026, 11, 1, 2, 30, 0, 0, time.UTC))
	f.add(1, "requester")
	f.restart(t)
	f.n.tick(f.ctx)
	if f.reader.reads != 0 || len(f.sender.notices) != 0 || len(f.ledger(t).State.Seen) != 0 {
		t.Fatal("quiet hours consumed work/caps")
	}
	f.clock.SetTime(time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC))
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 1 {
		t.Fatal("did not defer to DST-aware window start")
	}
}

func TestAskNotificationsOffAndUnavailable(t *testing.T) {
	n, err := newAskNotifier(AskNotificationOptions{}, nil, nil, nil, nil, logr.Discard())
	if err != nil || n != nil {
		t.Fatal("off flag created a runnable")
	}
	for _, tc := range []string{"list-error", "corrupt-state", "missing-cm", "closed-at-get", "expired", "approval-expired"} {
		t.Run(tc, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			id := f.add(1, "requester")
			switch tc {
			case "list-error":
				f.reader.err = errors.New("unavailable")
			case "corrupt-state":
				cm := &corev1.ConfigMap{}
				if err := f.store.client.Get(f.ctx, f.store.name, cm); err != nil {
					t.Fatal(err)
				}
				cm.Data = map[string]string{askNotificationStateKey: "damaged"}
				if err := f.store.client.Update(f.ctx, cm); err != nil {
					t.Fatal(err)
				}
			case "missing-cm":
				if err := f.store.client.Delete(f.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: f.store.name.Name, Namespace: f.store.name.Namespace}}); err != nil {
					t.Fatal(err)
				}
			case "closed-at-get":
				f.reader.beforeGet = func(id string) { a := f.reader.asks[id]; a.State = apiv1.AskStateWithdrawn; f.reader.asks[id] = a }
			case "expired":
				a := f.reader.asks[id]
				a.ExpiresAt = f.clock.Now()
				f.reader.asks[id] = a
			case "approval-expired":
				a := f.reader.asks[id]
				a.Type = apiv1.AskTypeApproval
				a.Scope = &apiv1.AskScope{ExpiresAt: f.clock.Now()}
				f.reader.asks[id] = a
			}
			f.n.tick(f.ctx)
			if len(f.sender.notices) != 0 {
				t.Fatal("sent while unavailable or no longer open")
			}
		})
	}
}

func TestAskNotificationsIncompleteScanSendsWithoutPruning(t *testing.T) {
	f := newAskNoticeFixture(t)
	unreadable := f.add(1, "requester-1")
	f.n.tick(f.ctx)
	f.clock.Step(65 * time.Minute) // old enough for a complete scan to prune
	delete(f.reader.asks, unreadable)
	readable := f.add(2, "requester-2")
	f.reader.incomplete = true
	f.n.tick(f.ctx)
	l := f.ledger(t)
	if len(f.sender.notices) != 2 || l.State.Seen[readable] != readable {
		t.Fatal("incomplete scan blocked a readable Ask")
	}
	if l.State.Seen[unreadable] != unreadable {
		t.Fatal("incomplete scan pruned an unreadable Ask's dedupe")
	}
	f.restart(t)
	f.n.tick(f.ctx)
	if len(f.sender.notices) != 2 {
		t.Fatal("incomplete scan replayed a readable Ask")
	}
	f.reader.incomplete = false
	f.clock.Step(askRequesterInterval + noticeStoreTimeout)
	f.add(3, "requester-3") // persist the completed scan's prune with a new reservation
	f.n.tick(f.ctx)
	if _, exists := f.ledger(t).State.Seen[unreadable]; exists {
		t.Fatal("complete scan did not prune an absent Ask")
	}
}

func TestAskNotificationsInvalidConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options AskNotificationOptions
		notices NoticeOptions
		leader  bool
	}{
		{name: "missing-origin", options: AskNotificationOptions{Enabled: true}, leader: true},
		{name: "missing-portal-origin", options: AskNotificationOptions{Enabled: true, ApprovalOrigin: "https://approval.example"}, leader: true},
		{name: "same-origin", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example", ApprovalOrigin: "https://PORTAL.example:443/"}, leader: true},
		{name: "invalid-origin", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://token@portal.example"}, leader: true},
		{name: "invalid-approval-origin", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example", ApprovalOrigin: "https://token@approval.example"}, leader: true},
		{name: "bad-window", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example", Window: "bad"}, leader: true},
		{name: "non-https", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example"}, notices: NoticeOptions{URL: "http://push.example"}, leader: true},
		{name: "shared-default-ledger", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example", StateConfigMap: DefaultNoticeStateConfigMap}, leader: true},
		{name: "shared-custom-ledger", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example", StateConfigMap: "shared"}, notices: NoticeOptions{StateConfigMap: "shared"}, leader: true},
		{name: "no-leader", options: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))
			o := tc.options.DisableInvalid(tc.notices, tc.leader, log)
			o = o.DisableInvalid(tc.notices, tc.leader, log)
			if o.Enabled || strings.Count(logs.String(), `"msg":"ask notifications disabled: invalid configuration"`) != 1 || strings.Contains(logs.String(), "example") {
				t.Fatalf("invalid config not safely disabled once: enabled=%v logs=%s", o.Enabled, logs.String())
			}
		})
	}
}

func TestAskNotificationsInvalidConfigKeepsTokenKeeperRunning(t *testing.T) {
	cfg := envConfig(t)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const namespace = "ask-notification-keeper"
	const publicNamespace = "ask-notification-agents"
	secret := types.NamespacedName{Namespace: publicNamespace, Name: "gh-token"}
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: publicNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: publicNamespace, Name: secret.Name}},
	} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	k := keys(t)
	gh := newFakeGitHub(t, &k[0].PublicKey, time.Now)
	app := gh.app(writeAppDir(t, k[0]))
	// Keep the synthetic login worker's Unix socket path short. Its journal
	// is absent in envtest, so it cannot refresh or publish any credential.
	loginDir := testsock.ShortDir(t, "an")
	ctx, cancel := context.WithCancel(ctx)
	r := &running{cancel: cancel, done: make(chan error, 1), logs: &logBuffer{}}
	t.Cleanup(func() { r.stop(t) })
	go func() {
		r.done <- Run(ctx, cfg, Options{
			Namespace: namespace, GHTokenSecret: secret, GitHubApp: app,
			LeaderElect: true, MetricsAddr: "0", ProbeAddr: "0", Log: r.logs.logger(),
			AskNotifications: AskNotificationOptions{Enabled: true, PortalOrigin: "https://portal.example", Window: "invalid-private-window"},
			Notices:          NoticeOptions{URL: "http://push.example"},
			CodexAuth:        CodexOptions{Enabled: true, LoginDir: loginDir},
		})
	}()
	onServer(t, "the token keeper to mint despite invalid Ask settings", func() bool {
		var s corev1.Secret
		return c.Get(ctx, secret, &s) == nil && len(s.Data[GHTokenKey]) > 0
	})
	r.stop(t)
	if logs := r.logs.String(); strings.Count(logs, "ask notifications disabled: invalid configuration") != 1 || strings.Contains(logs, "invalid-private-window") {
		t.Fatalf("missing fixed configuration diagnostic: %s", logs)
	}
}

func TestAskNotificationPartialStateFailsClosed(t *testing.T) {
	for _, raw := range []string{`{}`, `null`, `{"version":1}`, `{"version":1,"seen":{},"groups":{}}`} {
		t.Run(raw, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.add(1, "requester")
			f.n.tick(f.ctx)
			var cm corev1.ConfigMap
			if err := f.store.client.Get(f.ctx, f.store.name, &cm); err != nil {
				t.Fatal(err)
			}
			cm.Data[askNotificationStateKey] = raw
			if err := f.store.client.Update(f.ctx, &cm); err != nil {
				t.Fatal(err)
			}
			f.restart(t)
			f.clock.Step(time.Hour)
			f.n.tick(f.ctx)
			if len(f.sender.notices) != 1 {
				t.Fatal("partial state replayed a previous attempt")
			}
			if _, err := f.store.load(f.ctx); err == nil {
				t.Fatal("partial/reset state was accepted")
			}
		})
	}
	f := newAskNoticeFixture(t)
	l := f.ledger(t)
	l.State.Groups["ask-0000000000000001"] = askNotificationAttempt{Requester: strings.Repeat("a", 64), Times: []int64{f.clock.Now().Unix()}}
	if l.State.valid() {
		t.Fatal("orphan attempt accepted, could erase rate history")
	}
}

type delayedAskNotificationStore struct {
	askNotificationStore
	clock *clocktesting.FakeClock
	delay time.Duration
}

func (s *delayedAskNotificationStore) save(ctx context.Context, l *askNotificationLedger) error {
	if s.delay != 0 {
		s.clock.Step(s.delay)
		s.delay = 0
	}
	return s.askNotificationStore.save(ctx, l)
}

func TestAskNotificationsSlowReadsAndReservationBoundaries(t *testing.T) {
	t.Run("slow-get-does-not-backdate-cap", func(t *testing.T) {
		f := newAskNoticeFixture(t)
		f.add(1, "requester")
		f.reader.beforeGet = func(string) { f.clock.Step(4*time.Minute + 50*time.Second); f.reader.beforeGet = nil }
		f.n.tick(f.ctx)
		if len(f.sender.notices) != 1 {
			t.Fatal("first send missing")
		}
		first := f.clock.Now()
		f.add(2, "requester")
		f.clock.Step(10 * time.Second)
		f.n.tick(f.ctx)
		if len(f.sender.notices) != 1 {
			t.Fatal("slow GET shortened requester interval")
		}
		f.clock.SetTime(first.Add(5*time.Minute + noticeStoreTimeout))
		f.n.tick(f.ctx)
		if len(f.sender.notices) != 2 {
			t.Fatal("deferred send missing")
		}
	})
	for _, phase := range []string{"get", "save"} {
		t.Run("window-closes-during-"+phase, func(t *testing.T) {
			f := newAskNoticeFixture(t)
			f.clock.SetTime(time.Date(2026, 10, 30, 0, 59, 59, 0, time.UTC)) // 20:59:59 New York
			f.add(1, "requester")
			f.opts.Window = "09:00-21:00"
			f.restart(t)
			if phase == "get" {
				f.reader.beforeGet = func(string) { f.clock.Step(2 * time.Second); f.reader.beforeGet = nil }
			} else {
				f.n.store = &delayedAskNotificationStore{askNotificationStore: f.store, clock: f.clock, delay: 2 * time.Second}
			}
			f.n.tick(f.ctx)
			if len(f.sender.notices) != 0 {
				t.Fatal("sent after allowed window closed")
			}
			f.clock.SetTime(time.Date(2026, 10, 30, 13, 0, 0, 0, time.UTC))
			f.n.tick(f.ctx)
			if len(f.sender.notices) != 1 {
				t.Fatal("definite no-send not deferred to next window")
			}
		})
	}
	t.Run("late-save-cannot-dispatch", func(t *testing.T) {
		f := newAskNoticeFixture(t)
		f.add(1, "requester")
		f.n.store = &delayedAskNotificationStore{askNotificationStore: f.store, clock: f.clock, delay: noticeStoreTimeout + time.Second}
		f.n.tick(f.ctx)
		if len(f.sender.notices) != 0 || f.ledger(t).Pages.Records[0].State != pages.StateFailed {
			t.Fatal("late save sent a backdated reservation")
		}
		f.clock.Step(5*time.Minute + noticeStoreTimeout)
		f.n.tick(f.ctx)
		if len(f.sender.notices) != 1 {
			t.Fatal("late reservation did not use bounded pre-send retry")
		}
	})
}

func TestAskNotificationsSkipEndedRequesterBeforeDispatch(t *testing.T) {
	f := newAskNoticeFixture(t)
	closedID := f.add(1, "same-requester")
	openID := f.add(2, "same-requester")
	gets := 0
	f.reader.beforeGet = func(id string) {
		if id != closedID {
			return
		}
		gets++
		if gets == 2 {
			if f.ledger(t).State.Seen[closedID] != closedID {
				t.Fatal("closure did not occur after reservation")
			}
			ask := f.reader.asks[id]
			ask.State = apiv1.AskStateWithdrawn
			ask.Closure = &apiv1.AskClosure{Reason: apiv1.AskClosureRequesterEnded, At: f.clock.Now()}
			f.reader.asks[id] = ask
		}
	}
	f.n.tick(f.ctx)
	if gets != 2 || len(f.sender.notices) != 0 {
		t.Fatalf("queued closure sent a push: reads=%d sends=%d", gets, len(f.sender.notices))
	}
	f.clock.Step(askRequesterInterval + noticeStoreTimeout)
	f.n.tick(f.ctx)
	if gets != 2 || len(f.sender.notices) != 1 || !strings.HasSuffix(f.sender.notices[0].URL, openID) {
		t.Fatal("closed Ask was retried or another request lost its push")
	}
}

func TestAskNotificationsRepeatOnlyConfirmedNoDispatch(t *testing.T) {
	f := newAskNoticeFixture(t)
	id := f.add(1, "requester")
	firstReservation := f.clock.Now().Add(noticeStoreTimeout)
	for i, delay := range []time.Duration{6 * time.Second, 6 * time.Second, 3 * time.Second, 3 * time.Second} {
		f.restart(t)
		store := &delayedAskNotificationStore{askNotificationStore: f.store, clock: f.clock, delay: delay}
		f.n.store = store
		gets := 0
		f.reader.getError = func(ctx context.Context, _ string) error {
			gets++
			if gets == 1 {
				return nil
			}
			deadline, ok := ctx.Deadline()
			if remaining := time.Until(deadline); !ok || remaining <= 0 || remaining > noticeStoreTimeout-delay {
				t.Errorf("dispatch read budget = %v, want at most %v", remaining, noticeStoreTimeout-delay)
			}
			return errors.New("synthetic dispatch read failure")
		}
		f.n.tick(f.ctx)
		wantGets := 1
		if delay < noticeStoreTimeout {
			wantGets = 2
		}
		l := f.ledger(t)
		g := l.State.Groups[id]
		if gets != wantGets || len(f.sender.notices) != 0 || len(g.Times) != 1 || g.RetryAt <= 0 ||
			len(l.Pages.Records) != 1 || l.Pages.Records[0].Attempts != i+1 {
			t.Fatalf("retry %d: reads=%d sends=%d group=%+v", i+1, gets, len(f.sender.notices), g)
		}
		f.clock.SetTime(time.Unix(g.RetryAt-1, 0))
		f.n.tick(f.ctx)
		if gets != wantGets {
			t.Fatal("retry used the slot before requester spacing elapsed")
		}
		f.clock.Step(time.Second)
	}
	f.reader.getError = nil
	f.restart(t)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(id))

	// The four failed reservations still occupy their hourly slots across
	// restart. Only one more requester fits until the first one ages out.
	second, third := f.add(2, "second"), f.add(3, "third")
	f.restart(t)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(id), portalAskNotice(second))
	f.clock.SetTime(firstReservation.Add(askRecipientInterval - time.Second))
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(id), portalAskNotice(second))
	f.clock.Step(time.Second)
	f.n.tick(f.ctx)
	f.expectNotices(t, portalAskNotice(id), portalAskNotice(second), portalAskNotice(third))
	a := f.ledger(t).Pages.Find(askNoticeKind + ":" + id)
	if a == nil || a.Attempts != 5 || a.SentCount != 1 || a.State != pages.StateSent {
		t.Fatalf("unexpected retry record: %+v", a)
	}
}

func TestAskNotificationLedgerBoundsAndCAS(t *testing.T) {
	f := newAskNoticeFixture(t)
	l := f.ledger(t)
	for i := 0; i < askNotifyMaxIDs; i++ {
		id := fmt.Sprintf("ask-%016x", i)
		l.State.Seen[id] = id
		l.State.Groups[id] = askNotificationAttempt{Requester: strings.Repeat("a", 64), Times: []int64{f.clock.Now().Unix(), f.clock.Now().Add(5 * time.Minute).Unix()}}
	}
	if err := f.store.save(f.ctx, l); err != nil {
		t.Fatal("namespace-capacity ledger does not fit", err)
	}
	stale := f.ledger(t)
	newer := f.ledger(t)
	if err := f.store.save(f.ctx, newer); err != nil {
		t.Fatal(err)
	}
	// Ensure the concurrent write changes resourceVersion in the fake client.
	cm := &corev1.ConfigMap{}
	if err := f.store.client.Get(f.ctx, f.store.name, cm); err != nil {
		t.Fatal(err)
	}
	cm.Annotations = map[string]string{"writer": "newer"}
	if err := f.store.client.Update(f.ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := f.store.save(f.ctx, stale); err == nil {
		t.Fatal("stale ledger CAS accepted")
	}
	newer = f.ledger(t)
	live := map[string]bool{"ask-0000000000000000": true}
	newer.prune(live, f.clock.Now().Add(time.Hour))
	if len(newer.State.Seen) != askNotifyMaxIDs {
		t.Fatal("pruned recent rate state")
	}
	newer.prune(live, f.clock.Now().Add(65*time.Minute))
	if len(newer.State.Seen) != 1 || len(newer.State.Groups) != 1 {
		t.Fatal("did not bound absent IDs after rate window")
	}
}
