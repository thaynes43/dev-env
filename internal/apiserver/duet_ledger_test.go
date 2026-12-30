package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
)

const emptyModelLedger = `{"schema":"dev-env.duet-models.v1","clock":"1970-01-01T00:00:00Z","spend":{"daily":0,"weekly":0},"calls":[]}`

const emptyDuetLedger = `{"schema":"dev-env.duet-starts.v1","clock":"1970-01-01T00:00:00Z","charges":[],"resumes":[]}`

func installDuetLedger(t *testing.T, f *fixture) {
	t.Helper()
	if err := f.c.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: callerPolicyNamespace, Name: duetLedgerName},
		Data:       map[string]string{duetLedgerKey: emptyDuetLedger},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: callerPolicyNamespace, Name: modelLedgerName},
		Data:       map[string]string{modelLedgerKey: emptyModelLedger},
	}); err != nil {
		t.Fatal(err)
	}
}

func currentDuetLedger(t *testing.T, f *fixture) (*corev1.ConfigMap, duetLedger) {
	t.Helper()
	cm, entry, err := f.srv.readDuetLedger(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cm, entry
}

type duetFixtureShelf struct {
	fakeShelf
	reserve func(context.Context, string) (bool, error)
}

func (s *duetFixtureShelf) ReserveRescueDirectory(ctx context.Context, name string) (bool, error) {
	if s.reserve == nil {
		return true, nil
	}
	return s.reserve(ctx, name)
}

func readyDuetFixture(t *testing.T, p *v1alpha1.CallerPolicy) *fixture {
	t.Helper()
	f := meatballFixture(t, p)
	bindDuetFixture(t, f)
	f.srv.Shelf = &duetFixtureShelf{}
	installDuetLedger(t, f)
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	return f
}

// Use the disposable kube-apiserver for the concurrency proof. The two
// operator handlers share its storage, but each has its own create lock.
func liveDuetFixture(t *testing.T, p *v1alpha1.CallerPolicy) *fixture {
	t.Helper()
	ctx := context.Background()
	f := meatballFixture(t)
	f.srv.Shelf = &duetFixtureShelf{}
	c, err := client.NewWithWatch(envConfig(t), client.Options{Scheme: testScheme})
	if err != nil {
		t.Fatal(err)
	}
	system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: callerPolicyNamespace}}
	if err := c.Create(ctx, system); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	sessions := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "duet-admission-"}}
	if err := c.Create(ctx, sessions); err != nil {
		t.Fatal(err)
	}
	f.c, f.srv.Client, f.srv.Live = c, c, c
	f.srv.Policy.SessionNamespace = sessions.Name
	bindDuetFixture(t, f)
	p.UID = ""
	if err := c.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	installDuetLedger(t, f)
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	for _, obj := range []client.Object{sessions, p,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: callerPolicyNamespace, Name: duetLedgerName}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: callerPolicyNamespace, Name: modelLedgerName}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}},
	} {
		t.Cleanup(func() {
			if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				t.Error(err)
			}
		})
	}
	return f
}

func secondDuetReplica(f *fixture) *fixture {
	other := *f
	other.srv = &Server{
		Client: f.srv.Client, Live: f.srv.Live, Auth: f.srv.Auth, Policy: f.srv.Policy,
		Templates: f.srv.Templates, Now: f.srv.Now, Log: f.srv.Log, Shelf: f.srv.Shelf, ModelGate: f.srv.ModelGate, ConfinedModelReady: f.srv.ConfinedModelReady,
	}
	other.h = other.srv.Handler()
	return &other
}

