package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/exec"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
)

const codexStopCapableAnswer = `{"binary":"agentd","version":"dev","codexStopRecovery":1}`

var errLostCodexStopAck = errors.New("test lost the status write response")

type codexStopTestClient struct {
	*recordingClient
	createPod    func(*corev1.Pod)
	updateStatus func(*v1alpha1.AgentSession, func() error) error
	getSession   func(*v1alpha1.AgentSession)
}

func (c *codexStopTestClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.note("create", obj)
	if pod, ok := obj.(*corev1.Pod); ok && c.createPod != nil {
		c.createPod(pod)
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *codexStopTestClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := c.recordingClient.Get(ctx, key, obj, opts...)
	if s, ok := obj.(*v1alpha1.AgentSession); ok && err == nil && c.getSession != nil {
		c.getSession(s)
	}
	return err
}

func (c *codexStopTestClient) Status() client.SubResourceWriter {
	return codexStopTestStatus{SubResourceWriter: c.recordingClient.Status(), update: c.updateStatus}
}

type codexStopTestStatus struct {
	client.SubResourceWriter
	update func(*v1alpha1.AgentSession, func() error) error
}

func (w codexStopTestStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	write := func() error { return w.SubResourceWriter.Update(ctx, obj, opts...) }
	if s, ok := obj.(*v1alpha1.AgentSession); ok && w.update != nil {
		return w.update(s, write)
	}
	return write()
}

type codexStopTestReader struct {
	client.Reader
	get func(client.Object)
}

func (r codexStopTestReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if err == nil {
		r.get(obj)
	}
	return err
}

type codexStopFixture struct {
	t         *testing.T
	s         *v1alpha1.AgentSession
	pod       *corev1.Pod
	home      *corev1.PersistentVolumeClaim
	node      *corev1.Node
	now       time.Time
	names     codexworkbench.RemoteStopHosts
	writer    *codexStopTestClient
	reader    client.Reader
	qualified string
	probeErr  error
	commands  [][]string
	bound     []protocol.CodexStopBinding
	reply     func(*protocol.CodexStopBinding) (protocol.RescueReport, error)
}

func newCodexStopFixture(t *testing.T, named bool, editPod func(*corev1.Pod)) *codexStopFixture {
	t.Helper()
	f := &codexStopFixture{t: t, reader: k8s, now: time.Now().UTC().Truncate(time.Second), qualified: codexStopCapableAnswer}
	f.writer = &codexStopTestClient{recordingClient: &recordingClient{Client: k8s}, createPod: editPod}
	f.s = newSession(t, func(s *v1alpha1.AgentSession) {
		s.Spec.Agent, s.Spec.Mode = v1alpha1.AgentCodex, v1alpha1.ModeRemote
		s.Spec.Model, s.Spec.Effort, s.Spec.Prompt = "gpt-6.1-sol", "medium", ""
	})
	var err error
	if named {
		f.names, err = codexworkbench.ParseRemoteStopHosts(f.s.Name, f.s.Namespace)
		if err != nil {
			t.Fatal(err)
		}
	}
	f.node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: f.s.Name + "-node"}}
	if err := k8s.Create(context.Background(), f.node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := k8s.Delete(context.Background(), f.node); client.IgnoreNotFound(err) != nil {
			t.Error(err)
		}
	})
	f.reconcile()
	f.pod = markRunning(t, waitPod(t, f.s.Name), f.node.Name)
	f.home = waitClaim(t, f.s.Name)
	spec := f.pod.Spec.Containers[0].Image
	repo, digest, pinned := strings.Cut(spec, "@")
	if !pinned {
		digest = "sha256:" + strings.Repeat("a", 64)
	}
	if colon := strings.LastIndexByte(repo, ':'); colon > strings.LastIndexByte(repo, '/') {
		repo = repo[:colon]
	}
	f.setImageID(repo + "@" + digest)
	f.reconcile()
	return f
}

func (f *codexStopFixture) setImageID(image string) {
	f.t.Helper()
	f.pod.Status.ContainerStatuses[0].ImageID = image
	if err := k8s.Status().Update(context.Background(), f.pod); err != nil {
		f.t.Fatal(err)
	}
}

