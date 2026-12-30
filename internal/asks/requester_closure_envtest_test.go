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
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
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
	t.Run("grant labels", f.grantLabels)
	t.Run("incomplete scan", f.incompleteScan)
	t.Run("finish time and agent state", f.finishEvidence)
	t.Run("continued task", f.continuedTask)
	t.Run("executor evidence", f.executorEvidence)
	t.Run("deleted and replaced requesters", f.absence)
	t.Run("indeterminate reads reset absence", f.indeterminate)
	t.Run("result appears after Ask scan", f.resultDuringSweep)
	t.Run("continuation starts after the first read", f.continuationDuringSweep)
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
		s.Status.Agent = f.exitedAgent()
	}
	s.Status.Phase = phase
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *requesterClosureFixture) exitedAgent() *v1alpha1.AgentStatus {
	return &v1alpha1.AgentStatus{
		Status: protocol.AgentExited, Boot: protocol.BootReady,
		LastHeartbeat: &metav1.Time{Time: f.now},
		Task:          &v1alpha1.TaskStatus{FinishedAt: metav1.NewTime(f.now.Add(-time.Minute))},
	}
}

func (f *requesterClosureFixture) ask(t *testing.T, s *v1alpha1.AgentSession, kind apiv1.AskType) *coord.Ask {
	t.Helper()
	return f.askAt(t, s, kind, "request-closure-"+string(kind), f.now.Add(-2*time.Minute))
}

func (f *requesterClosureFixture) askAt(t *testing.T, s *v1alpha1.AgentSession, kind apiv1.AskType, id string, at time.Time) *coord.Ask {
	t.Helper()
	req := Requester{Namespace: Namespace, Name: s.Name, UID: string(s.UID)}
	in := infoCreate(id)
	in.Type = kind
	in.ExpiresIn = "30m"
	if kind == apiv1.AskTypeApproval {
		in.Scope = &apiv1.AskScope{Action: "Run fixture", Target: "Disposable test", ExpiresAt: f.now.Add(time.Hour)}
	}
	a, _, err := f.store().Create(f.ctx, req, in, at)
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
	if err != nil {
		t.Fatal(err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("Ask changed: resourceVersion %s → %s, status %#v", before.ResourceVersion, after.ResourceVersion, after.Status)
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
}

func (f *requesterClosureFixture) grantLabels(t *testing.T) {
	session := f.session(t, "grant-owner", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultFailed)
	req := Requester{Namespace: Namespace, Name: session.Name, UID: string(session.UID)}
	sw := Sweeper{Enabled: true, Store: f.store(), Clock: clocktesting.NewFakeClock(f.now)}
	for _, tc := range []struct{ name, id, label string }{
		{"missing", "ask-9876543210abcdef", ""},
		{"wrong", "ask-9876543210abcdee", "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := grantRecord(req, tc.id, "request-grant-"+tc.name, f.now.Add(-24*time.Hour))
			if tc.label == "" {
				delete(grant.Labels, StateLabel)
			} else {
				grant.Labels[StateLabel] = tc.label
			}
			if err := f.client.Create(f.ctx, grant); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := f.client.Delete(f.ctx, grant); err != nil {
					t.Error(err)
				}
			})
			sw.Sweep(f.ctx)
			got, err := f.store().load(f.ctx, grant.Name)
			if err != nil {
				t.Fatal(err)
			}
			grant.Labels[StateLabel] = "open"
			if !reflect.DeepEqual(got.Labels, grant.Labels) || !reflect.DeepEqual(got.Status, grant.Status) || !reflect.DeepEqual(got.Spec, grant.Spec) {
				t.Fatalf("grant label, status or spec after sweep: %v, %#v, %#v", got.Labels, got.Status, got.Spec)
			}
		})
	}
}