func retireDuetSession(t *testing.T, f *fixture, name string) {
	t.Helper()
	ctx := context.Background()
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil), http.StatusAccepted)
	sess := f.session(name)
	sess.Finalizers = []string{controller.Finalizer}
	if err := f.c.Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	sess.Status.Phase = v1alpha1.PhaseSuspended
	if err := f.c.Status().Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.do(http.MethodDelete, apiv1.SessionPath(name), tokHuman, nil), http.StatusAccepted)
	sess = f.session(name)
	if sess.DeletionTimestamp.IsZero() {
		t.Fatal("reap did not request deletion")
	}
	// The fixture has no reconciler. Simulate its final write after rescue.
	sess.Finalizers = nil
	if err := f.c.Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(sess), sess); !apierrors.IsNotFound(err) {
		t.Fatalf("session record survived reap: %v", err)
	}
}

func TestDuetDailyLedgerSurvivesReapsAndRestart(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	start := f.now
	for i := 1; i <= 6; i++ {
		req := duetRequest()
		req.IdempotencyKey = fmt.Sprintf("start-%d", i)
		retireDuetSession(t, f, createDuet(t, f, req).Name)
	}
	if got := sessionsIn(t, f); len(got) != 0 {
		t.Fatalf("expected all six session records to be removed, got %d", len(got))
	}
	f = secondDuetReplica(f)
	e := wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), http.StatusTooManyRequests, apiv1.ReasonStartNotCharged)
	if !strings.Contains(e.Message, "6 starts in 24 hours") {
		t.Fatal(e.Message)
	}
	req := duetRequest()
	req.IdempotencyKey = "start-1"
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)

	// A rollback cannot free a charge, and exactly 24 hours is still in
	// the window. Only the next instant allows charges to be pruned.
	setClock := func(now time.Time) {
		f.now = now
		f.srv.Now = func() time.Time { return f.now }
		setDuetAllowance(t, f, "claude", "30", now.Add(-time.Minute).Truncate(time.Second), now.Add(time.Hour).Truncate(time.Second))
	}
	for _, now := range []time.Time{start.Add(-time.Minute), start.Add(24 * time.Hour)} {
		setClock(now)
		wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
	}
	setClock(start.Add(24*time.Hour + time.Nanosecond))
	last := createDuet(t, f, duetRequest())
	_, entry := currentDuetLedger(t, f)
	if len(entry.Charges) != 1 || !entry.Clock.Equal(f.now) || entry.Charges[0].Name != last.Name {
		t.Fatalf("expired charges were not pruned: %+v", entry)
	}
	setClock(start.Add(23*time.Hour + 59*time.Minute))
	next := createDuet(t, f, duetRequest())
	_, afterRollback := currentDuetLedger(t, f)
	if len(afterRollback.Charges) != 2 || !afterRollback.Clock.Equal(entry.Clock) ||
		!afterRollback.Charges[1].At.Equal(entry.Clock) || afterRollback.Charges[1].Name != next.Name {
		t.Fatalf("ledger clock regressed: %+v", afterRollback)
	}
}

func TestDuetLedgerRefusesToStartWithoutWritableState(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		change       func(*fixture, *corev1.ConfigMap)
	}{
		{"missing ConfigMap", "is missing", func(f *fixture, cm *corev1.ConfigMap) {
			if err := f.c.Delete(context.Background(), cm); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"missing entry", "is missing its claude-duet entry", func(f *fixture, cm *corev1.ConfigMap) {
			cm.Data = nil
			updateDuetLedgerFixture(f, cm)
		}},
		{"unreadable", "is unreadable", func(f *fixture, _ *corev1.ConfigMap) {
			f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == duetLedgerName {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, key.Name, errors.New("fixture denied"))
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
		}},
		{"immutable", "is unwritable", func(f *fixture, cm *corev1.ConfigMap) {
			cm.Immutable = ptr.To(true)
			updateDuetLedgerFixture(f, cm)
		}},
		{"malformed", "is malformed", func(f *fixture, cm *corev1.ConfigMap) {
			cm.Data[duetLedgerKey] = strings.Replace(emptyDuetLedger, `"charges":[]`, `"charges":null,"charges":[]`, 1)
			updateDuetLedgerFixture(f, cm)
		}},
		{"storage full", "is full", func(f *fixture, cm *corev1.ConfigMap) {
			cm.Data[duetLedgerKey] = emptyDuetLedger + strings.Repeat(" ", duetLedgerBytes)
			updateDuetLedgerFixture(f, cm)
		}},
		{"unwritable", "could not be written", func(f *fixture, _ *corev1.ConfigMap) {
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if obj.GetName() == duetLedgerName {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("fixture denied"))
					}
					return c.Update(ctx, obj, opts...)
				},
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			cm, _ := currentDuetLedger(t, f)
			tc.change(f, cm)
			e := wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), http.StatusServiceUnavailable, apiv1.ReasonStartNotCharged)
			if !strings.Contains(e.Message, tc.detail) || len(sessionsIn(t, f)) != 0 {
				t.Fatalf("unexpected admission outcome: %+v", e)
			}
			var unchanged corev1.ConfigMap
			err := f.c.Get(context.Background(), client.ObjectKeyFromObject(cm), &unchanged)
			if tc.name == "missing ConfigMap" {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("operator recreated the missing ledger: %v", err)
				}
			} else if err != nil || cm.ResourceVersion != unchanged.ResourceVersion {
				t.Fatalf("operator changed the ledger on refusal: %v", err)
			}
		})
	}
}