// Each call constructs a new reconciler and uses direct API storage. Restart
// tests advance its clock rather than waiting for a real retry or kubelet.
func (f *codexStopFixture) reconcileError() (ctrl.Result, error) {
	f.t.Helper()
	r := &Reconciler{
		Client: f.writer, APIReader: f.reader, Templates: templatesKey, SessionNamespace: sessionNS,
		Now: func() time.Time { return f.now }, CodexRemoteStopHosts: f.names,
		Rescuer: &ExecRescuer{exec: codexStopExecFunc(f.exec), timeout: RescueTimeout},
	}
	return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.s)})
}

func (f *codexStopFixture) reconcile() ctrl.Result {
	f.t.Helper()
	result, err := f.reconcileError()
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}

func (f *codexStopFixture) exec(_ context.Context, ns, pod, container string, argv []string, _ io.Reader, stdout, _ io.Writer) error {
	f.t.Helper()
	f.commands = append(f.commands, slices.Clone(argv))
	if ns != f.s.Namespace || pod != f.s.Name || container != ContainerName {
		f.t.Fatalf("unexpected exec destination %s/%s/%s", ns, pod, container)
	}
	if slices.Equal(argv, []string{codexStopAgentd, "version", "--format=json"}) {
		if f.probeErr != nil {
			return f.probeErr
		}
		_, err := io.WriteString(stdout, f.qualified)
		return err
	}
	var request *protocol.CodexStopBinding
	switch {
	case slices.Equal(argv, RescueCommand), slices.Equal(argv, []string{codexStopAgentd, "ctl", "rescue", "--stop-agent"}):
	case len(argv) == 10 && slices.Equal(argv[:5], []string{codexStopAgentd, "ctl", "rescue", "--stop-agent", "--codex-stop-operation"}) &&
		argv[6] == "--expected-session-uid" && argv[8] == "--expected-pod-uid":
		request = &protocol.CodexStopBinding{OperationID: argv[5], SessionUID: argv[7], PodUID: argv[9]}
		s := session(f.t, f.s.Name)
		op, capability := s.Status.CodexRemoteStop, s.Status.CodexRemoteStopCapability
		if op == nil || capability == nil || op.Phase != v1alpha1.CodexRemoteStopPending || !op.LastAttemptAt.Time.Equal(f.now) ||
			!request.Valid() || *request != codexStopRequest(op) || request.SessionUID != string(s.UID) ||
			request.PodUID != string(f.pod.UID) || op.HomeClaimUID != string(f.home.UID) || op.NodeUID != string(f.node.UID) {
			f.t.Fatalf("bound exec preceded the matching status write: request=%+v operation=%+v capability=%+v", request, op, capability)
		}
		f.bound = append(f.bound, *request)
	default:
		f.t.Fatalf("unexpected exec argv %q", argv)
	}

	report, stopErr := f.goodReport(request), error(nil)
	if f.reply != nil {
		report, stopErr = f.reply(request)
	}
	if report.Session != "" {
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
	}
	return stopErr
}

func (f *codexStopFixture) goodReport(request *protocol.CodexStopBinding) protocol.RescueReport {
	stop := &protocol.AgentStop{WasRunning: true}
	if request != nil {
		receipt := request.Receipt()
		stop.CodexRemoteStop = &receipt
	}
	return protocol.RescueReport{
		Session: f.s.Name, Stamp: f.now.Format(time.RFC3339), Agent: stop, OK: true, CleanAndPushed: true,
		Repos: []protocol.RepoRescue{{Path: "/home/dev/repos/" + f.s.Spec.Repo, Fetched: true}},
	}
}

func (f *codexStopFixture) suspend() { setMode(f.t, f.s.Name, v1alpha1.OperatingModeSuspended) }
func (f *codexStopFixture) resume()  { setMode(f.t, f.s.Name, v1alpha1.OperatingModeRunning) }

func (f *codexStopFixture) retained() *v1alpha1.AgentSession {
	f.t.Helper()
	pod := waitPod(f.t, f.s.Name)
	home := waitClaim(f.t, f.s.Name)
	s := session(f.t, f.s.Name)
	if s.UID != f.s.UID || pod.UID != f.pod.UID || home.UID != f.home.UID ||
		!pod.DeletionTimestamp.IsZero() || !home.DeletionTimestamp.IsZero() {
		f.t.Fatal("the exact Session, pod and HOME must be retained")
	}
	for _, entry := range f.writer.orderLog() {
		if strings.HasPrefix(entry, "delete ") {
			f.t.Fatalf("unexpected delete: %s", entry)
		}
	}
	return s
}

