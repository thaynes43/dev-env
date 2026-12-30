package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const phoneRemovalURL = "https://approvals.example/phones"

type phoneNoticeFixture struct {
	t      *testing.T
	kube   client.WithWatch
	clk    *clocktesting.FakeClock
	push   *pushoverFake
	opts   Options
	worker *phoneNotifier
}

func newPhoneNoticeFixture(t *testing.T) *phoneNoticeFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ns := "operator-namespace"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: PhoneNoticeConfigMap, UID: "phone-ledger"},
		Data:       map[string]string{phoneNoticeDataKey: "{}"},
	}
	f := &phoneNoticeFixture{
		t: t, kube: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build(),
		clk:  clocktesting.NewFakeClock(time.Date(2026, time.December, 30, 7, 25, 14, 0, time.UTC)),
		push: newPushoverFake(t),
	}
	f.push.mu.Lock()
	f.push.okBody = `{"status":1,"request":"test-receipt"}`
	f.push.mu.Unlock()
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	user := filepath.Join(dir, "user")
	for path, value := range map[string]string{token: "fake-token", user: "fake-user"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.opts = Options{
		Namespace: ns, LeaderElect: true, Clock: f.clk, Log: logr.Discard(),
		PhoneNotices: PhoneNoticeOptions{Enabled: true, Link: phoneRemovalURL},
		Notices:      NoticeOptions{TokenFile: token, UserFile: user},
	}
	f.worker = f.newWorker(f.kube)
	return f
}

func (f *phoneNoticeFixture) newWorker(c client.Client) *phoneNotifier {
	f.t.Helper()
	n, err := phoneNotifierFor(f.opts, c)
	if err != nil || n == nil {
		f.t.Fatalf("new phone worker: %v", err)
	}
	n.sender.URL = f.push.srv.URL
	n.sender.Client = f.push.srv.Client()
	return n
}

func phoneNoticeTestID(n int) string { return fmt.Sprintf("%064x", n) }

func (f *phoneNoticeFixture) append(id int) {
	f.t.Helper()
	now := f.clk.Now()
	if err := f.worker.store.Enqueue(f.t.Context(), phoneNoticeTestID(id), now, now); err != nil {
		f.t.Fatal(err)
	}
}

func (f *phoneNoticeFixture) load() (*corev1.ConfigMap, phoneNoticeLedger) {
	f.t.Helper()
	cm, entries, err := f.worker.store.load(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return cm, entries
}

func (f *phoneNoticeFixture) sent(id int) bool {
	f.t.Helper()
	_, entries := f.load()
	entry, ok := entries[phoneNoticeTestID(id)]
	if !ok {
		f.t.Fatalf("entry %d disappeared", id)
	}
	return !entry.SentAt.IsZero()
}

type phoneNoticeLog struct {
	Time       time.Duration
	Level, Msg string
}

func (f *phoneNoticeFixture) captureLogs() *logBuffer {
	logs := &logBuffer{}
	start := f.clk.Now()
	f.opts.Log = logr.FromSlogHandler(slog.NewJSONHandler(logs, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.TimeKey {
				return slog.Duration(slog.TimeKey, f.clk.Since(start))
			}
			return attr
		},
	}))
	return logs
}

func assertPhoneNoticeLogs(t *testing.T, logs *logBuffer, want ...phoneNoticeLog) {
	t.Helper()
	var got []phoneNoticeLog
	d := json.NewDecoder(strings.NewReader(logs.String()))
	for d.More() {
		var entry phoneNoticeLog
		if err := d.Decode(&entry); err != nil {
			t.Fatal(err)
		}
		got = append(got, entry)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("phone notice logs = %+v, want %+v", got, want)
	}
}