func updateDuetLedgerFixture(f *fixture, cm *corev1.ConfigMap) {
	f.t.Helper()
	if err := f.c.Update(context.Background(), cm); err != nil {
		f.t.Fatal(err)
	}
}

func TestDuetKeyReplaysOnlyUnfinishedSessions(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove=%t", remove), func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			req := duetRequest()
			req.IdempotencyKey = "coordinator-1"
			names := map[string]bool{}
			for i := 1; i <= 6; i++ {
				name := createDuet(t, f, req).Name
				if names[name] {
					t.Fatalf("start %d reused session %s", i, name)
				}
				names[name] = true
				replay := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
				wantStatus(t, replay, http.StatusOK)
				if got := decode[apiv1.Session](t, replay).Name; got != name {
					t.Fatalf("replay got %s, want %s", got, name)
				}
				_, ledger := currentDuetLedger(t, f)
				if len(ledger.Charges) != i || ledger.Charges[i-1].Name != name {
					t.Fatalf("start %d and its replay did not add exactly one charge: %+v", i, ledger)
				}
				if remove {
					retireDuetSession(t, f, name)
				} else {
					wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil), http.StatusAccepted)
				}
			}
			e := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
			if !strings.Contains(e.Message, "6 starts in 24 hours") {
				t.Fatal(e.Message)
			}
		})
	}
}

func TestDuetIdempotencyAndFailedCreates(t *testing.T) {
	for _, mode := range []string{"definite refusal", "unknown committed", "unknown absent"} {
		t.Run(mode, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			ctx := context.Background()
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					switch mode {
					case "definite refusal":
						return apierrors.NewBadRequest("fixture create rejected")
					case "unknown committed":
						if err := c.Create(ctx, obj, opts...); err != nil {
							return err
						}
					}
					return context.DeadlineExceeded
				},
			})
			req := duetRequest()
			req.IdempotencyKey = "fixed-start"
			first := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
			if first.Code < 400 {
				t.Fatalf("injected failure returned %d %s", first.Code, first.Body.String())
			}
			_, charged := currentDuetLedger(t, f)
			if len(charged.Charges) != 1 {
				t.Fatal("failed or unknown create did not retain a charge")
			}
			f.srv.Client = f.c
			other := secondDuetReplica(f)
			want, charges := http.StatusCreated, 2
			if mode == "unknown committed" {
				want, charges = http.StatusOK, 1
				if err := f.c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}}); err != nil {
					t.Fatal(err)
				}
			}
			retry := other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
			wantStatus(t, retry, want)
			made := decode[apiv1.Session](t, retry)
			replayed := other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
			wantStatus(t, replayed, http.StatusOK)
			if replay := decode[apiv1.Session](t, replayed); made.Name != replay.Name || len(sessionsIn(t, f)) != 1 {
				t.Fatal("idempotent retry did not return the original session")
			}
			changed := req
			changed.Prompt = "different request"
			wantError(t, other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, changed), http.StatusConflict, apiv1.CodeConflict)
			_, after := currentDuetLedger(t, f)
			if len(after.Charges) != charges || after.Charges[0].ID != charged.Charges[0].ID || !after.Charges[0].At.Equal(charged.Charges[0].At) ||
				after.Charges[charges-1].State != duetCreated || after.Charges[charges-1].Name != made.Name {
				t.Fatalf("unexpected charges after repeat: %+v", after)
			}
		})
	}
}