func (f *codexStopFixture) pending() *v1alpha1.CodexRemoteStopStatus {
	f.t.Helper()
	s := f.retained()
	op := s.Status.CodexRemoteStop
	blocked, ready := condition(&s.Status, ConditionRemovalBlocked), condition(&s.Status, ConditionPodReady)
	if op == nil || op.Phase != v1alpha1.CodexRemoteStopPending || op.Receipt != nil || op.Rescue != nil ||
		s.Status.Rescue != nil || blocked == nil || blocked.Status != metav1.ConditionTrue ||
		ready == nil || ready.Status != metav1.ConditionFalse {
		f.t.Fatalf("stop must stay pending without rescue proof: %+v; ready=%+v blocked=%+v rescue=%+v", op, ready, blocked, s.Status.Rescue)
	}
	return op
}

func (f *codexStopFixture) committed(generation int64) *v1alpha1.CodexRemoteStopStatus {
	f.t.Helper()
	s := f.retained()
	op, rescue := s.Status.CodexRemoteStop, s.Status.Rescue
	if op == nil || op.Phase != v1alpha1.CodexRemoteStopRemovalCommitted || op.RemovalCommittedAt == nil ||
		op.Receipt == nil || op.Receipt.OperationID != op.OperationID || op.Receipt.PodUID != string(f.pod.UID) ||
		op.Receipt.SessionUID != string(f.s.UID) || op.Rescue == nil || rescue == nil || op.Rescue.Stamp != rescue.Stamp ||
		op.Rescue.PodUID != rescue.PodUID || op.Rescue.Generation != rescue.Generation ||
		rescue.Generation != generation || op.Rescue.Result != string(rescue.Result) || rescue.Superseded {
		f.t.Fatalf("incomplete or stale rescue decision: operation=%+v rescue=%+v", op, rescue)
	}
	return op
}

func TestCodexStopRestartBeforeAcknowledgementSendsNoStop(t *testing.T) {
	for _, name := range []string{"conflict", "pruned", "unconfirmed"} {
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
				if s.Status.CodexRemoteStop == nil {
					return write()
				}
				switch name {
				case "conflict":
					return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("agentsessions").GroupResource(), s.Name, errors.New("test conflict"))
				case "pruned":
					s.Status.CodexRemoteStop = nil
					return write()
				default:
					return nil // Response claims the write is present, storage disagrees.
				}
			}
			f.reconcile()
			s := f.retained()
			if len(f.commands) != 1 || len(f.bound) != 0 || s.Status.CodexRemoteStop != nil {
				t.Fatalf("unconfirmed operation admitted stop: commands=%q, operation=%+v", f.commands, s.Status.CodexRemoteStop)
			}
			f.writer.updateStatus = nil
			f.resume()
			f.reconcile()
			s = f.retained()
			if s.Status.Phase != v1alpha1.PhaseRunning || len(f.commands) != 1 {
				t.Fatalf("resume before any stored operation did not retain service: phase=%s commands=%q", s.Status.Phase, f.commands)
			}
		})
	}
}

func TestCodexStopCacheBehindBeforeOperationCostsNoReplacement(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.writer.getSession = func(s *v1alpha1.AgentSession) {
		s.ResourceVersion = "1"
	}
	if result := f.reconcile(); result.RequeueAfter != time.Second {
		t.Fatalf("cache wait = %s", result.RequeueAfter)
	}
	if s := f.retained(); s.Status.CodexRemoteStopCapability != nil || s.Status.CodexRemoteStop != nil || len(f.commands) != 0 {
		t.Fatalf("stale cache wrote intent or executed: %+v %q", s.Status.CodexRemoteStop, f.commands)
	}
}