func TestPhoneNotifierOffAndLeaderOnly(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	off := f.opts
	off.PhoneNotices = PhoneNoticeOptions{Link: "invalid"}
	off.LeaderElect = false
	if n, err := phoneNotifierFor(off, nil); n != nil || err != nil {
		t.Fatalf("off constructed a notifier without a client: %v", err)
	}
	disabledElection := f.opts
	disabledElection.LeaderElect = false
	if n, err := phoneNotifierFor(disabledElection, nil); n != nil || err == nil {
		t.Fatal("phone notices could start without leader election")
	}
	if !f.worker.NeedLeaderElection() {
		t.Fatal("phone worker does not require election")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.worker.Start(ctx); err != nil || f.push.count() != 0 {
		t.Fatalf("stopped worker did not exit cleanly: %v", err)
	}
}

func TestPhoneNotifierFixedPushAtNightAndDedupe(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	f.opts.AskNotifications = AskNotificationOptions{Enabled: true, Window: "09:00-17:00"}
	f.opts.Notices.WindowStart, f.opts.Notices.WindowEnd = "09:00", "17:00"
	f.opts.Notices.Disabled = true
	f.worker = f.newWorker(f.kube)
	f.append(1)
	f.append(2)
	f.worker.tick(t.Context())

	want := url.Values{
		"token": {"fake-token"}, "user": {"fake-user"}, "priority": {"1"},
		"title":     {"New approval phone"},
		"message":   {"A phone was set up to approve agent requests at 2026-12-30 02:25:14 EST -05:00. If this was not you, remove it now."},
		"url":       {phoneRemovalURL},
		"url_title": {"Manage approval phones"},
	}
	if f.push.count() != 1 || !reflect.DeepEqual(f.push.last().form, want) || f.push.last().method != http.MethodPost {
		t.Fatalf("unexpected Pushover request, push count %d", f.push.count())
	}
	if !f.sent(1) || f.sent(2) {
		t.Fatal("receipt must mark only the accepted notice")
	}
	f.clk.Step(phoneNoticePoll)
	f.worker.tick(t.Context())
	// An operator retry followed by a keeper restart must still see the receipt.
	f.append(1)
	restarted := f.newWorker(f.kube)
	restarted.tick(t.Context())
	if f.push.count() != 2 || !f.sent(2) {
		t.Fatalf("two enrollment IDs must yield two accepted pushes, got %d", f.push.count())
	}
}

func TestPhoneNotifierBacksOffUntilPushoverConfirms(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	f.append(1)
	f.push.setStatus(http.StatusUnauthorized)
	f.worker.tick(t.Context())
	f.clk.Step(phoneNoticeRetryMin - time.Nanosecond)
	f.worker.tick(t.Context())
	if f.push.count() != 1 || f.sent(1) {
		t.Fatal("refusal was marked sent or retried too soon")
	}

	f.push.mu.Lock()
	f.push.status = http.StatusOK
	f.push.okBody = `{"status":0}`
	f.push.mu.Unlock()
	f.clk.Step(time.Nanosecond)
	f.worker.tick(t.Context())
	f.clk.Step(2*phoneNoticeRetryMin - time.Nanosecond)
	f.worker.tick(t.Context())
	if f.push.count() != 2 || f.sent(1) {
		t.Fatal("an unconfirmed 200 was recorded or retried too soon")
	}
	// An enrollment that is due can go out while the older one is waiting.
	f.append(2)
	f.push.mu.Lock()
	f.push.okBody = `{"status":1,"request":"test-receipt"}`
	f.push.mu.Unlock()
	f.worker.tick(t.Context())
	if !f.sent(2) || f.sent(1) {
		t.Fatal("backoff held a different enrollment")
	}
	f.clk.Step(time.Nanosecond)
	f.worker.tick(t.Context())
	if f.push.count() != 4 || !f.sent(1) {
		t.Fatal("retry did not resume and record the first acceptance")
	}
}

func TestPhoneNotifierRetryBackoffStaysBounded(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	f.append(1)
	f.push.setStatus(http.StatusTooManyRequests)
	delays := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 5 * time.Minute, 5 * time.Minute,
	}
	for i, delay := range delays {
		f.worker.tick(t.Context())
		if f.push.count() != i+1 {
			t.Fatalf("attempt %d was not made when due", i+1)
		}
		f.clk.Step(delay - time.Nanosecond)
		f.worker.tick(t.Context())
		if f.push.count() != i+1 {
			t.Fatalf("attempt %d was retried before %v", i+1, delay)
		}
		f.clk.Step(time.Nanosecond)
	}
	f.push.setStatus(http.StatusOK)
	f.worker.tick(t.Context())
	if f.push.count() != len(delays)+1 || !f.sent(1) {
		t.Fatal("the next due attempt did not succeed after repeated refusals")
	}
}

