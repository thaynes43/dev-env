package asks

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/testenv"
)

func TestEnvtestRequesterClosure(t *testing.T) {
	env, err := testenv.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Log(err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, coord.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(env.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: Namespace}}); err != nil {
		t.Fatal(err)
	}
	f := &requesterClosureFixture{ctx: ctx, client: c, now: time.Date(2026, 12, 30, 19, 0, 0, 0, time.UTC)}
	t.Run("exact task results and incomplete lifecycle", f.results)
	t.Run("deleted and replaced requesters", f.absence)
	t.Run("indeterminate reads reset absence", f.indeterminate)
	t.Run("result appears after Ask scan", f.resultDuringSweep)
	t.Run("answer races in both orders", f.answerRaces)
}

type requesterClosureFixture struct {
	ctx    context.Context
	client client.Client
	now    time.Time
}

func (f *requesterClosureFixture) store() KubeStore {
	return KubeStore{Client: f.client, Live: f.client, Namespace: Namespace}
}

func (f *requesterClosureFixture) session(t *testing.T, name string, mode v1alpha1.SessionMode, phase v1alpha1.SessionPhase, result v1alpha1.TaskResultState) *v1alpha1.AgentSession {
	t.Helper()
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: Namespace},
		Spec: v1alpha1.AgentSessionSpec{
			Repo: "dev-env", Agent: "claude", Model: "claude-opus-5-5", Mode: mode,
		},
	}
	if mode == v1alpha1.ModeTask {
		s.Spec.Prompt = "Synthetic task"
	}
	if err := f.client.Create(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	if result != "" {
		s.Status.TaskResult = &v1alpha1.TaskResultStatus{State: result}
	}
	s.Status.Phase = phase
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *requesterClosureFixture) ask(t *testing.T, s *v1alpha1.AgentSession, kind apiv1.AskType) *coord.Ask {
	t.Helper()
	req := Requester{Namespace: Namespace, Name: s.Name, UID: string(s.UID)}
	in := infoCreate("request-closure-" + string(kind))
	in.Type = kind
	in.ExpiresIn = "30m"
	if kind == apiv1.AskTypeApproval {
		in.Scope = &apiv1.AskScope{Action: "Run fixture", Target: "Disposable test", ExpiresAt: f.now.Add(time.Hour)}
	}
	a, _, err := f.store().Create(f.ctx, req, in, f.now)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := f.store().load(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.client.Delete(f.ctx, obj); err != nil {
			t.Error(err)
		}
	})
	return obj
}

func (f *requesterClosureFixture) unchanged(t *testing.T, before *coord.Ask) {
	t.Helper()
	after, err := f.store().load(f.ctx, before.Name)
	if err != nil || after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("Ask changed: %v, %v", after, err)
	}
}

func (f *requesterClosureFixture) closed(t *testing.T, before *coord.Ask, when time.Time) {
	t.Helper()
	after, err := f.store().load(f.ctx, before.Name)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Spec, after.Spec) || after.UID != before.UID ||
		after.Labels[StateLabel] != string(apiv1.AskStateWithdrawn) ||
		after.Status.State != string(apiv1.AskStateWithdrawn) || after.Status.Answer != nil ||
		after.Status.Closure == nil || after.Status.Closure.Reason != apiv1.AskClosureRequesterEnded ||
		!after.Status.Closure.At.Equal(&metav1.Time{Time: when}) {
		t.Fatalf("closure lost history or fields: %#v", after.Status)
	}
	wire, err := f.store().Get(f.ctx, before.Name)
	if err != nil || wire.ApprovalValid(when) {
		t.Fatalf("closed Ask cannot be read or still authorizes approval: %v", err)
	}
}

