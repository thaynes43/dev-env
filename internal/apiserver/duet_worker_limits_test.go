package apiserver

import (
	"context"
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
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
)

func storedDuetSession(t *testing.T, f *fixture, name string) *v1alpha1.AgentSession {
	t.Helper()
	var sess v1alpha1.AgentSession
	if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: f.srv.Policy.SessionNamespace, Name: name}, &sess); err != nil {
		t.Fatal(err)
	}
	return &sess
}

func bindLiveDuetTestPod(t *testing.T, f *fixture, name string, edits ...func(*corev1.Pod)) (*corev1.Pod, string) {
	t.Helper()
	sess := storedDuetSession(t, f, name)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sess.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sess, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
		Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName,
			Containers: []corev1.Container{{Name: controller.ContainerName, Image: "fixture:1"}}},
	}
	for _, edit := range edits {
		edit(pod)
	}
	if err := f.c.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	token := "fixture-session-" + name
	id := saIdentity(pod.Namespace + "/" + controller.ServiceAccountName)
	id.PodName, id.PodUID = pod.Name, string(pod.UID)
	f.auth[token] = id
	return pod, token
}

func liveDuetWorkerFixture(t *testing.T, p *v1alpha1.CallerPolicy) *fixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	p.Spec.StartWindow.From = now.Add(-time.Hour).In(duetLocation).Format("15:04")
	p.Spec.StartWindow.To = now.Add(time.Hour).In(duetLocation).Format("15:04")
	f := liveDuetFixture(t, p)
	f.now = now
	setDuetAllowance(t, f, "claude", "30", now.Add(-time.Hour), now.Add(time.Hour))
	bindCatalogFixture(t, f)
	t.Cleanup(func() {
		key := f.srv.Projects.Key
		if err := f.c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}); err != nil {
			t.Error(err)
		}
	})
	return f
}

func workerReplica(f *fixture) *fixture {
	other := secondDuetReplica(f)
	other.srv.Projects, other.srv.PrivateProjectTasks, other.srv.ManagedCodexTasks = f.srv.Projects, f.srv.PrivateProjectTasks, f.srv.ManagedCodexTasks
	return other
}

func TestDuetWorkerDailyLimitAcrossCoordinatorsAndReplicas(t *testing.T) {
	f := liveDuetWorkerFixture(t, duetPolicy())
	roots := []apiv1.Session{createDuet(t, f, duetRequest()), createDuet(t, f, duetRequest())}
	podA, tokenA := bindLiveDuetTestPod(t, f, roots[0].Name)
	_, tokenB := bindLiveDuetTestPod(t, f, roots[1].Name)
	other := workerReplica(f)
	replicas := []*fixture{f, other}
	tokens := []string{tokenA, tokenB}

	for i := range 11 {
		replica, token := replicas[i%2], tokens[i%2]
		child := createConfinedWorker(t, replica, token)
		wantStatus(t, replica.do(http.MethodPost, apiv1.SessionSuspendPath(child.Name), token, nil), http.StatusAccepted)
	}

	both := make(chan struct{})
	var updates, conflicts atomic.Int32
	writer := interceptor.NewClient(f.c, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == duetLedgerName {
				switch updates.Add(1) {
				case 1:
					select {
					case <-both:
					case <-time.After(5 * time.Second):
						return context.DeadlineExceeded
					}
				case 2:
					close(both)
				}
			}
			err := c.Update(ctx, obj, opts...)
			if apierrors.IsConflict(err) {
				conflicts.Add(1)
			}
			return err
		},
	})
	f.srv.Client, other.srv.Client = writer, writer
	replies := make(chan *httptest.ResponseRecorder, 2)
	for i, replica := range replicas {
		go func() {
			replies <- replica.do(http.MethodPost, apiv1.SessionsPath, tokens[i], duetWorkerRequest())
		}()
	}
	created, refused := 0, 0
	for range replicas {
		r := <-replies
		switch r.Code {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			refused++
			e := decode[apiv1.ErrorResponse](t, r).Error
			if e.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(e.Message, "12 worker starts in 24 hours") {
				t.Fatalf("wrong limit or reason: %+v", e)
			}
		default:
			t.Fatalf("last worker start: %d %s", r.Code, r.Body.String())
		}
	}
	if created != 1 || refused != 1 || conflicts.Load() != 1 {
		t.Fatalf("last worker start: %d created, %d refused, %d CAS conflicts", created, refused, conflicts.Load())
	}

	wantStatus(t, other.do(http.MethodPost, apiv1.SessionSuspendPath(roots[0].Name), tokDuet, nil), http.StatusAccepted)
	if err := f.c.Delete(t.Context(), podA, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	createDuet(t, other, duetRequest())
	_, ledger := currentDuetLedger(t, other)
	if len(ledger.Charges) != 3 || len(ledger.WorkerCharges) != 12 || len(ledger.Workers) != 0 {
		t.Fatalf("worker and coordinator charges crossed: %+v", ledger)
	}
}