func (f *requesterClosureFixture) incompleteScan(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failAfter int
		pages     int
	}{
		{"second-page-error", 1, 2},
		{"page-bound", 0, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := clocktesting.NewFakeClock(f.now)
			reader := &closureReader{Reader: f.client}
			sw := Sweeper{Enabled: true, Store: f.store(), Clock: clock}
			sw.Store.Live = reader
			gone := f.session(t, "gone-"+tc.name, v1alpha1.ModeTask, v1alpha1.PhaseRunning, "")
			absent := f.ask(t, gone, apiv1.AskTypeInfo)
			if err := f.client.Delete(f.ctx, gone); err != nil {
				t.Fatal(err)
			}
			sw.Sweep(f.ctx)
			clock.Step(time.Minute)

			finished := f.session(t, "finished-"+tc.name, v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultSucceeded)
			open := f.ask(t, finished, apiv1.AskTypeInfo)
			expired := f.askAt(t, finished, apiv1.AskTypeInfo, "request-overdue", f.now.Add(-time.Hour))
			forceStateLabel(t, f.client, f.ctx, open.Name, "expired")
			pages := 0
			reader.list = func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				pages++
				if tc.failAfter != 0 && pages > tc.failAfter {
					return errors.New("next Ask page unavailable")
				}
				if pages == 1 {
					if err := f.client.List(ctx, list, opts...); err != nil {
						return err
					}
				}
				list.(*coord.AskList).Continue = "next"
				return nil
			}
			sw.Sweep(f.ctx)
			if pages != tc.pages {
				t.Fatalf("read %d pages, want %d", pages, tc.pages)
			}
			f.unchanged(t, absent)
			got, err := f.store().load(f.ctx, expired.Name)
			if err != nil || got.Status.State != "expired" || got.Labels[StateLabel] != "expired" {
				t.Fatalf("page one Ask did not expire: %v, %v", got, err)
			}
			got, err = f.store().load(f.ctx, open.Name)
			if err != nil || !reflect.DeepEqual(got.Status, open.Status) || got.Labels[StateLabel] != "open" {
				t.Fatalf("page one Ask should only have its label repaired: %v, %v", got, err)
			}
			reader.list = nil
			sw.Sweep(f.ctx)
			f.unchanged(t, absent)
			f.closed(t, open, clock.Now())
		})
	}
}

func (f *requesterClosureFixture) finishEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, agent string
		created     time.Duration // relative to the original finish
		change      func(*v1alpha1.AgentStatus)
		closed      bool
	}{
		{name: "exited", agent: protocol.AgentExited, created: -time.Second, closed: true},
		{name: "after-finish", agent: protocol.AgentExited, created: time.Second},
		{name: "finish-second", agent: protocol.AgentExited},
		{name: "no-finish-time", agent: protocol.AgentExited, created: -time.Second, change: func(a *v1alpha1.AgentStatus) { a.Task = nil }},
		{name: "future-finish-time", agent: protocol.AgentExited, created: -time.Second, change: func(a *v1alpha1.AgentStatus) { a.Task.FinishedAt.Time = a.LastHeartbeat.Add(time.Second) }},
		{name: "busy", agent: protocol.AgentBusy, created: -time.Second},
		{name: "idle", agent: protocol.AgentIdle, created: -time.Second},
		{name: "waiting", agent: protocol.AgentWaiting, created: -time.Second},
		{name: "pending", agent: protocol.AgentPending, created: -time.Second},
		{name: "failed", agent: protocol.AgentFailed, created: -time.Second},
		{name: "interrupted", agent: protocol.AgentInterrupted, created: -time.Second},
		{name: "login-required", agent: protocol.AgentLoginRequired, created: -time.Second},
		{name: "unknown", agent: "unknown", created: -time.Second},
		{name: "empty", created: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := f.session(t, "finish-"+tc.name, v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultSucceeded)
			created := s.Status.Agent.Task.FinishedAt.Add(tc.created)
			s.Status.Agent.Status = tc.agent
			if tc.change != nil {
				tc.change(s.Status.Agent)
			}
			if err := f.client.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			ask := f.askAt(t, s, apiv1.AskTypeInfo, "finish-evidence", created)
			sw := Sweeper{Enabled: true, Store: f.store(), Clock: clocktesting.NewFakeClock(f.now)}
			sw.Sweep(f.ctx)
			if tc.closed {
				f.closed(t, ask, f.now)
			} else {
				f.unchanged(t, ask)
			}
		})
	}
}

func (f *requesterClosureFixture) runningPod(t *testing.T, s *v1alpha1.AgentSession, started time.Time) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: s.Name, Namespace: s.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: controller.ContainerName, Image: "fixture"}}},
	}
	if err := f.client.Create(f.ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  controller.ContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}},
	}}
	if err := f.client.Status().Update(f.ctx, pod); err != nil {
		t.Fatal(err)
	}
	return pod
}