func (f *requesterClosureFixture) results(t *testing.T) {
	tests := []struct {
		name   string
		mode   v1alpha1.SessionMode
		phase  v1alpha1.SessionPhase
		result v1alpha1.TaskResultState
		kind   apiv1.AskType
		closed bool
	}{
		{"succeeded", v1alpha1.ModeTask, v1alpha1.PhaseSuspended, v1alpha1.TaskResultSucceeded, apiv1.AskTypeInfo, true},
		{"failed", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultFailed, apiv1.AskTypeInfo, true},
		{"timed-out", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultTimedOut, apiv1.AskTypeInfo, true},
		{"unknown", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultUnknown, apiv1.AskTypeApproval, true},
		{"suspended-interactive", v1alpha1.ModeRemote, v1alpha1.PhaseSuspended, "", apiv1.AskTypeInfo, false},
		{"local-with-result", v1alpha1.ModeLocal, v1alpha1.PhaseFailed, v1alpha1.TaskResultFailed, apiv1.AskTypeInfo, false},
		{"suspended-task", v1alpha1.ModeTask, v1alpha1.PhaseSuspended, "", apiv1.AskTypeInfo, false},
		{"running-without-pod", v1alpha1.ModeTask, v1alpha1.PhaseRunning, "", apiv1.AskTypeInfo, false},
		{"failed-to-start", v1alpha1.ModeTask, v1alpha1.PhaseFailed, "", apiv1.AskTypeInfo, false},
		{"pending", v1alpha1.ModeTask, v1alpha1.PhasePending, "", apiv1.AskTypeInfo, false},
	}
	var logs []string
	store := f.store()
	store.Log = funcr.New(func(_, log string) { logs = append(logs, log) }, funcr.Options{})
	sw := Sweeper{Enabled: true, Store: store, Clock: clocktesting.NewFakeClock(f.now)}
	counter := Closed.WithLabelValues(apiv1.AskClosureRequesterEnded)
	var before, after dto.Metric
	if err := counter.Write(&before); err != nil {
		t.Fatal(err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session := f.session(t, tc.name, tc.mode, tc.phase, tc.result)
			ask := f.ask(t, session, tc.kind)
			sw.Sweep(f.ctx)
			if tc.closed {
				f.closed(t, ask, f.now)
			} else {
				f.unchanged(t, ask)
			}
		})
	}
	if err := counter.Write(&after); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 4 || after.GetCounter().GetValue()-before.GetCounter().GetValue() != 4 {
		t.Fatalf("closure telemetry: %v, %v", logs, after.GetCounter())
	}
	for _, log := range logs {
		if !strings.Contains(log, `"id"="ask-`) || !strings.Contains(log, `"reason"="requester-ended"`) {
			t.Fatalf("unexpected closure log %s", log)
		}
	}
	session := f.session(t, "grant-owner", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultFailed)
	grant := grantRecord(Requester{Namespace: Namespace, Name: session.Name, UID: string(session.UID)},
		"ask-9876543210abcdef", "request-grant", f.now)
	grant.Labels[StateLabel] = "expired" // even an incorrect label must be left alone
	if err := f.client.Create(f.ctx, grant); err != nil {
		t.Fatal(err)
	}
	sw.Sweep(f.ctx)
	f.unchanged(t, grant)
}

func (f *requesterClosureFixture) absence(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		name := "deleted"
		if replaced {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			s := f.session(t, name, v1alpha1.ModeTask, v1alpha1.PhaseRunning, "")
			ask := f.ask(t, s, apiv1.AskTypeInfo)
			if err := f.client.Delete(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			if replaced {
				replacement := f.session(t, name, v1alpha1.ModeRemote, v1alpha1.PhaseRunning, "")
				if replacement.UID == s.UID {
					t.Fatal("replacement must have a distinct UID")
				}
			}
			clock := clocktesting.NewFakeClock(f.now)
			sw := Sweeper{Enabled: true, Store: f.store(), Clock: clock}
			sw.Sweep(f.ctx)
			clock.Step(59 * time.Second)
			sw.Sweep(f.ctx)
			f.unchanged(t, ask)
			clock.Step(time.Second)
			sw.Sweep(f.ctx)
			f.closed(t, ask, clock.Now())

			afterRestart := f.ask(t, s, apiv1.AskTypeApproval)
			sw.Sweep(f.ctx)
			clock.Step(time.Minute)
			restart := Sweeper{Enabled: true, Store: f.store(), Clock: clock}
			restart.Sweep(f.ctx)
			f.unchanged(t, afterRestart)
			clock.Step(time.Minute)
			restart.Sweep(f.ctx)
			f.closed(t, afterRestart, clock.Now())
		})
	}
}

type closureReader struct {
	client.Reader
	listError error
	get       func(client.Object) error
	afterGet  func(client.Object)
}

func (r *closureReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if r.listError != nil {
		return r.listError
	}
	return r.Reader.List(ctx, list, opts...)
}

func (r *closureReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if r.get != nil {
		if err := r.get(obj); err != nil {
			return err
		}
	}
	err := r.Reader.Get(ctx, key, obj, opts...)
	if err == nil && r.afterGet != nil {
		r.afterGet(obj)
	}
	return err
}

