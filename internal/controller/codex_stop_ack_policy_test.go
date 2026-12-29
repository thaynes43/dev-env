package controller

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	waitutil "k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const codexStopPolicyOperator = "system:serviceaccount:dev-env-system:dev-env-operator"

func readCodexStopPolicy(t *testing.T) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	data, err := os.ReadFile("../../.agents/sagas/distributed-dev-env/designs/068-codex-stop-ack-policy.proposed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	policy := new(admissionv1.ValidatingAdmissionPolicy)
	binding := new(admissionv1.ValidatingAdmissionPolicyBinding)
	for _, obj := range []any{policy, binding} {
		if err := decoder.Decode(obj); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range policy.Spec.Variables {
		if v.Name == "ackActor" && v.Expression == "''" {
			return policy, binding
		}
	}
	t.Fatal("the proposed policy must ship with ACK_ACTOR unset")
	return nil, nil
}

func checkCodexStopPolicyFields(t *testing.T, p *admissionv1.ValidatingAdmissionPolicy) {
	t.Helper()
	for _, v := range p.Spec.Variables {
		var typ reflect.Type
		var old, next string
		var skip []string
		switch v.Name {
		case "sameStatus":
			typ = reflect.TypeFor[v1alpha1.AgentSessionStatus]()
			old, next = "oldObject.status", "object.status"
			skip = []string{"codexRemoteStop"}
		case "sameOperation":
			typ = reflect.TypeFor[v1alpha1.CodexRemoteStopStatus]()
			old, next = "variables.oldStop", "variables.newStop"
			skip = []string{"recoveryAck", "recoveryHoldAck"}
		default:
			continue
		}
		for field := range typ.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == skip[0] || len(skip) == 2 && name == skip[1] {
				continue
			}
			if !strings.Contains(v.Expression, "has("+old+"."+name+")") ||
				!strings.Contains(v.Expression, "has("+next+"."+name+")") ||
				!strings.Contains(v.Expression, old+"."+name+" == "+next+"."+name) {
				t.Errorf("%s is missing a presence and value comparison for %s", v.Name, name)
			}
		}
	}
}

func codexStopPolicyAs(t *testing.T, username string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(restCfg)
	// Every fixture has wildcard RBAC on the local envtest API. A refusal is
	// evidence about admission, including for an unrelated administrator.
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters", "system:authenticated"}}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func configureCodexStopPolicyActor(p *admissionv1.ValidatingAdmissionPolicy) {
	for i := range p.Spec.Variables {
		if p.Spec.Variables[i].Name == "ackActor" {
			p.Spec.Variables[i].Expression = strconv.Quote(codexStopTestActor)
		}
	}
}

func installCodexStopPolicy(t *testing.T, p *admissionv1.ValidatingAdmissionPolicy, b *admissionv1.ValidatingAdmissionPolicyBinding, probe *v1alpha1.AgentSession) {
	t.Helper()
	// Cleanup waits for the admission caches too. The controller suite shares
	// this local server and the next test uses the ordinary fixture identity.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := waitutil.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
			var s v1alpha1.AgentSession
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(probe), &s); err != nil {
				return false, err
			}
			op := s.Status.CodexRemoteStop
			op.LastAttemptAt = metav1.NewTime(op.LastAttemptAt.Add(time.Second))
			err := k8s.Status().Update(ctx, &s, client.DryRunAll)
			return err == nil, nil
		}); err != nil {
			t.Errorf("waiting for local policy teardown: %v", err)
		}
	})
	for _, obj := range []client.Object{p, b} {
		if err := k8s.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := k8s.Delete(context.Background(), obj); client.IgnoreNotFound(err) != nil {
				t.Error(err)
			}
		})
	}
}

func codexStopPolicyDenied(err error) bool {
	return err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'dev-env-codex-stop-ack'")
}

func expectCodexStopPolicyDeny(t *testing.T, err error) {
	t.Helper()
	if !codexStopPolicyDenied(err) {
		t.Fatalf("expected the proposed ACK admission policy to deny the write, got %v", err)
	}
}

func awaitCodexStopPolicy(t *testing.T, request func() error, expected func(error) bool) {
	t.Helper()
	var last error
	if err := waitutil.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 15*time.Second, true, func(context.Context) (bool, error) {
		last = request()
		return expected(last), nil
	}); err != nil {
		t.Fatalf("waiting for policy enforcement: %v, most recent API result %v", err, last)
	}
}