func TestPhoneNotifierReceiptConflictPreservesConcurrentEnrollment(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	f.append(1)
	var updates int
	writer := interceptor.NewClient(f.kube, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates++
			if updates == 1 {
				f.append(2)
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	worker := f.newWorker(writer)
	worker.tick(t.Context())
	if f.push.count() != 1 || f.sent(1) || f.sent(2) {
		t.Fatal("stale resourceVersion write overwrote an enrollment")
	}
	worker.tick(t.Context())
	if f.push.count() != 2 || !f.sent(1) || !f.sent(2) {
		t.Fatal("receipt retry must record both distinct pushes in the next update")
	}
}

func TestPhoneNotifierSendsDuringHourOfFailedUpdates(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	logs := f.captureLogs()
	start := f.clk.Now()
	allowUpdates := false
	const rawError = "synthetic writer failure with private material"
	writer := interceptor.NewClient(f.kube, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if !allowUpdates {
				return errors.New(rawError + " " + phoneNoticeTestID(1) + " " + phoneRemovalURL + " fake-token fake-user")
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	worker := f.newWorker(writer)
	var added int
	for elapsed := time.Duration(0); elapsed < time.Hour; elapsed += phoneNoticePoll {
		if elapsed%(20*time.Minute) == 0 {
			added++
			f.append(added)
		}
		worker.tick(t.Context())
		if f.push.count() != added {
			t.Fatalf("at %v: got %d pushes, want %d", elapsed, f.push.count(), added)
		}
		f.clk.Step(phoneNoticePoll)
	}
	_, pending := f.load()
	if len(pending) != 3 {
		t.Fatalf("found %d notices before recovery, want 3", len(pending))
	}
	for _, entry := range pending {
		if !entry.SentAt.IsZero() {
			t.Fatal("a receipt was recorded while updates were failing")
		}
	}
	allowUpdates = true
	worker.tick(t.Context())
	_, recorded := f.load()
	for id := 1; id <= 3; id++ {
		want := start.Add(time.Duration(id-1) * 20 * time.Minute)
		if !recorded[phoneNoticeTestID(id)].SentAt.Equal(want) {
			t.Fatalf("notice %d did not retain its original send time", id)
		}
	}
	f.clk.Step(10 * time.Minute)
	worker.tick(t.Context())
	if f.push.count() != 3 {
		t.Fatalf("got %d pushes after recovery, want 3", f.push.count())
	}
	assertPhoneNoticeLogs(t, logs,
		phoneNoticeLog{0, "ERROR", "phone notice ledger update failed"},
		phoneNoticeLog{10 * time.Minute, "ERROR", "phone notice ledger update failed"},
		phoneNoticeLog{20 * time.Minute, "ERROR", "phone notice ledger update failed"},
		phoneNoticeLog{30 * time.Minute, "ERROR", "phone notice ledger update failed"},
		phoneNoticeLog{40 * time.Minute, "ERROR", "phone notice ledger update failed"},
		phoneNoticeLog{50 * time.Minute, "ERROR", "phone notice ledger update failed"},
		phoneNoticeLog{time.Hour, "INFO", "phone notice ledger updates recovered"},
	)
	assertNoMaterial(t, logs.String(), nil, rawError, phoneNoticeTestID(1), phoneRemovalURL, "fake-token", "fake-user")
}

func TestPhoneNotifierReportsUnsentNoticeAndRecovery(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	logs := f.captureLogs()
	worker := f.newWorker(f.kube)
	f.append(1)
	f.push.setStatus(http.StatusServiceUnavailable)
	for elapsed := time.Duration(0); elapsed <= 25*time.Minute; elapsed += phoneNoticePoll {
		if elapsed == 20*time.Minute {
			f.push.setStatus(http.StatusOK)
		}
		worker.tick(t.Context())
		f.clk.Step(phoneNoticePoll)
	}
	if !f.sent(1) {
		t.Fatal("expected the notice to be sent after Pushover recovered")
	}
	assertPhoneNoticeLogs(t, logs,
		phoneNoticeLog{5 * time.Minute, "ERROR", "phone notice unsent for at least five minutes"},
		phoneNoticeLog{15 * time.Minute, "ERROR", "phone notice unsent for at least five minutes"},
		phoneNoticeLog{20*time.Minute + 10*time.Second, "INFO", "phone notice delivery backlog recovered"},
	)
}

func TestPhoneNotifierRestartAfterPushBeforeReceipt(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	f.append(1)
	brokenWriter := interceptor.NewClient(f.kube, interceptor.Funcs{
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return errors.New("synthetic receipt write failure")
		},
	})
	f.newWorker(brokenWriter).tick(t.Context())
	if f.push.count() != 1 || f.sent(1) {
		t.Fatal("expected an accepted push with no durable receipt")
	}
	f.newWorker(f.kube).tick(t.Context())
	f.newWorker(f.kube).tick(t.Context())
	if f.push.count() != 2 || !f.sent(1) {
		t.Fatal("restarting must send again until a durable receipt exists")
	}
}

func TestPhoneNotifierReceiptIsScopedToConfigMapUID(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	f.append(1)
	cm, _ := f.load()
	writer := interceptor.NewClient(f.kube, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetUID() == cm.UID {
				return errors.New("synthetic receipt write failure")
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	worker := f.newWorker(writer)
	worker.tick(t.Context())
	if f.push.count() != 1 || f.sent(1) {
		t.Fatal("expected an accepted push with the receipt still in memory")
	}
	if err := f.kube.Delete(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	replacement := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: cm.Namespace, Name: cm.Name, UID: "replacement"},
		Data:       cm.Data,
	}
	if err := f.kube.Create(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	f.push.setStatus(http.StatusServiceUnavailable)
	worker.tick(t.Context())
	if f.sent(1) || f.push.count() != 2 {
		t.Fatal("the old receipt must not mark a notice in a different ConfigMap")
	}
	f.push.setStatus(http.StatusOK)
	f.clk.Step(phoneNoticeRetryMin)
	worker.tick(t.Context())
	if !f.sent(1) || f.push.count() != 3 {
		t.Fatal("the replacement's notice was not delivered")
	}
}

func TestPhoneNotifierPrunesSentOnlyAt40Days(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	cm, entries := f.load()
	now := f.clk.Now()
	sentAt := now.Add(-phoneNoticeRetention)
	entries[phoneNoticeTestID(1)] = phoneNoticeRecord{AddedAt: sentAt, StoredAt: sentAt, SentAt: sentAt}
	entries[phoneNoticeTestID(2)] = phoneNoticeRecord{AddedAt: sentAt, StoredAt: sentAt, SentAt: sentAt.Add(time.Nanosecond)}
	pendingAt := now.Add(-3 * phoneNoticeRetention)
	pending := phoneNoticeRecord{AddedAt: pendingAt, StoredAt: pendingAt}
	entries[phoneNoticeTestID(3)] = pending
	if err := f.worker.store.save(t.Context(), cm, entries); err != nil {
		t.Fatal(err)
	}
	f.push.setStatus(http.StatusServiceUnavailable)
	f.worker.tick(t.Context())
	_, entries = f.load()
	if len(entries) != 2 || entries[phoneNoticeTestID(2)].SentAt.IsZero() || entries[phoneNoticeTestID(3)] != pending {
		t.Fatalf("retention touched a young sent entry or an old unsent entry: %v", entries)
	}
	f.clk.Step(time.Nanosecond)
	f.worker.tick(t.Context())
	_, entries = f.load()
	if len(entries) != 1 || entries[phoneNoticeTestID(3)] != pending || f.push.count() != 1 {
		t.Fatal("only the oldest unsent entry should remain and await retry")
	}
}

func TestPhoneNoticeStoreConflictRechecksRateAndID(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-ID=%v", duplicate), func(t *testing.T) {
			f := newPhoneNoticeFixture(t)
			for id := 1; id <= 4; id++ {
				f.append(id)
			}
			cm, _ := f.load()
			key := client.ObjectKeyFromObject(cm)
			writer := interceptor.NewClient(f.kube, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					f.append(5)
					return c.Update(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, got client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if got != key {
						t.Fatalf("read %s, want %s", got, key)
					}
					return c.Get(ctx, got, obj, opts...)
				},
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					t.Fatal("phone notices must use a named get")
					return nil
				},
			})
			store := PhoneNoticeStore{Namespace: cm.Namespace, Reader: writer, Writer: writer}
			id, want := 6, ErrPhoneNoticeRate
			if duplicate {
				id, want = 5, nil
			}
			now := f.clk.Now()
			if err := store.Enqueue(t.Context(), phoneNoticeTestID(id), now, now); !errors.Is(err, want) {
				t.Fatalf("conflicted write result %v, want %v", err, want)
			}
			_, entries := f.load()
			if len(entries) != 5 || entries[phoneNoticeTestID(5)].StoredAt.IsZero() {
				t.Fatal("resourceVersion retry lost or exceeded the five stored notices")
			}
		})
	}
}