func TestDuetUnconfirmedSlotExpiry(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%t", resume), func(t *testing.T) {
			p := duetPolicy()
			p.Spec.MaxConcurrent = 1
			f := readyDuetFixture(t, p)
			req := duetRequest()
			req.IdempotencyKey = "coordinator-1"
			var name string
			if resume {
				name = createDuet(t, f, req).Name
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil), http.StatusAccepted)
			}
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return context.DeadlineExceeded
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return context.DeadlineExceeded
				},
			})
			if resume {
				res := f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil)
				if res.Code < 500 {
					t.Fatalf("unconfirmed resume returned %d %s", res.Code, res.Body)
				}
			} else {
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), http.StatusServiceUnavailable)
			}
			f.srv.Client = f.c
			start := f.now
			f.now = start.Add(duetSlotTimeout - time.Nanosecond)
			wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
			f.now = start.Add(duetSlotTimeout)
			createDuet(t, f, req)
			_, ledger := currentDuetLedger(t, f)
			if len(ledger.Charges) != 2 || !ledger.Charges[0].At.Equal(start) || ledger.Charges[0].holdsSlot() || len(ledger.Resumes) != 0 {
				t.Fatalf("expiry must free the slot and keep the start charge: %+v", ledger)
			}
		})
	}
}

func TestDuetReplicasCompeteForLastPlace(t *testing.T) {
	for _, limit := range []string{"daily", "concurrent", "same key", "resume"} {
		t.Run(limit, func(t *testing.T) {
			p := duetPolicy()
			if limit == "concurrent" || limit == "resume" {
				p.Spec.MaxConcurrent = 1
			}
			var f *fixture
			if limit == "concurrent" {
				f = liveDuetFixture(t, p)
			} else {
				f = readyDuetFixture(t, p)
			}
			if limit == "daily" {
				for range 5 {
					retireDuetSession(t, f, createDuet(t, f, duetRequest()).Name)
				}
			}
			var suspended string
			if limit == "resume" {
				suspended = createDuet(t, f, duetRequest()).Name
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(suspended), tokDuet, nil), http.StatusAccepted)
				session := f.session(suspended)
				session.Status.Phase = v1alpha1.PhaseSuspended
				if err := f.c.Status().Update(context.Background(), session); err != nil {
					t.Fatal(err)
				}
			}
			other := secondDuetReplica(f)
			bothRead := make(chan struct{})
			release := make(chan struct{})
			var attempts, conflicts, sessionWrites atomic.Int32
			holdFirstSessionWrite := func() {
				if sessionWrites.Add(1) == 1 {
					<-release
				}
			}
			writes := interceptor.NewClient(f.c, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					holdFirstSessionWrite()
					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					holdFirstSessionWrite()
					return c.Patch(ctx, obj, patch, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if obj.GetName() != duetLedgerName {
						return c.Update(ctx, obj, opts...)
					}
					switch attempts.Add(1) {
					case 1:
						select {
						case <-bothRead:
						case <-time.After(5 * time.Second):
							return errors.New("second replica did not reach the ledger write")
						}
					case 2:
						close(bothRead)
					}
					err := c.Update(ctx, obj, opts...)
					if apierrors.IsConflict(err) {
						conflicts.Add(1)
					}
					return err
				},
			})
			f.srv.Client, other.srv.Client = writes, writes
			req := duetRequest()
			if limit == "same key" {
				req.IdempotencyKey = "coordinator-start"
			}
			result := make(chan *httptest.ResponseRecorder, 2)
			go func() { result <- f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req) }()
			go func() {
				if limit == "resume" {
					result <- other.do(http.MethodPost, apiv1.SessionResumePath(suspended), tokHuman, nil)
				} else {
					result <- other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
				}
			}()
			// The losing request must finish before the winner can change
			// any Session. The ledger is the only evidence for that slot.
			var refused *httptest.ResponseRecorder
			select {
			case refused = <-result:
			case <-time.After(10 * time.Second):
			}
			close(release)
			if refused == nil {
				<-result
				<-result
				t.Fatal("neither request completed while the first Session write was pending")
			}
			accepted := <-result
			if (accepted.Code != http.StatusCreated && accepted.Code != http.StatusAccepted) ||
				conflicts.Load() == 0 || sessionWrites.Load() != 1 {
				t.Fatalf("want one contested reservation and one Session write: %d %s / %d %s", accepted.Code, accepted.Body, refused.Code, refused.Body)
			}
			if limit == "same key" {
				wantError(t, refused, http.StatusServiceUnavailable, apiv1.CodeUnavailable)
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), http.StatusOK)
			} else {
				wantError(t, refused, http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
			}
			_, state := currentDuetLedger(t, f)
			wantCharges := 1
			switch {
			case limit == "daily":
				wantCharges = 6
			case limit == "resume" && accepted.Code == http.StatusCreated:
				wantCharges = 2
			}
			if len(state.Charges) != wantCharges {
				t.Fatalf("requests used %d charges, want %d", len(state.Charges), wantCharges)
			}
		})
	}
}

