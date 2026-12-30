package asks

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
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
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, rbacv1.AddToScheme, coord.AddToScheme, v1alpha1.AddToScheme} {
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
	operator := operatorAskClient(t, ctx, env.Config, c)
	f := &requesterClosureFixture{ctx: ctx, client: c, operator: operator, now: time.Date(2026, 12, 30, 19, 0, 0, 0, time.UTC)}
	t.Run("exact task results and incomplete lifecycle", f.results)
	t.Run("grant labels", f.grantLabels)
	t.Run("incomplete scan", f.incompleteScan)
	t.Run("finish time and agent state", f.finishEvidence)
	t.Run("continued task", f.continuedTask)
	t.Run("executor evidence", f.executorEvidence)
	t.Run("resume eligibility", f.resumeEligibility)
	t.Run("managed child decisions", f.managedChildDecisions)
	t.Run("deleted and replaced requesters", f.absence)
	t.Run("indeterminate reads reset absence", f.indeterminate)
	t.Run("result appears after Ask scan", f.resultDuringSweep)
	t.Run("continuation starts after the first read", f.continuationDuringSweep)
	t.Run("answer races in both orders", f.answerRaces)
	t.Run("stale Ask schema", f.staleAskSchema)
}

type requesterClosureFixture struct {
	ctx      context.Context
	client   client.Client
	operator client.Client
	now      time.Time
}

// operatorAskClient acts with the operator's installed Ask rights (haynes-ops
// dev-env-system/rbac/app/asks.yaml). In particular, asks/status has no patch.
func operatorAskClient(t *testing.T, ctx context.Context, config *rest.Config, admin client.Client) client.Client {
	t.Helper()
	const user = "fixture-operator"
	name := metav1.ObjectMeta{Name: user, Namespace: Namespace}
	role := &rbacv1.Role{ObjectMeta: name, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{coord.GroupVersion.Group}, Resources: []string{"asks"}, Verbs: []string{"get", "list", "create", "patch"}},
		{APIGroups: []string{coord.GroupVersion.Group}, Resources: []string{"asks/status"}, Verbs: []string{"update"}},
		{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"agentsessions"}, Verbs: []string{"get"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}},
	}}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: name, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: user},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	config = rest.CopyConfig(config)
	config.Impersonate.UserName = user
	c, err := client.New(config, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err := c.List(ctx, &coord.AskList{}, client.InNamespace(Namespace)); err == nil {
			break
		} else if !apierrors.IsForbidden(err) || time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	denied := &coord.Ask{ObjectMeta: metav1.ObjectMeta{Name: "ask-0000000000000000", Namespace: Namespace}}
	if err := c.Status().Patch(ctx, denied, client.RawPatch(types.MergePatchType, []byte(`{}`))); !apierrors.IsForbidden(err) {
		t.Fatalf("the fixture operator can patch asks/status: %v", err)
	}
	return c
}

func (f *requesterClosureFixture) store() KubeStore {
	return KubeStore{Client: f.operator, Live: f.operator, Namespace: Namespace}
}

func (f *requesterClosureFixture) sweeper() Sweeper {
	r := &controller.Reconciler{TerminalTaskPodReclaim: true, PrivateTerminalRecord: true, PrivateExecutorStop: true}
	return Sweeper{Enabled: true, Store: f.store(), Clock: clocktesting.NewFakeClock(f.now), PrivateTaskResumeLatched: r.PrivateTaskResumeLatched}
}

func (f *requesterClosureFixture) session(t *testing.T, name string, mode v1alpha1.SessionMode, phase v1alpha1.SessionPhase, result v1alpha1.TaskResultState) *v1alpha1.AgentSession {
	t.Helper()
	return f.sessionWithSpec(t, name, mode, phase, result, nil)
}