func TestPhoneNoticeStoreNeverEvictsPendingToMakeRoom(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	cm, entries := f.load()
	for i := 0; i < phoneNoticeMaxEntries; i++ {
		at := f.clk.Now().Add(-time.Duration(i+2) * phoneNoticeWindow)
		entries[phoneNoticeTestID(i)] = phoneNoticeRecord{AddedAt: at, StoredAt: at}
	}
	if err := f.worker.store.save(t.Context(), cm, entries); err != nil {
		t.Fatal(err)
	}
	now := f.clk.Now()
	if err := f.worker.store.Enqueue(t.Context(), phoneNoticeTestID(phoneNoticeMaxEntries), now, now); !errors.Is(err, errPhoneNoticeStore) {
		t.Fatalf("full ledger returned %v", err)
	}
	after, _ := f.load()
	if after.ResourceVersion != cm.ResourceVersion {
		t.Fatal("a full ledger was rewritten to make room")
	}
}

func TestPhoneNotifierRefusesMalformedOrMissingLedger(t *testing.T) {
	f := newPhoneNoticeFixture(t)
	for _, raw := range []string{
		`null`, `[]`, `{}{}`,
		fmt.Sprintf(`{%q:{"addedAt":"bad","storedAt":"bad"}}`, phoneNoticeTestID(1)),
		fmt.Sprintf(`{%q:{"addedAt":"2026-12-30T07:00:00Z","storedAt":"2026-12-30T07:00:00Z","sentAt":"2026-12-29T07:00:00Z"}}`, phoneNoticeTestID(1)),
	} {
		cm := &corev1.ConfigMap{}
		key := client.ObjectKey{Namespace: f.opts.Namespace, Name: PhoneNoticeConfigMap}
		if err := f.kube.Get(t.Context(), key, cm); err != nil {
			t.Fatal(err)
		}
		cm.Data[phoneNoticeDataKey] = raw
		if err := f.kube.Update(t.Context(), cm); err != nil {
			t.Fatal(err)
		}
		f.worker.tick(t.Context())
		if want := cm.ResourceVersion; f.kube.Get(t.Context(), key, cm) != nil || cm.ResourceVersion != want {
			t.Fatal("the malformed ledger was rewritten")
		}
	}
	missing := interceptor.NewClient(f.kube, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
		},
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("keeper must not create the ledger")
			return nil
		},
	})
	f.newWorker(missing).tick(t.Context())
	if f.push.count() != 0 {
		t.Fatal("a missing or malformed ledger prompted a push")
	}
}