func TestDuetGateRefusalsDoNotWriteTheLedger(t *testing.T) {
	for _, gate := range []string{"policy", "window", "model budget", "concurrency"} {
		t.Run(gate, func(t *testing.T) {
			p := duetPolicy()
			p.Spec.MaxConcurrent = 1
			f := readyDuetFixture(t, p)
			req := duetRequest()
			status := http.StatusTooManyRequests
			switch gate {
			case "policy":
				req.Model = "claude-fable-5-2"
				status = http.StatusUnprocessableEntity
			case "window":
				f.now = time.Date(2026, 10, 6, 6, 0, 0, 0, time.UTC)
			case "model budget":
				spendDuetBudget(t, f, f.srv.ModelGate.Daily, f.srv.ModelGate.Daily)
			case "concurrency":
				createDuet(t, f, duetRequest())
			}
			before, _ := currentDuetLedger(t, f)
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), status)
			after, _ := currentDuetLedger(t, f)
			if after.ResourceVersion != before.ResourceVersion {
				t.Fatal("refused start wrote the ledger")
			}
		})
	}
}

func TestDuetCASLossRechecksLiveModelBudget(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	_, startBefore := currentDuetLedger(t, f)
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == duetLedgerName {
				spendDuetBudget(t, f, 0, f.srv.ModelGate.Weekly)
				return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("fixture conflict"))
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	e := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
	_, startAfter := currentDuetLedger(t, f)
	if !strings.Contains(e.Message, "weekly model budget") || len(startBefore.Charges) != len(startAfter.Charges) {
		t.Fatal("a stale model budget survived the retry")
	}
}

func bindDuetSessionPod(t *testing.T, f *fixture, name string) string {
	t.Helper()
	sess := f.session(name)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sessionNS, Name: name, UID: uuid.NewUUID(),
			Labels:          map[string]string{v1alpha1.LabelProfile: "duet"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sess, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		},
		Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName},
	}
	if err := f.c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	token := "test-session-" + name
	id := saIdentity(sessionNS + "/" + controller.ServiceAccountName)
	id.PodName, id.PodUID = pod.Name, string(pod.UID)
	f.auth[token] = id
	return token
}