func policyAckCandidate(s *v1alpha1.AgentSession) *v1alpha1.AgentSession {
	next := s.DeepCopy()
	op := next.Status.CodexRemoteStop
	op.RecoveryAck = testCodexStopAck(op, op.PodUID, op.NodeUID, op.LastAttemptAt.Time)
	return next
}

func policyRecoveryRequired(t *testing.T) *v1alpha1.AgentSession {
	t.Helper()
	f := newCodexStopFixture(t, true, nil)
	f.refuseStop()
	f.finishPodInEnvtest()
	f.reconcile()
	return session(t, f.s.Name)
}

func TestCodexStopAcknowledgementAdmissionNamesExactWriters(t *testing.T) {
	s := policyRecoveryRequired(t)
	absent := newSession(t, nil)
	p, b := readCodexStopPolicy(t)
	checkCodexStopPolicyFields(t, p)
	installCodexStopPolicy(t, p, b, s)
	op := codexStopPolicyAs(t, codexStopPolicyOperator)
	actor := codexStopPolicyAs(t, codexStopTestActor)
	ack := policyAckCandidate(s)
	tryActor := func() error { return actor.Status().Update(t.Context(), ack.DeepCopy(), client.DryRunAll) }
	awaitCodexStopPolicy(t, tryActor, codexStopPolicyDenied)

	configureCodexStopPolicyActor(p)
	if err := k8s.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	awaitCodexStopPolicy(t, tryActor, func(err error) bool { return err == nil })
	for _, username := range []string{
		"system:serviceaccount:dev-agents:dev-env-agent",
		"system:serviceaccount:dev-agents:workbench",
		"system:serviceaccount:flux-system:kustomize-controller",
		"system:serviceaccount:flux-system:helm-controller",
		"system:serviceaccount:frontend:headlamp",
		"unrelated-envtest-admin",
	} {
		t.Run(username, func(t *testing.T) {
			c := codexStopPolicyAs(t, username)
			forged := ack.DeepCopy()
			forged.Status.CodexRemoteStop.RecoveryAck.Actor = username
			expectCodexStopPolicyDeny(t, c.Status().Update(t.Context(), forged, client.DryRunAll))
		})
	}
	mods := map[string]func(*v1alpha1.AgentSession){
		"forged actor": func(s *v1alpha1.AgentSession) { s.Status.CodexRemoteStop.RecoveryAck.Actor = "forged" },
		"stale time": func(s *v1alpha1.AgentSession) {
			ack := s.Status.CodexRemoteStop.RecoveryAck
			ack.At = metav1.NewTime(ack.At.Add(-time.Second))
		},
		"other status": func(s *v1alpha1.AgentSession) { s.Status.PendingReason = "unrelated change" },
		"login state": func(s *v1alpha1.AgentSession) {
			s.Status.ClaudeLoginState = &protocol.ClaudeLoginState{Wake: &protocol.ClaudeLoginWake{
				ObservedAt: "2026-12-25T02:00:00Z", State: protocol.ClaudeWakeHeld,
			}}
		},
		"capability": func(s *v1alpha1.AgentSession) { s.Status.CodexRemoteStopCapability.PodUID = "different-capability" },
		"phase": func(s *v1alpha1.AgentSession) {
			s.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
			s.Status.CodexRemoteStop.RecoveryHoldRescueAttempted = new(false)
		},
	}
	for change, edit := range mods {
		t.Run(change, func(t *testing.T) {
			bad := ack.DeepCopy()
			edit(bad)
			expectCodexStopPolicyDeny(t, actor.Status().Update(t.Context(), bad, client.DryRunAll))
		})
	}
	stale := ack.DeepCopy()
	heartbeat := s.DeepCopy()
	heartbeat.Status.PendingReason = "unrelated status update"
	if err := actor.Status().Update(t.Context(), heartbeat); err != nil {
		t.Fatal(err)
	}
	if err := actor.Status().Update(t.Context(), stale); !apierrors.IsConflict(err) {
		t.Fatalf("stale resourceVersion should fail, got %v", err)
	}
	if err := actor.Status().Patch(t.Context(), policyAckCandidate(heartbeat), client.MergeFromWithOptions(heartbeat, client.MergeFromWithOptimisticLock{})); err != nil {
		t.Fatal(err)
	}
	stored := session(t, s.Name)
	if !apiequality.Semantic.DeepEqual(stored.Status.CodexRemoteStop.RecoveryAck, ack.Status.CodexRemoteStop.RecoveryAck) {
		t.Fatal("the chosen actor's bound acknowledgement did not survive API storage")
	}
	for _, c := range []client.Client{op, actor, codexStopPolicyAs(t, "unrelated-envtest-admin")} {
		changed := stored.DeepCopy()
		changed.Status.CodexRemoteStop.RecoveryAck.EvidenceRef = "different-incident"
		// CRD transition validation independently denies present-value edits.
		if err := c.Status().Update(t.Context(), changed, client.DryRunAll); err == nil {
			t.Fatal("a present ACK changed")
		}
	}
	erase := stored.DeepCopy()
	erase.Status = v1alpha1.AgentSessionStatus{}
	if err := op.Status().Update(t.Context(), erase, client.DryRunAll); err == nil {
		t.Fatal("erasing status erased the ACK latch")
	}
	consume := stored.DeepCopy()
	consume.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	consume.Status.CodexRemoteStop.RecoveryHoldRescueAttempted = new(false)
	if err := op.Status().Update(t.Context(), consume); err != nil {
		t.Fatalf("operator could not preserve the source ACK: %v", err)
	}

	// A hold ACK is a distinct slot. Only a change of the lost hold binding
	// may consume it; the source ACK remains in the record.
	lost := consume.DeepCopy()
	hold := lost.Status.CodexRemoteStop
	hold.RecoveryHoldUID, hold.RecoveryHoldNodeName, hold.RecoveryHoldNodeUID = "lost-hold", "node", "hold-node"
	hold.RecoveryHoldRescueAttempted = new(true)
	*hold.RecoveryHoldRescueAttempted = true
	if err := op.Status().Update(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	hold = lost.Status.CodexRemoteStop
	hold.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	if err := op.Status().Update(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	hold = lost.Status.CodexRemoteStop
	hold.RecoveryHoldAck = testCodexStopAck(hold, hold.RecoveryHoldUID, hold.RecoveryHoldNodeUID, hold.LastAttemptAt.Time)
	if err := actor.Status().Update(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	retarget := lost.DeepCopy()
	replacement := retarget.Status.CodexRemoteStop
	replacement.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	replacement.RecoveryHoldUID = "replacement-hold"
	replacement.RecoveryHoldRescueAttempted = new(false)
	replacement.RecoveryHoldAck.PodUID = replacement.RecoveryHoldUID
	expectCodexStopPolicyDeny(t, op.Status().Update(t.Context(), retarget, client.DryRunAll))
	used := lost.DeepCopy()
	swap := used.Status.CodexRemoteStop
	swap.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	swap.RecoveryHoldUID, swap.RecoveryHoldNodeName, swap.RecoveryHoldNodeUID = "", "", ""
	swap.RecoveryHoldRescueAttempted, swap.RecoveryHoldAck = new(false), nil
	expectCodexStopPolicyDeny(t, actor.Status().Update(t.Context(), used.DeepCopy(), client.DryRunAll))
	if err := op.Status().Update(t.Context(), used); err != nil {
		t.Fatalf("operator could not consume the lost hold ACK: %v", err)
	}
	if used.Status.CodexRemoteStop.RecoveryHoldAck != nil ||
		!apiequality.Semantic.DeepEqual(used.Status.CodexRemoteStop.RecoveryAck, ack.Status.CodexRemoteStop.RecoveryAck) {
		t.Fatal("hold consumption failed to retain the source ACK")
	}

	complete := used.DeepCopy()
	recovered := complete.Status.CodexRemoteStop
	recovered.RecoveryHoldUID, recovered.RecoveryHoldNodeName, recovered.RecoveryHoldNodeUID = "new-hold", "node", "new-node"
	recovered.RecoveryHoldRescueAttempted = new(true)
	if err := op.Status().Update(t.Context(), complete); err != nil {
		t.Fatal(err)
	}
	recovered = complete.Status.CodexRemoteStop
	recovered.Phase = v1alpha1.CodexRemoteStopRemovalCommitted
	recovered.Receipt = &v1alpha1.CodexRemoteStopReceipt{
		Version: protocol.CodexStopRecoveryProtocol, OperationID: recovered.OperationID,
		SessionUID: recovered.SessionUID, PodUID: recovered.RecoveryHoldUID,
	}
	recovered.Rescue = &v1alpha1.CodexRemoteStopRescue{
		PodUID: recovered.RecoveryHoldUID, Generation: complete.Generation, Stamp: "policy-test-rescue", Result: string(v1alpha1.RescueVerified),
	}
	recovered.RemovalCommittedAt = recovered.LastAttemptAt.DeepCopy()
	complete.Status.Rescue = &v1alpha1.RescueStatus{
		PodUID: recovered.Rescue.PodUID, Generation: recovered.Rescue.Generation, Stamp: recovered.Rescue.Stamp,
		Result: v1alpha1.RescueVerified, At: recovered.RemovalCommittedAt,
	}
	if err := op.Status().Update(t.Context(), complete); err != nil {
		t.Fatal(err)
	}
	complete.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopComplete
	if err := op.Status().Update(t.Context(), complete); err != nil {
		t.Fatal(err)
	}
	if complete.Status.CodexRemoteStop.RecoveryAck == nil {
		t.Fatal("Complete lost the source ACK")
	}
	next := complete.DeepCopy()
	next.Status.CodexRemoteStopCapability.PodUID = "new-source"
	next.Status.CodexRemoteStop = newCodexStopOperation(next.Status.CodexRemoteStopCapability,
		v1alpha1.CodexRemoteStopExecutor, complete.Status.CodexRemoteStop.LastAttemptAt)
	expectCodexStopPolicyDeny(t, actor.Status().Update(t.Context(), next.DeepCopy(), client.DryRunAll))
	if err := op.Status().Update(t.Context(), next); err != nil {
		t.Fatalf("operator could not replace Complete and retire its source ACK: %v", err)
	}

	// Both status/record absence and equality are total and skip validation.
	absent.Status.PendingReason = "heartbeat with no protected records"
	if err := actor.Status().Update(t.Context(), absent); err != nil {
		t.Fatal(err)
	}
	next.Status.PendingReason = "heartbeat with equal protected records"
	if err := actor.Status().Update(t.Context(), next); err != nil {
		t.Fatal(err)
	}
}

func TestCodexStopOperatorAccountCannotAddAcknowledgement(t *testing.T) {
	s := policyRecoveryRequired(t)
	f := newCodexStopFixture(t, true, nil)
	f.bindUnadmittedRecoveryHold()
	f.reply = f.failedGitReport
	f.reconcile()
	f.finishPodInEnvtest()
	f.reconcile()
	hold := session(t, f.s.Name)
	lost := hold.Status.CodexRemoteStop
	lost.RecoveryHoldAck = testCodexStopAck(lost, lost.RecoveryHoldUID, lost.RecoveryHoldNodeUID, f.now)

	p, b := readCodexStopPolicy(t)
	configureCodexStopPolicyActor(p)
	installCodexStopPolicy(t, p, b, s)
	op := codexStopPolicyAs(t, codexStopPolicyOperator)
	withAck := policyAckCandidate(s)
	tryOperator := func() error { return op.Status().Update(t.Context(), withAck.DeepCopy(), client.DryRunAll) }
	awaitCodexStopPolicy(t, tryOperator, codexStopPolicyDenied)
	expectCodexStopPolicyDeny(t, op.Status().Update(t.Context(), hold.DeepCopy(), client.DryRunAll))
	expectCodexStopPolicyDeny(t, op.Status().Patch(t.Context(), withAck.DeepCopy(), client.MergeFrom(s), client.DryRunAll))
	advance := withAck.DeepCopy()
	advance.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	advance.Status.CodexRemoteStop.RecoveryHoldRescueAttempted = new(false)
	expectCodexStopPolicyDeny(t, op.Status().Update(t.Context(), advance, client.DryRunAll))

	// The root endpoint discards status updates in its storage strategy.
	// Even a successful main-resource write must leave the ACK absent.
	for _, write := range []func(*v1alpha1.AgentSession) error{
		func(a *v1alpha1.AgentSession) error { return op.Update(t.Context(), a) },
		func(a *v1alpha1.AgentSession) error { return op.Patch(t.Context(), a, client.MergeFrom(s)) },
	} {
		if err := write(withAck.DeepCopy()); err != nil && !codexStopPolicyDenied(err) {
			t.Fatal(err)
		}
		s = session(t, s.Name)
		withAck.ResourceVersion = s.ResourceVersion
		if s.Status.CodexRemoteStop.RecoveryAck != nil {
			t.Fatal("the operator added an acknowledgement through the main resource")
		}
	}
}

func TestCodexStopMatchConditionErrorStallsSessionUpdatesSafely(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.refuseStop()
	f.endStopPod()
	f.readyNode()
	f.stopNodeLease(nil)
	s := session(t, f.s.Name)
	outside := newSession(t, func(s *v1alpha1.AgentSession) { s.Namespace = systemNS })
	p, b := readCodexStopPolicy(t)
	realMatch, realValidation := p.Spec.MatchConditions[1].Expression, p.Spec.Validations[0].Expression
	const evalError = "int(object.metadata.name) == 1"
	p.Spec.Validations[0].Expression = evalError
	installCodexStopPolicy(t, p, b, s)
	op := codexStopPolicyAs(t, codexStopPolicyOperator)
	f.writer.Client = op
	recover := func() error { _, err := f.reconcileError(); return err }
	awaitCodexStopPolicy(t, func() error {
		next := s.DeepCopy()
		next.Status.CodexRemoteStop.LastAttemptAt = metav1.NewTime(f.now.Add(time.Second))
		return op.Status().Update(t.Context(), next, client.DryRunAll)
	}, codexStopPolicyDenied)
	expectCodexStopPolicyDeny(t, recover())
	unrelated := s.DeepCopy()
	unrelated.Status.PendingReason = "heartbeat skips an error in validation"
	if err := op.Status().Update(t.Context(), unrelated); err != nil {
		t.Fatal(err)
	}
	p.Spec.Validations[0].Expression = realValidation
	p.Spec.MatchConditions[1].Expression = evalError
	if err := k8s.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	heartbeat := func(c client.Client, s *v1alpha1.AgentSession) error {
		next := s.DeepCopy()
		next.Status.PendingReason = "unrelated heartbeat"
		return c.Status().Update(t.Context(), next, client.DryRunAll)
	}
	agent := codexStopPolicyAs(t, "system:serviceaccount:dev-agents:dev-env-agent")
	awaitCodexStopPolicy(t, func() error { return heartbeat(agent, unrelated) }, codexStopPolicyDenied)
	expectCodexStopPolicyDeny(t, heartbeat(op, unrelated))
	for _, mode := range []v1alpha1.OperatingMode{v1alpha1.OperatingModeSuspended, v1alpha1.OperatingModeRunning} {
		next := unrelated.DeepCopy()
		next.Spec.OperatingMode = mode
		expectCodexStopPolicyDeny(t, op.Update(t.Context(), next, client.DryRunAll))
	}
	expectCodexStopPolicyDeny(t, recover())
	if err := heartbeat(agent, outside); err != nil {
		t.Fatalf("other namespace was not skipped on match failure: %v", err)
	}
	if got := session(t, f.s.Name); got.Status.CodexRemoteStop.Terminated != nil ||
		f.writes("delete *v1.Pod ") != 0 || f.writes("create *v1.Pod ") != 1 ||
		waitPod(t, f.s.Name).UID != f.pod.UID || waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("failed policy advanced a stopped writer or its recovery: %+v", got.Status)
	}
	p.Spec.MatchConditions[1].Expression = realMatch
	if err := k8s.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	awaitCodexStopPolicy(t, func() error { return heartbeat(agent, unrelated) }, func(err error) bool { return err == nil })
	if err := recover(); err != nil {
		t.Fatal(err)
	}
	if got := session(t, f.s.Name); !codexStopTerminationMatches(got.Status.CodexRemoteStop) ||
		got.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRecoveryRequired ||
		f.writes("delete *v1.Pod ") != 0 {
		t.Fatalf("repair did not restore verified evidence first: %+v", got.Status)
	}
}