func TestCodexStopRestartBeforeDispatchKeepsCommittedIntent(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
		if err := write(); err != nil {
			return err
		}
		if s.Status.CodexRemoteStop != nil {
			return errLostCodexStopAck
		}
		return nil
	}
	if _, err := f.reconcileError(); !errors.Is(err, errLostCodexStopAck) {
		t.Fatalf("lost ACK error = %v", err)
	}
	original := f.pending()
	if len(f.commands) != 1 || len(f.bound) != 0 {
		t.Fatalf("stop arrived despite the lost ACK: %q", f.commands)
	}
	f.writer.updateStatus = nil
	f.resume()
	f.now = f.now.Add(rescueRetry - time.Second)
	if result := f.reconcile(); result.RequeueAfter != time.Second || len(f.bound) != 0 {
		t.Fatalf("retry before delay: %s, %q", result.RequeueAfter, f.commands)
	}
	if s := f.retained(); s.Status.Phase != v1alpha1.PhasePending {
		t.Fatalf("resume reported %s while operation pending", s.Status.Phase)
	}
	f.now = f.now.Add(time.Second)
	f.reconcile()
	op := f.committed(session(t, f.s.Name).Generation)
	if op.OperationID != original.OperationID || len(f.bound) != 1 {
		t.Fatalf("restart forgot operation %s or skipped its retry: %+v", original.OperationID, f.bound)
	}
}

func TestCodexStopRestartAfterLostReplyRetriesSameOperation(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.reply = func(_ *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("test lost exec reply")
	}
	f.suspend()
	f.reconcile()
	op := f.pending()
	f.reconcile()
	if len(f.bound) != 1 {
		t.Fatal("restart retried before the stored interval")
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	if done := f.committed(session(t, f.s.Name).Generation); len(f.bound) != 2 || f.bound[0] != f.bound[1] ||
		done.OperationID != op.OperationID || !done.LastAttemptAt.Time.Equal(f.now) {
		t.Fatalf("retry changed its operation or target: %+v", f.bound)
	}
}

func TestCodexStopRestartBeforeRescueAcknowledgementDoesNotDelete(t *testing.T) {
	for _, name := range []string{"write absent", "write present, response lost"} {
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
				op := s.Status.CodexRemoteStop
				if op == nil || op.Phase != v1alpha1.CodexRemoteStopRemovalCommitted {
					if s.Status.Rescue != nil {
						t.Fatal("rescue was written separately from RemovalCommitted")
					}
					return write()
				}
				if name == "write absent" {
					return nil
				}
				if err := write(); err != nil {
					return err
				}
				return errLostCodexStopAck
			}
			if result, err := f.reconcileError(); name == "write absent" {
				if err != nil || result.RequeueAfter != time.Second {
					t.Fatalf("missing committed decision: result=%+v err=%v", result, err)
				}
				f.pending()
			} else if !errors.Is(err, errLostCodexStopAck) {
				t.Fatalf("stored decision lost ACK = %v", err)
			}
			f.writer.updateStatus = nil
			f.now = f.now.Add(rescueRetry)
			f.reconcile()
			f.committed(session(t, f.s.Name).Generation)
			want := 1
			if name == "write absent" {
				want = 2
			}
			if len(f.bound) != want {
				t.Fatalf("restart bound calls=%d, want %d", len(f.bound), want)
			}
		})
	}
}