func TestPhoneNotifierReportsUnavailableLedgerAndRecovery(t *testing.T) {
	for _, state := range []string{"missing", "malformed"} {
		t.Run(state, func(t *testing.T) {
			f := newPhoneNoticeFixture(t)
			logs := f.captureLogs()
			f.append(1)
			unavailable := true
			reader := interceptor.NewClient(f.kube, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if unavailable && state == "missing" {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
					}
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if unavailable {
						obj.(*corev1.ConfigMap).Data[phoneNoticeDataKey] = "malformed private material"
					}
					return nil
				},
			})
			worker := f.newWorker(reader)
			for elapsed := time.Duration(0); elapsed < 11*time.Minute; elapsed += phoneNoticePoll {
				worker.tick(t.Context())
				f.clk.Step(phoneNoticePoll)
			}
			if f.push.count() != 0 {
				t.Fatal("a missing or malformed ledger prompted a push")
			}
			unavailable = false
			worker.tick(t.Context())
			f.clk.Step(10 * time.Minute)
			worker.tick(t.Context())
			if f.push.count() != 1 || !f.sent(1) {
				t.Fatal("the notice was not delivered once after the ledger recovered")
			}
			assertPhoneNoticeLogs(t, logs,
				phoneNoticeLog{0, "ERROR", "phone notice ledger unavailable"},
				phoneNoticeLog{10 * time.Minute, "ERROR", "phone notice ledger unavailable"},
				phoneNoticeLog{11 * time.Minute, "INFO", "phone notice ledger readable again"},
			)
			assertNoMaterial(t, logs.String(), nil, "malformed private material", phoneNoticeTestID(1), phoneRemovalURL)
		})
	}
}

func TestPhoneNoticeConfigMapCapacityIncludesReceipts(t *testing.T) {
	now := time.Date(2026, time.December, 30, 7, 25, 14, 123456789, time.UTC)
	entries := make(phoneNoticeLedger, phoneNoticeMaxEntries)
	for i := range phoneNoticeMaxEntries {
		entries[phoneNoticeTestID(i)] = phoneNoticeRecord{AddedAt: now, StoredAt: now, SentAt: now}
	}
	b, err := json.Marshal(entries)
	if err != nil || len(b)+len(phoneNoticeDataKey) >= 1<<20 {
		t.Fatalf("full ledger with receipts exceeds the ConfigMap limit: %d bytes, %v", len(b), err)
	}
}