func TestDuetWorkerChargesSurviveRefusalAndSuspendAndExpireIn24Hours(t *testing.T) {
	p := duetPolicy()
	p.Spec.MaxStartsPerDay = ptr.To(int32(1))
	p.Spec.MaxWorkerStartsPerDay = ptr.To(int32(2))
	f := readyDuetFixture(t, p)
	bindCatalogFixture(t, f)
	root := createDuet(t, f, duetRequest())
	token := bindDuetSessionPod(t, f, root.Name)
	other := workerReplica(f)
	initial := f.now
	wantError(t, other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), 429, apiv1.CodeLimitExceeded)

	other.srv.Shelf = &duetFixtureShelf{reserve: func(context.Context, string) (bool, error) {
		return false, fmt.Errorf("fixture shelf unavailable")
	}}
	r := other.do(http.MethodPost, apiv1.SessionsPath, token, duetWorkerRequest())
	if got := wantError(t, r, 503, apiv1.CodeUnavailable).Reason; got != apiv1.ReasonStartCharged {
		t.Fatalf("failed worker start reason: %s", got)
	}

	request := duetWorkerRequest()
	request.IdempotencyKey = "fixture-worker-start"
	r = f.do(http.MethodPost, apiv1.SessionsPath, token, request)
	wantStatus(t, r, 201)
	child := decode[apiv1.Session](t, r)
	wantStatus(t, other.do(http.MethodPost, apiv1.SessionsPath, token, request), 200)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(child.Name), token, nil), 202)
	wantStatus(t, other.do(http.MethodPost, apiv1.SessionResumePath(child.Name), token, nil), 202)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(child.Name), token, nil), 202)
	e := wantError(t, other.do(http.MethodPost, apiv1.SessionsPath, token, request), 429, apiv1.CodeLimitExceeded)
	if !strings.Contains(e.Message, "2 worker starts in 24 hours") {
		t.Fatal(e.Message)
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.WorkerCharges) != 2 || len(ledger.Workers) != 0 {
		t.Fatalf("replay, resume or a refusal changed the charge count: %+v", ledger)
	}

	// Let another coordinator start so we can check the old workers' rolling
	// window at its exact boundary without putting time back on their root.
	p = duetPolicy()
	p.Spec.MaxWorkerStartsPerDay = ptr.To(int32(2))
	var livePolicy v1alpha1.CallerPolicy
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(p), &livePolicy); err != nil {
		t.Fatal(err)
	}
	livePolicy.Spec = p.Spec
	f.mustUpdate(&livePolicy)
	f.now = initial.Add(24*time.Hour - time.Minute)
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 202)
	nextRoot := createDuet(t, f, duetRequest())
	nextToken := bindDuetSessionPod(t, f, nextRoot.Name)
	f.now = initial.Add(24 * time.Hour)
	e = wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, nextToken, request), 429, apiv1.CodeLimitExceeded)
	if !strings.Contains(e.Message, "2 worker starts in 24 hours") {
		t.Fatal(e.Message)
	}
	f.now = f.now.Add(time.Nanosecond)
	createConfinedWorker(t, f, nextToken)
	_, ledger = currentDuetLedger(t, f)
	if len(ledger.WorkerCharges) != 1 {
		t.Fatalf("expired worker starts were not pruned: %+v", ledger)
	}
}

func TestDuetWorkerUsesOwnProviderAndIgnoresStartHours(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	bindCatalogFixture(t, f)
	f.now = time.Date(2026, 10, 6, 2, 30, 0, 0, time.UTC) // 22:30 Eastern.
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	rootReq := duetRequest()
	rootReq.Repo, rootReq.Project = "alias", "sample"
	root := createDuet(t, f, rootReq)
	token := bindDuetSessionPod(t, f, root.Name)
	worker := duetWorkerRequest()
	worker.Agent, worker.Model = "codex", "gpt-6.2-sol"

	for _, allowance := range []struct {
		used string
		age  time.Duration
		code int
	}{
		{"", 0, 503},
		{"30", 25 * time.Hour, 503},
		{"70", time.Hour, 429},
	} {
		if allowance.used != "" {
			setDuetAllowance(t, f, "codex", allowance.used, f.now.Add(-allowance.age), f.now.Add(time.Hour))
		}
		res := f.do(http.MethodPost, apiv1.SessionsPath, token, worker)
		wantStatus(t, res, allowance.code)
		if e := decode[apiv1.ErrorResponse](t, res).Error; e.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(e.Message, "codex") {
			t.Fatalf("worker allowance refusal: %+v", e)
		}
	}
	f.now = f.now.Add(time.Hour)
	setDuetAllowance(t, f, "codex", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	setDuetAllowance(t, f, "claude", "95", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, token, worker), 201)
	e := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), 429, apiv1.CodeLimitExceeded)
	if !strings.Contains(e.Message, "outside the start window") {
		t.Fatal(e.Message)
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.WorkerCharges) != 1 {
		t.Fatalf("allowance refusal took a charge: %+v", ledger)
	}
}