func (f *requesterClosureFixture) sessionWithSpec(t *testing.T, name string, mode v1alpha1.SessionMode, phase v1alpha1.SessionPhase, result v1alpha1.TaskResultState, edit func(*v1alpha1.AgentSessionSpec)) *v1alpha1.AgentSession {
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
	if edit != nil {
		edit(&s.Spec)
	}
	if err := f.client.Create(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	if mode == v1alpha1.ModeTask && s.Spec.Workspace == nil {
		s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{
			Version: 1, SessionUID: string(s.UID), HomeClaim: controller.HomeClaimName(s.Name), HomeUID: "fixture-home",
			BindingGeneration: s.Generation, Admission: "Started", ExecutorAttempted: true, ExecutorIntent: "fixture-intent",
			Provider: string(s.Spec.Agent), StopState: "Unknown",
		}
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
	sw := f.sweeper()
	sw.Store = store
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
	sw := f.sweeper()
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
			sw := f.sweeper()
			sw.Clock = clock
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
			sw := f.sweeper()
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
	return f.executorPod(t, s, corev1.PodRunning, started, true, false)
}

func (f *requesterClosureFixture) executorPod(t *testing.T, s *v1alpha1.AgentSession, phase corev1.PodPhase, started time.Time, latched, childDecisions bool) *corev1.Pod {
	t.Helper()
	doc := protocol.Session{SessionUID: string(s.UID), Name: s.Name, Repo: s.Spec.Repo, Agent: string(s.Spec.Agent),
		Mode: string(s.Spec.Mode), Model: s.Spec.Model, Prompt: s.Spec.Prompt, Caller: s.Spec.Caller, PrivateHistoryRetained: latched}
	if s.Spec.Workspace != nil {
		doc.Workspace = &protocol.WorkspaceBinding{ID: s.Spec.Workspace.ID, SessionUID: string(s.UID)}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: s.Name, Namespace: s.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: controller.ContainerName, Image: "fixture", Env: []corev1.EnvVar{
			{Name: protocol.SessionEnv, Value: string(raw)},
			{Name: protocol.SessionFileEnv},
		}}}},
	}
	if childDecisions {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env,
			corev1.EnvVar{Name: "AGENTD_ENABLE_CODEX_TASKS", Value: "true"},
			corev1.EnvVar{Name: "AGENTD_ENABLE_CHILD_DECISIONS", Value: "true"})
	}
	if err := f.client.Create(f.ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = phase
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
	sw := f.sweeper()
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
	sw := f.sweeper()
	sw.Clock = clock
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

func (f *requesterClosureFixture) resumeEligibility(t *testing.T) {
	const running, suspended = v1alpha1.OperatingModeRunning, v1alpha1.OperatingModeSuspended
	for _, tc := range []struct {
		name                        string
		agent                       v1alpha1.AgentKind
		operating                   v1alpha1.OperatingMode
		pod                         corev1.PodPhase
		shared, caller              bool
		bootLatch, podLatch, closed bool
	}{
		{"reclaimed", v1alpha1.AgentCodex, suspended, "", false, false, true, true, true},
		{"reclaimed-flag-off", v1alpha1.AgentCodex, suspended, "", false, false, false, true, false},
		{"shared-suspended", v1alpha1.AgentClaude, suspended, "", true, false, true, false, false},
		{"shared-finished", v1alpha1.AgentCodex, running, corev1.PodSucceeded, true, false, true, false, false},
		{"private-unlatched-finished", v1alpha1.AgentClaude, running, corev1.PodFailed, false, false, false, false, false},
		{"private-old-running", v1alpha1.AgentCodex, running, corev1.PodRunning, false, false, true, false, false},
		{"private-running-flag-off", v1alpha1.AgentCodex, running, corev1.PodRunning, false, false, false, true, false},
		{"private-running-latched", v1alpha1.AgentCodex, running, corev1.PodRunning, false, false, true, true, true},
		{"private-legacy-pod-finished", v1alpha1.AgentClaude, running, corev1.PodSucceeded, false, false, true, false, true},
		{"summoned-running", v1alpha1.AgentClaude, running, corev1.PodRunning, false, true, false, false, true},
		{"cursor-finished", v1alpha1.AgentCursor, running, corev1.PodSucceeded, false, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := v1alpha1.PhaseRunning
			if tc.operating == suspended {
				phase = v1alpha1.PhaseSuspended
			}
			s := f.sessionWithSpec(t, "resume-"+tc.name, v1alpha1.ModeTask, phase, v1alpha1.TaskResultSucceeded, func(spec *v1alpha1.AgentSessionSpec) {
				spec.Agent, spec.OperatingMode = tc.agent, tc.operating
				switch tc.agent {
				case v1alpha1.AgentCodex:
					spec.Model = "gpt-6.1-sol"
				case v1alpha1.AgentCursor:
					spec.Model = "grok-code-fast-1"
				}
				if tc.shared {
					spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "fixture"}
				}
				if tc.caller {
					spec.Caller, spec.Lane, spec.Profile = "fixture-caller", v1alpha1.LaneCuration, "ops"
					spec.Summon = &v1alpha1.SessionSummon{DispatchID: "fixture-dispatch", Priority: v1alpha1.SummonPriorityNormal,
						FallbackModel: "claude-opus-5", OnUnreported: v1alpha1.SummonOnUnreportedFailed, MaxHold: "20m"}
				}
			})
			if tc.pod != "" {
				pod := f.executorPod(t, s, tc.pod, f.now.Add(-10*time.Minute), tc.podLatch, false)
				s.Status.Agent.PodUID = string(pod.UID)
			}
			if strings.HasPrefix(tc.name, "reclaimed") {
				s.Status.Conditions = []metav1.Condition{
					{Type: controller.ConditionPrivateHistory, Status: metav1.ConditionTrue, Reason: "ExecutorEnded",
						Message: "The executor ended and its history is retained", LastTransitionTime: metav1.NewTime(f.now), ObservedGeneration: s.Generation},
					{Type: controller.ConditionTerminalTaskReclaim, Status: metav1.ConditionFalse, Reason: "Reclaimed",
						Message: "The terminal executor pod was reclaimed", LastTransitionTime: metav1.NewTime(f.now), ObservedGeneration: s.Generation},
				}
			}
			if err := f.client.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			ask := f.ask(t, s, apiv1.AskTypeInfo)
			r := &controller.Reconciler{TerminalTaskPodReclaim: tc.bootLatch, PrivateTerminalRecord: true, PrivateExecutorStop: true}
			sw := f.sweeper()
			sw.PrivateTaskResumeLatched = r.PrivateTaskResumeLatched
			sw.Sweep(f.ctx)
			if tc.closed {
				f.closed(t, ask, f.now)
			} else {
				f.unchanged(t, ask)
			}
		})
	}
}