func TestCodexStopAgentdRestartDoesNotRestoreReadiness(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.reply = func(_ *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("test refused stop before restart")
	}
	f.suspend()
	f.reconcile()
	op := f.pending()
	f.pod.Status.ContainerStatuses[0].RestartCount++
	f.setImageID(f.pod.Status.ContainerStatuses[0].ImageID)
	s := session(t, f.s.Name)
	s.Status.Agent = &v1alpha1.AgentStatus{Status: protocol.AgentIdle}
	if err := k8s.Status().Update(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	f.resume()
	f.reconcile()
	if f.pending().OperationID != op.OperationID || len(f.commands) != 2 {
		t.Fatalf("restart cleared operation or reprobed: %q", f.commands)
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	f.committed(session(t, f.s.Name).Generation)
}

func TestCodexStopSecondSuspendKeepsOperationAndChecksGeneration(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	firstGeneration := session(t, f.s.Name).Generation
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		f.resume()
		f.suspend()
		return f.goodReport(request), nil
	}
	f.reconcile()
	op := f.pending()
	generation := session(t, f.s.Name).Generation
	if generation <= firstGeneration {
		t.Fatal("fixture did not advance generation")
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	if done := f.committed(generation); done.OperationID != op.OperationID || len(f.bound) != 2 || f.bound[0] != f.bound[1] {
		t.Fatalf("second suspend replaced operation: %+v", f.bound)
	}
}

func TestCodexStopResumeAfterRefusalQueuesFreshPod(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.reply = func(_ *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("test writers did not quiesce")
	}
	f.reconcile()
	op := f.pending()
	f.resume()
	f.reconcile()
	s := f.retained()
	if s.Status.Phase != v1alpha1.PhasePending || !strings.Contains(s.Status.PendingReason, "retry") || f.pending().OperationID != op.OperationID {
		t.Fatalf("resume lost operation or refusal: phase=%s detail=%q", s.Status.Phase, s.Status.PendingReason)
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	f.committed(session(t, f.s.Name).Generation)
}

func TestCodexStopResumeRaceHonorsCommitBoundary(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		f.resume()
		return f.goodReport(request), nil
	}
	f.reconcile()
	old := f.pending()
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	generation := session(t, f.s.Name).Generation
	done := f.committed(generation)
	f.suspend()
	f.resume()
	f.reconcile()
	s := f.retained()
	if done.OperationID != old.OperationID || f.committed(generation).OperationID != done.OperationID ||
		s.Generation <= generation || len(f.bound) != 2 || s.Status.Phase != v1alpha1.PhasePending {
		t.Fatalf("later mode change invalidated the committed decision: operation=%+v commands=%q phase=%s", done, f.commands, s.Status.Phase)
	}
}

func TestCodexStopLostReplyRetryBusyKeepsOperationPending(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.reply = func(_ *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("test lost exec reply")
	}
	f.reconcile()
	op := f.pending()
	f.now = f.now.Add(rescueRetry)
	f.reply = func(_ *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("codex host lifecycle is busy; stop and launch cannot overlap")
	}
	f.reconcile()
	s := f.retained()
	if f.pending().OperationID != op.OperationID || !strings.Contains(s.Status.PendingReason, "busy") {
		t.Fatalf("busy attempt changed operation or lost diagnostic: %q", s.Status.PendingReason)
	}
	f.reconcile()
	if len(f.bound) != 2 {
		t.Fatal("the busy refusal retried without waiting")
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	f.committed(session(t, f.s.Name).Generation)
}

func (f *codexStopFixture) loseCapabilityResponse() {
	f.t.Helper()
	f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
		if err := write(); err != nil {
			return err
		}
		if s.Status.CodexRemoteStopCapability != nil {
			return errLostCodexStopAck
		}
		return nil
	}
	if _, err := f.reconcileError(); !errors.Is(err, errLostCodexStopAck) {
		f.t.Fatalf("capability write error = %v", err)
	}
	f.writer.updateStatus = nil
	s := f.retained()
	if s.Status.CodexRemoteStopCapability == nil || s.Status.CodexRemoteStop != nil || len(f.commands) != 1 {
		f.t.Fatalf("capability write sent stop without its acknowledgement: %q", f.commands)
	}
}

func TestCodexStopNameRemovalBeforeFirstStopKeepsPodEligibility(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.loseCapabilityResponse()
	f.names = codexworkbench.RemoteStopHosts{}
	f.resume()
	f.reconcile()
	if s := f.retained(); s.Status.Phase != v1alpha1.PhaseRunning || s.Status.CodexRemoteStop != nil {
		t.Fatalf("capability by itself should not queue a stop after resume: %+v", s.Status.CodexRemoteStop)
	}
	f.suspend()
	f.reconcile()
	f.committed(session(t, f.s.Name).Generation)
	if len(f.commands) != 2 || len(f.bound) != 1 {
		t.Fatalf("flag removal changed the capable pod's stop route: %q", f.commands)
	}
}

func TestCodexStopUnboundRequestCannotFreezeUnrecordedPod(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.probeErr = errors.New("test version transport failure")
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		if request != nil {
			t.Fatal("unqualified target received a bound operation")
		}
		return protocol.RescueReport{}, errors.New("test agent refused unbound stop before lock, fence, signals or Git")
	}
	if result := f.reconcile(); result.RequeueAfter != rescueRetry {
		t.Fatalf("refusal retry = %s", result.RequeueAfter)
	}
	s := f.retained()
	if len(f.commands) != 2 || !slices.Equal(f.commands[1], []string{codexStopAgentd, "ctl", "rescue", "--stop-agent"}) ||
		s.Status.CodexRemoteStop != nil || s.Status.CodexRemoteStopCapability != nil || s.Status.Rescue != nil ||
		condition(&s.Status, ConditionRemovalBlocked) == nil {
		t.Fatalf("unbound refusal did not retain the unrecorded pod: %q", f.commands)
	}
}

func TestCodexStopUnrecordedUnknownVersionAttemptsLegacyStop(t *testing.T) {
	for _, name := range []string{"exec failed", "explicit field missing", "old plain version"} {
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			switch name {
			case "exec failed":
				f.probeErr = exec.CodeExitError{Err: errors.New("unsupported option"), Code: 2}
			case "explicit field missing":
				f.qualified = `{"binary":"agentd","version":"999.0.0"}`
			default:
				f.qualified = "agentd 2.109.0 (commit d44fb2, go1.26.0, linux/amd64)"
			}
			f.suspend()
			f.reconcile()
			f.legacySuspended([]string{codexStopAgentd, "ctl", "rescue", "--stop-agent"}, 2)
		})
	}
}