func TestConfinedForgedAllowanceCannotOpenSpentModelBudget(t *testing.T) {
	f, root, token := confinedFixture(t)
	enableSessionAllowances(f)
	f.runPod(root.Name)
	at := f.now.Add(-time.Hour)
	setDuetAllowance(t, f, "claude", "75", at, f.now.Add(time.Hour))
	spendDuetBudget(t, f, f.srv.ModelGate.Daily, f.srv.ModelGate.Daily)
	spendBefore, _ := currentDuetLedger(t, f)
	var before corev1.ConfigMap
	key := client.ObjectKey{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}
	if err := f.c.Get(t.Context(), key, &before); err != nil {
		t.Fatal(err)
	}
	beatWith(t, f, root.Name, token, claudeReading(f.now, "0", f.now.Add(time.Hour)))
	for _, caller := range []struct {
		token   string
		request apiv1.CreateSessionRequest
	}{{tokDuet, duetRequest()}, {token, duetWorkerRequest()}} {
		e := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, caller.token, caller.request), 429, apiv1.CodeLimitExceeded)
		if e.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(e.Message, "daily model budget") {
			t.Fatalf("forged report affected admission: %+v", e)
		}
	}
	spendAfter, _ := currentDuetLedger(t, f)
	if spendBefore.ResourceVersion != spendAfter.ResourceVersion {
		t.Fatal("a heartbeat or a refused start changed the model budget")
	}
	var after corev1.ConfigMap
	if err := f.c.Get(t.Context(), key, &after); err != nil || before.ResourceVersion != after.ResourceVersion {
		t.Fatalf("forged heartbeat wrote the allowance: %v", err)
	}
}

func TestDuetWorkerResumeChecksItsProviderWithoutChargingAgain(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	bindCatalogFixture(t, f)
	f.now = time.Date(2026, 10, 6, 2, 30, 0, 0, time.UTC) // 22:30 Eastern.
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	setDuetAllowance(t, f, "codex", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	rootReq := duetRequest()
	rootReq.Repo, rootReq.Project = "alias", "sample"
	root := createDuet(t, f, rootReq)
	token := bindDuetSessionPod(t, f, root.Name)
	worker := duetWorkerRequest()
	worker.Agent, worker.Model = "codex", "gpt-6.2-sol"
	start := f.do(http.MethodPost, apiv1.SessionsPath, token, worker)
	wantStatus(t, start, 201)
	name := decode[apiv1.Session](t, start).Name
	deadline := f.session(name).ConfinedDeadline()
	other := workerReplica(f)

	f.now = f.now.Add(time.Hour) // The coordinator start window has closed.
	setDuetAllowance(t, f, "claude", "100", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	for _, tc := range []struct {
		name, used string
		age        time.Duration
		status     int
	}{
		{"missing", "", 0, 503},
		{"stale", "30", 25 * time.Hour, 503},
		{"at cutoff", "70", time.Hour, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), token, nil), 202)
			if tc.used == "" {
				var cm corev1.ConfigMap
				if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}, &cm); err != nil {
					t.Fatal(err)
				}
				delete(cm.Data, sessionAllowanceKey("codex"))
				f.mustUpdate(&cm)
			} else {
				setDuetAllowance(t, f, "codex", tc.used, f.now.Add(-tc.age), f.now.Add(time.Hour))
			}
			reply := other.do(http.MethodPost, apiv1.SessionResumePath(name), token, nil)
			wantStatus(t, reply, tc.status)
			if e := decode[apiv1.ErrorResponse](t, reply).Error; !strings.Contains(e.Message, "codex") {
				t.Fatalf("worker resume used a different provider: %+v", e)
			}
			if got := f.session(name).Spec.OperatingMode; got != v1alpha1.OperatingModeSuspended {
				t.Fatalf("refused resume moved worker to %s", got)
			}
			setDuetAllowance(t, f, "codex", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionResumePath(name), token, nil), 202)
			if got := f.session(name).ConfinedDeadline(); !got.Equal(deadline) {
				t.Fatalf("resuming moved the worker deadline from %s to %s", deadline, got)
			}
			_, ledger := currentDuetLedger(t, f)
			if len(ledger.Charges) != 1 || len(ledger.WorkerCharges) != 1 || len(ledger.Workers) != 0 {
				t.Fatalf("resume changed the daily counts or left a hold: %+v", ledger)
			}
			f.now = f.now.Add(5 * time.Minute)
		})
	}
}