func (f *requesterClosureFixture) managedChildDecisions(t *testing.T) {
	s := f.sessionWithSpec(t, "managed-child-can-continue", v1alpha1.ModeTask, v1alpha1.PhaseRunning, v1alpha1.TaskResultSucceeded, func(spec *v1alpha1.AgentSessionSpec) {
		spec.Agent, spec.Model, spec.OperatingMode = v1alpha1.AgentCodex, "gpt-6.1-sol", v1alpha1.OperatingModeRunning
		spec.Workspace = &v1alpha1.WorkspaceSpec{ID: "fixture"}
	})
	pod := f.executorPod(t, s, corev1.PodRunning, f.now.Add(-10*time.Minute), false, true)
	s.Status.Agent.PodUID = string(pod.UID)
	if err := f.client.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	ask := f.ask(t, s, apiv1.AskTypeInfo)
	sw := f.sweeper()
	sw.Sweep(f.ctx)
	f.unchanged(t, ask)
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
			sw := f.sweeper()
			sw.Clock = clock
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
	sw := f.sweeper()
	sw.Clock = clock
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
	store.Live = &closureReader{Reader: f.operator, get: func(obj client.Object) error {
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
	sw := f.sweeper()
	sw.Store = store
	sw.Sweep(f.ctx)
	f.closed(t, ask, f.now)
	if !reflect.DeepEqual(reads, []string{"session", "ask", "session", "ask"}) {
		t.Fatalf("live reads after Ask list: %v", reads)
	}
}

func (f *requesterClosureFixture) continuationDuringSweep(t *testing.T) {
	s := f.session(t, "continuation-during-sweep", v1alpha1.ModeTask, v1alpha1.PhaseRunning, v1alpha1.TaskResultSucceeded)
	ask := f.ask(t, s, apiv1.AskTypeInfo)
	store := f.store()
	store.Live = &closureReader{Reader: f.operator, afterGet: func(obj client.Object) {
		if a, ok := obj.(*coord.Ask); ok && a.Name == ask.Name {
			s.Status.Agent.Status = protocol.AgentBusy
			if err := f.client.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
		}
	}}
	sw := f.sweeper()
	sw.Store = store
	sw.Sweep(f.ctx)
	f.unchanged(t, ask)
}

func (f *requesterClosureFixture) answerRaces(t *testing.T) {
	s := f.session(t, "answer-races", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultFailed)
	yes := true
	answer := apiv1.AskAnswerRequest{Approved: &yes, Actor: apiv1.AskActor{Issuer: "https://portal.example", Subject: "fixture-human"}}
	base := f.store()
	sw := f.sweeper()
	sw.Store = base
	t.Run("answer commits first", func(t *testing.T) {
		ask := f.ask(t, s, apiv1.AskTypeApproval)
		writer := &answerBeforeExpiryClient{Client: f.operator, id: ask.Name, answer: func() {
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
		sw.Store.Client = f.operator
		writer := &answerBeforeExpiryClient{Client: f.operator, id: ask.Name, answer: func() { sw.Sweep(f.ctx) }}
		racingStore := base
		racingStore.Client = writer
		_, err := racingStore.Answer(f.ctx, ask.Name, answer, f.now)
		if writer.conflicts != 1 || !errors.Is(err, apiv1.ErrAskNotOpen) {
			t.Fatalf("closure should be the sole winner: conflicts=%d %v", writer.conflicts, err)
		}
		f.closed(t, ask, f.now)
	})
}

type pruningClosureClient struct {
	client.Client
}

func (c pruningClosureClient) Status() client.SubResourceWriter {
	return pruningClosureStatus{c.Client.Status()}
}

type pruningClosureStatus struct {
	client.SubResourceWriter
}

// Update stores the Ask without its closure. The caller's object keeps it, as
// it does after decoding a response that omits a pruned field.
func (s pruningClosureStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	pruned := obj.DeepCopyObject().(*coord.Ask)
	pruned.Status.Closure = nil
	if err := s.SubResourceWriter.Update(ctx, pruned, opts...); err != nil {
		return err
	}
	obj.SetResourceVersion(pruned.ResourceVersion)
	return nil
}

func (f *requesterClosureFixture) staleAskSchema(t *testing.T) {
	s := f.session(t, "schema-prunes-closure", v1alpha1.ModeTask, v1alpha1.PhaseFailed, v1alpha1.TaskResultSucceeded)
	first := f.ask(t, s, apiv1.AskTypeInfo)
	second := f.askAt(t, s, apiv1.AskTypeInfo, "other-schema-candidate", f.now.Add(-2*time.Minute))
	if second.Name < first.Name {
		first, second = second, first
	}
	counter := Closed.WithLabelValues(apiv1.AskClosureRequesterEnded)
	var before, after dto.Metric
	if err := counter.Write(&before); err != nil {
		t.Fatal(err)
	}
	var logs []string
	sw := f.sweeper()
	sw.Store.Client = pruningClosureClient{f.operator}
	sw.Store.Log = funcr.New(func(_, log string) { logs = append(logs, log) }, funcr.Options{})
	sw.Sweep(f.ctx)
	got, err := f.store().load(f.ctx, first.Name)
	if err != nil || got.Status.State != "withdrawn" || got.Status.Closure != nil || got.Labels[StateLabel] != "withdrawn" {
		t.Fatalf("unexpected pruned status or label: %v, %v", got, err)
	}
	f.unchanged(t, second)
	// Recovering the schema while the operator is running does not re-enable
	// closure. Expiry continues and a new sweeper can close with the new schema.
	expired := f.askAt(t, s, apiv1.AskTypeInfo, "before-prune", f.now.Add(-time.Hour))
	sw.Store.Client = f.operator
	sw.Sweep(f.ctx)
	sw.Sweep(f.ctx)
	f.unchanged(t, second)
	got, err = f.store().load(f.ctx, expired.Name)
	if err != nil || got.Status.State != "expired" {
		t.Fatalf("expiry interrupted: %v, %v", got, err)
	}
	if err := counter.Write(&after); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "status update dropped closure") || strings.Contains(logs[0], first.Spec.Question) ||
		before.GetCounter().GetValue() != after.GetCounter().GetValue() {
		t.Fatalf("pruned closure was counted, logged with content, or logged more than once: %v", logs)
	}
	restart := f.sweeper()
	restart.Sweep(f.ctx)
	f.closed(t, second, f.now)
}