func (f *requesterClosureFixture) indeterminate(t *testing.T) {
	s := f.session(t, "indeterminate", v1alpha1.ModeTask, v1alpha1.PhaseRunning, "")
	ask := f.ask(t, s, apiv1.AskTypeInfo)
	if err := f.client.Delete(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	reader := &closureReader{Reader: f.client}
	clock := clocktesting.NewFakeClock(f.now)
	sw := Sweeper{Enabled: true, Store: f.store(), Clock: clock}
	sw.Store.Live = reader
	sw.Sweep(f.ctx)
	clock.Step(time.Minute)
	reader.listError = errors.New("list unavailable")
	sw.Sweep(f.ctx)
	reader.listError = nil
	sw.Sweep(f.ctx)
	f.unchanged(t, ask)
	for _, readErr := range []error{
		context.DeadlineExceeded,
		&meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: v1alpha1.GroupVersion.Group, Kind: "AgentSession"}},
		&apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonNotFound, Code: 404}},
	} {
		reader.get = func(obj client.Object) error {
			if _, ok := obj.(*v1alpha1.AgentSession); ok {
				return readErr
			}
			return nil
		}
		clock.Step(time.Minute)
		sw.Sweep(f.ctx)
		sw.Sweep(f.ctx)
		reader.get = nil
		sw.Sweep(f.ctx)
		f.unchanged(t, ask)
	}
	clock.Step(time.Minute)
	sw.Sweep(f.ctx)
	f.closed(t, ask, clock.Now())

	partial := f.session(t, "partial-session", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultSucceeded)
	untouched := f.ask(t, partial, apiv1.AskTypeInfo)
	bare := untouched.DeepCopy()
	bare.Spec.Context.SessionUID = ""
	if canCloseForRequester(bare, f.now) {
		t.Fatal("Ask without a requester UID is eligible")
	}
	for _, strip := range []func(*v1alpha1.AgentSession){
		func(s *v1alpha1.AgentSession) { s.UID = "" },
		func(s *v1alpha1.AgentSession) { s.ResourceVersion = "" },
		func(s *v1alpha1.AgentSession) { s.Status.TaskResult.State = "" },
	} {
		reader.afterGet = func(obj client.Object) {
			if s, ok := obj.(*v1alpha1.AgentSession); ok && s.Name == partial.Name {
				strip(s)
			}
		}
		sw.Sweep(f.ctx)
		clock.Step(time.Minute)
		sw.Sweep(f.ctx)
		f.unchanged(t, untouched)
	}
}

func (f *requesterClosureFixture) resultDuringSweep(t *testing.T) {
	s := f.session(t, "result-during-sweep", v1alpha1.ModeTask, v1alpha1.PhaseRunning, "")
	ask := f.ask(t, s, apiv1.AskTypeInfo)
	store := f.store()
	var reads []string
	store.Live = &closureReader{Reader: f.client, get: func(obj client.Object) error {
		switch obj.(type) {
		case *v1alpha1.AgentSession:
			reads = append(reads, "session")
			s.Status.TaskResult = &v1alpha1.TaskResultStatus{State: v1alpha1.TaskResultSucceeded}
			return f.client.Status().Update(f.ctx, s)
		case *coord.Ask:
			reads = append(reads, "ask")
		}
		return nil
	}}
	sw := Sweeper{Enabled: true, Store: store, Clock: clocktesting.NewFakeClock(f.now)}
	sw.Sweep(f.ctx)
	f.closed(t, ask, f.now)
	if !reflect.DeepEqual(reads, []string{"session", "ask"}) {
		t.Fatalf("live reads after Ask list: %v", reads)
	}
}

func (f *requesterClosureFixture) answerRaces(t *testing.T) {
	s := f.session(t, "answer-races", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultFailed)
	yes := true
	answer := apiv1.AskAnswerRequest{Approved: &yes, Actor: apiv1.AskActor{Issuer: "https://portal.example", Subject: "fixture-human"}}
	base := f.store()
	sw := Sweeper{Enabled: true, Store: base, Clock: clocktesting.NewFakeClock(f.now)}
	t.Run("answer commits first", func(t *testing.T) {
		ask := f.ask(t, s, apiv1.AskTypeApproval)
		writer := &answerBeforeExpiryClient{Client: f.client, id: ask.Name, answer: func() {
			if _, err := base.Answer(f.ctx, ask.Name, answer, f.now); err != nil {
				t.Fatal(err)
			}
		}}
		sw.Store.Client = writer
		sw.Sweep(f.ctx)
		got, err := base.Get(f.ctx, ask.Name)
		if writer.conflicts != 1 || err != nil || !got.ApprovalValid(f.now) || got.Closure != nil {
			t.Fatalf("answer should be the sole winner: conflicts=%d %v", writer.conflicts, err)
		}
	})
	t.Run("closure commits first", func(t *testing.T) {
		ask := f.ask(t, s, apiv1.AskTypeApproval)
		sw.Store.Client = f.client
		writer := &answerBeforeExpiryClient{Client: f.client, id: ask.Name, answer: func() { sw.Sweep(f.ctx) }}
		racingStore := base
		racingStore.Client = writer
		_, err := racingStore.Answer(f.ctx, ask.Name, answer, f.now)
		if writer.conflicts != 1 || !errors.Is(err, apiv1.ErrAskNotOpen) {
			t.Fatalf("closure should be the sole winner: conflicts=%d %v", writer.conflicts, err)
		}
		f.closed(t, ask, f.now)
	})
}