func (f *requesterClosureFixture) continuedTask(t *testing.T) {
	s := f.session(t, "continued", v1alpha1.ModeTask, v1alpha1.PhaseRunning, v1alpha1.TaskResultSucceeded)
	pod := f.runningPod(t, s, f.now.Add(-10*time.Minute))
	s.Status.Agent.PodUID = string(pod.UID)
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	old := f.ask(t, s, apiv1.AskTypeInfo)
	newAsk := f.askAt(t, s, apiv1.AskTypeInfo, "after-continuation", f.now.Add(-time.Second))
	sw := Sweeper{Enabled: true, Store: f.store(), Clock: clocktesting.NewFakeClock(f.now)}
	// Explicit Claude continuation can start on this same pod before it reports anything.
	sw.Sweep(f.ctx)
	f.unchanged(t, old)
	f.unchanged(t, newAsk)

	s.Status.Agent.Status = protocol.AgentBusy
	s.Status.RemoteControl = &v1alpha1.RemoteControlStatus{Name: "Continued", State: protocol.RemoteRegistered}
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	sw.Sweep(f.ctx)
	f.unchanged(t, old)
	f.unchanged(t, newAsk)

	s.Status.Agent.Status = protocol.AgentExited
	s.Status.RemoteControl.State = protocol.RemoteOffline
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	sw.Sweep(f.ctx)
	f.closed(t, old, f.now)
	f.unchanged(t, newAsk)
}

func (f *requesterClosureFixture) executorEvidence(t *testing.T) {
	s := f.session(t, "replacement-executor", v1alpha1.ModeTask, v1alpha1.PhaseRunning, v1alpha1.TaskResultSucceeded)
	s.Status.Agent.PodUID = "previous-executor"
	s.Status.RemoteControl = &v1alpha1.RemoteControlStatus{Name: "Continued", State: protocol.RemoteOffline}
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	old := f.ask(t, s, apiv1.AskTypeInfo)
	pod := f.runningPod(t, s, f.now.Add(-time.Second))
	clock := clocktesting.NewFakeClock(f.now)
	sw := Sweeper{Enabled: true, Store: f.store(), Clock: clock}
	sw.Sweep(f.ctx) // New pod before its first heartbeat.
	f.unchanged(t, old)

	s.Status.Agent.PodUID = string(pod.UID)
	s.Status.Agent.LastHeartbeat = &metav1.Time{Time: f.now.Add(-time.Second)}
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	sw.Sweep(f.ctx) // Heartbeat predates or shares the restart second.
	f.unchanged(t, old)

	s.Status.Agent.LastHeartbeat = &metav1.Time{Time: f.now}
	s.Status.Agent.Boot = protocol.BootBooting
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	sw.Sweep(f.ctx) // The boot reporter can still see the original task result.
	f.unchanged(t, old)

	s.Status.Agent.Boot = protocol.BootReady
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	clock.Step(2*time.Minute + time.Second)
	sw.Sweep(f.ctx)
	f.unchanged(t, old)

	// Reclaim leaves the original result and exited heartbeat. With no live
	// executor and that proof still present, the earlier Ask can close.
	if err := f.client.Delete(f.ctx, pod); err != nil {
		t.Fatal(err)
	}
	sw.Sweep(f.ctx)
	f.closed(t, old, clock.Now())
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
	list      func(context.Context, client.ObjectList, ...client.ListOption) error
	get       func(client.Object) error
	afterGet  func(client.Object)
}

func (r *closureReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if r.listError != nil {
		return r.listError
	}
	if r.list != nil {
		return r.list(ctx, list, opts...)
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
		func(s *v1alpha1.AgentSession) { s.Status.Agent.Task.FinishedAt = metav1.Time{} },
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
			if s.Status.TaskResult == nil {
				s.Status.TaskResult = &v1alpha1.TaskResultStatus{State: v1alpha1.TaskResultSucceeded}
				s.Status.Agent = f.exitedAgent()
				return f.client.Status().Update(f.ctx, s)
			}
		case *coord.Ask:
			reads = append(reads, "ask")
		}
		return nil
	}}
	sw := Sweeper{Enabled: true, Store: store, Clock: clocktesting.NewFakeClock(f.now)}
	sw.Sweep(f.ctx)
	f.closed(t, ask, f.now)
	if !reflect.DeepEqual(reads, []string{"session", "ask", "session"}) {
		t.Fatalf("live reads after Ask list: %v", reads)
	}
}

func (f *requesterClosureFixture) continuationDuringSweep(t *testing.T) {
	s := f.session(t, "continuation-during-sweep", v1alpha1.ModeTask, v1alpha1.PhaseRunning, v1alpha1.TaskResultSucceeded)
	ask := f.ask(t, s, apiv1.AskTypeInfo)
	store := f.store()
	store.Live = &closureReader{Reader: f.client, afterGet: func(obj client.Object) {
		if a, ok := obj.(*coord.Ask); ok && a.Name == ask.Name {
			s.Status.Agent.Status = protocol.AgentBusy
			if err := f.client.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
		}
	}}
	sw := Sweeper{Enabled: true, Store: store, Clock: clocktesting.NewFakeClock(f.now)}
	sw.Sweep(f.ctx)
	f.unchanged(t, ask)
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