func TestCodexStopRecordedCapabilityNeverFallsBackOnProbeFailure(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.loseCapabilityResponse()
	f.probeErr = errors.New("test version transport is now unavailable")
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		if request == nil {
			t.Fatal("stored capability fell back to an unbound stop")
		}
		return protocol.RescueReport{}, errors.New("test uncertain delivery")
	}
	f.reconcile()
	op := f.pending()
	f.resume()
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	if done := f.committed(session(t, f.s.Name).Generation); done.OperationID != op.OperationID ||
		len(f.commands) != 3 || len(f.bound) != 2 {
		t.Fatalf("recorded capability was reclassified or lost: %q", f.commands)
	}
}

func TestCodexStopMismatchedConstructionDecisionNeverGetsBoundRequest(t *testing.T) {
	f := newCodexStopFixture(t, true, func(pod *corev1.Pod) {
		envOf(pod.Spec.Containers[0], protocol.CodexRemoteStopEnv).Value = "other-session-uid"
	})
	f.suspend()
	f.reconcile()
	f.legacySuspended(RescueCommand, 1)
}

func TestCodexStopCapabilityAcknowledgementPrecedesEveryQualifiedStop(t *testing.T) {
	for _, name := range []string{"pruned write response", "unconfirmed read"} {
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			var hide bool
			f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
				if err := write(); err != nil {
					return err
				}
				if s.Status.CodexRemoteStopCapability != nil {
					if name == "pruned write response" {
						s.Status.CodexRemoteStopCapability = nil
					} else {
						hide = true
					}
				}
				return nil
			}
			f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
				if current, ok := obj.(*v1alpha1.AgentSession); ok && hide {
					current.Status.CodexRemoteStopCapability = nil
				}
			}}
			f.reconcile()
			s := f.retained()
			if s.Status.CodexRemoteStopCapability == nil || s.Status.CodexRemoteStop != nil || len(f.commands) != 1 {
				t.Fatalf("stop before confirmed intended capability: %q", f.commands)
			}
			f.writer.updateStatus, f.reader = nil, k8s
			f.reconcile()
			f.committed(s.Generation)
			if len(f.commands) != 2 {
				t.Fatalf("restart rediscovered a stored capability: %q", f.commands)
			}
		})
	}
}

func TestCodexStopExplicitCapabilityDoesNotDependOnVersionStamp(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		capable      bool
	}{
		{"dev", codexStopCapableAnswer, true},
		{"prerelease", `{"binary":"agentd","version":"v0.0.0-preview","codexStopRecovery":1}`, true},
		{"large stamp without protocol", "agentd 9999.99.1 (commit example, go1.26.0, linux/amd64)", false},
		{"duplicate protocol", `{"binary":"agentd","version":"dev","codexStopRecovery":1,"codexStopRecovery":1}`, false},
		{"wrong protocol", `{"binary":"agentd","version":"dev","codexStopRecovery":2}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.qualified = tc.answer
			f.suspend()
			f.reconcile()
			if !tc.capable {
				f.legacySuspended([]string{codexStopAgentd, "ctl", "rescue", "--stop-agent"}, 2)
				return
			}
			f.committed(session(t, f.s.Name).Generation)
			if len(f.commands) != 2 || len(f.bound) != 1 {
				t.Fatalf("capable stamp did not bind: %q", f.commands)
			}
		})
	}
}

func TestCodexStopContradictoryCapabilityRequiresExplicitRepair(t *testing.T) {
	for _, name := range []string{"decision", "home", "image", "node", "version", "private history"} {
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			f.loseCapabilityResponse()
			before := f.retained().Status.CodexRemoteStopCapability.DeepCopy()
			if name == "image" {
				f.setImageID("sha256:" + strings.Repeat("b", 64))
			}
			if name == "private history" {
				s := session(t, f.s.Name)
				s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{
					Version: 1, SessionUID: string(s.UID), HomeClaim: f.home.Name,
					BindingGeneration: s.Generation, Admission: "Unknown", Provider: string(s.Spec.Agent), StopState: "Unknown",
				}
				if err := k8s.Status().Update(t.Context(), s); err != nil {
					t.Fatal(err)
				}
			}
			f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
				switch current := obj.(type) {
				case *corev1.Pod:
					if name == "decision" {
						envOf(current.Spec.Containers[0], protocol.CodexRemoteStopEnv).Value = "wrong-uid"
					}
				case *corev1.PersistentVolumeClaim:
					if name == "home" {
						current.UID = "same-name-replacement"
					}
				case *corev1.Node:
					if name == "node" {
						current.UID = "same-name-node-replacement"
					}
				case *v1alpha1.AgentSession:
					if name == "version" {
						current.Status.CodexRemoteStopCapability.Version = 2
					}
				}
			}}
			if name == "version" {
				// The reader simulates a version that the CRD normally rejects.
				f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
					s.Status.CodexRemoteStopCapability = before.DeepCopy()
					return write()
				}
			}
			f.reconcile()
			s := f.retained()
			blocked := condition(&s.Status, ConditionRemovalBlocked)
			if blocked == nil || blocked.Reason != codexStopConflictReason || len(f.commands) != 1 ||
				s.Status.CodexRemoteStopCapability == nil || s.Status.CodexRemoteStopCapability.Version != before.Version ||
				s.Status.CodexRemoteStopCapability.ImageDigest != before.ImageDigest || s.Status.CodexRemoteStop != nil ||
				name == "private history" && s.Status.PrivateHistory == nil {
				t.Fatalf("contradictory binding was dropped or gave a stop: blocked=%+v commands=%q", blocked, f.commands)
			}
		})
	}
}

func TestCodexStopSelfInflictedFreezeRecoversThroughRealOperation(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	const invented = "1b85a292-ed16-48bd-a224-bf2d5fc20fc2"
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		if request.OperationID == invented {
			t.Fatal("controller used the in-pod operation ID")
		}
		report := f.goodReport(request)
		report.Agent.CodexRemoteStop.OperationID = invented
		return report, nil
	}
	f.reconcile()
	op := f.pending()
	s := f.retained()
	if op.OperationID == invented || !strings.Contains(s.Status.PendingReason, "receipt does not match") {
		t.Fatalf("invented receipt was accepted or ignored: operation=%+v detail=%q", op, s.Status.PendingReason)
	}
	f.resume()
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	if done := f.committed(session(t, f.s.Name).Generation); done.OperationID != op.OperationID ||
		len(f.bound) != 2 || f.bound[0] != f.bound[1] {
		t.Fatalf("real operation did not retry in the same pod: %+v", f.bound)
	}
}

func TestCodexStopUnresolvedCapableImageDigestShowsRepairExit(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	image := f.pod.Status.ContainerStatuses[0].ImageID
	f.setImageID("sha256:" + strings.Repeat("c", 64))
	f.suspend()
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		if request != nil {
			t.Fatal("unproved digest admitted a bound stop")
		}
		return protocol.RescueReport{}, errors.New("test capable agent refused an unbound stop")
	}
	f.reconcile()
	s := f.retained()
	if c := condition(&s.Status, ConditionRemovalBlocked); c == nil || c.Reason != codexStopImageUnresolved ||
		s.Status.Phase != v1alpha1.PhasePending || s.Status.Rescue != nil || s.Status.CodexRemoteStop != nil ||
		s.Status.CodexRemoteStopCapability != nil || len(f.commands) != 2 ||
		!slices.Equal(f.commands[1], []string{codexStopAgentd, "ctl", "rescue", "--stop-agent"}) {
		t.Fatalf("unrecordable image committed a stop or lost its diagnostic: %+v %q", s.Status, f.commands)
	}
	f.resume()
	f.reconcile()
	if phase := f.retained().Status.Phase; phase != v1alpha1.PhaseRunning || len(f.commands) != 2 {
		t.Fatalf("resume with no operation lost untouched pod: %s %q", phase, f.commands)
	}
	f.suspend()
	f.now = f.now.Add(rescueRetry)
	f.setImageID(image)
	f.reply = nil
	f.reconcile()
	if op := f.committed(session(t, f.s.Name).Generation); op.RecoveryImageDigest != image || len(f.bound) != 1 {
		t.Fatalf("same image manifest evidence did not qualify the original pod: %+v", op)
	}
}

func TestCodexStopCompletedFailedGitRescueIsRecorded(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		report := f.goodReport(request)
		report.OK, report.CleanAndPushed = false, false
		report.Repos[0].Error = "test Git rescue failed after stop"
		return report, exec.CodeExitError{Err: errors.New("rescue failed"), Code: 1}
	}
	f.reconcile()
	s := f.retained()
	if op := f.committed(s.Generation); op.Rescue.Result != string(v1alpha1.RescueFailed) ||
		condition(&s.Status, ConditionRescueFailed).Status != metav1.ConditionTrue {
		t.Fatalf("failed Git rescue lost its completed verdict: %+v", s.Status.Rescue)
	}
}

func TestCodexStopLegacyExecutorLifecycleWithEmptyListAndOlderImage(t *testing.T) {
	for _, named := range []bool{false, true} {
		name := "empty list"
		if named {
			name = "older image"
		}
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, named, nil)
			f.probeErr = exec.CodeExitError{Err: errors.New("unsupported option"), Code: 2}
			if !named && f.pod.Annotations[codexStopHomeUIDAnnotation] != "" {
				t.Fatal("empty list changed pod construction")
			}
			f.suspend()
			f.reply = func(_ *protocol.CodexStopBinding) (protocol.RescueReport, error) {
				return protocol.RescueReport{}, errors.New("test legacy rescue refused")
			}
			f.reconcile()
			s := f.retained()
			if s.Status.Rescue != nil || condition(&s.Status, ConditionRemovalBlocked) == nil {
				t.Fatal("legacy refusal was not retained")
			}
			calls := len(f.commands)
			f.resume()
			f.reconcile()
			s = f.retained()
			if s.Status.Phase != v1alpha1.PhaseRunning || condition(&s.Status, ConditionRemovalBlocked) != nil || len(f.commands) != calls {
				t.Fatalf("legacy resume changed lifecycle: %+v, argv=%q", s.Status, f.commands)
			}
			f.suspend()
			f.reply = nil
			f.reconcile()
			if named {
				f.legacySuspended([]string{codexStopAgentd, "ctl", "rescue", "--stop-agent"}, 4)
			} else {
				f.legacySuspended(RescueCommand, 2)
			}
		})
	}
}

func (f *codexStopFixture) legacySuspended(command []string, calls int) {
	f.t.Helper()
	if len(f.commands) != calls || len(f.bound) != 0 || !slices.Equal(f.commands[calls-1], command) {
		f.t.Fatalf("unexpected old route: argv=%q", f.commands)
	}
	s := session(f.t, f.s.Name)
	if s.Status.CodexRemoteStopCapability != nil || s.Status.CodexRemoteStop != nil || s.Status.Rescue == nil ||
		s.Status.Rescue.PodUID != string(f.pod.UID) || s.Status.Rescue.Result != v1alpha1.RescueCleanAndPushed {
		f.t.Fatalf("legacy stop did not record its ordinary rescue: %+v", s.Status)
	}
	deletion := "delete *v1.Pod " + f.s.Name
	if !f.writer.before("record rescue of "+string(f.pod.UID), deletion) {
		f.t.Fatalf("did not write legacy rescue before delete: %q", f.writer.orderLog())
	}
	if home := waitClaim(f.t, f.s.Name); home.UID != f.home.UID || !home.DeletionTimestamp.IsZero() {
		f.t.Fatal("legacy suspend did not keep HOME")
	}
}
