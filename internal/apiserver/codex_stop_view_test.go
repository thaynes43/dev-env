package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestCodexStopRecordsPreserveStrictSessionViewsAndHeartbeat(t *testing.T) {
	f := newFixture(t)
	const name = "codex-stop-view"
	token := f.sessionPod(name, "full", 0)
	ctx := t.Context()
	var s v1alpha1.AgentSession
	if err := f.c.Get(ctx, client.ObjectKey{Namespace: sessionNS, Name: name}, &s); err != nil {
		t.Fatal(err)
	}
	s.Spec.Agent, s.Spec.Mode = v1alpha1.AgentCodex, v1alpha1.ModeRemote
	s.Spec.Model, s.Spec.Prompt = "gpt-6.1-sol", ""
	if err := f.c.Update(ctx, &s); err != nil {
		t.Fatal(err)
	}

	get := func(path string, usage bool) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tokHuman)
		if usage {
			req.Header.Set(apiv1.UsageCaptureHeader, apiv1.UsageCaptureDirectV1)
		}
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}

	detail := apiv1.SessionPath(name)
	showBefore := get(detail, false)
	usageBefore := get(detail, true)
	listBefore := get(apiv1.SessionsPath, false)

	now := metav1.NewTime(f.now)
	image := "example.com/dev/agent@sha256:" + strings.Repeat("a", 64)
	capability := &v1alpha1.CodexRemoteStopCapability{
		Version: 1, SessionUID: string(s.UID), PodUID: "pod-uid", HomeClaimName: "home-" + name,
		HomeClaimUID: "home-uid", NodeName: "node", NodeUID: "node-uid", AgentVersion: "dev",
		ImageID: image, ImageDigest: image, VerifiedAt: now,
	}
	operation := &v1alpha1.CodexRemoteStopStatus{
		Version: 1, OperationID: "4c3eeaa1-3c42-4440-918f-b16cee651f57", SessionUID: string(s.UID),
		PodUID: "pod-uid", HomeClaimName: "home-" + name, HomeClaimUID: "home-uid",
		NodeName: "node", NodeUID: "node-uid", PodRole: v1alpha1.CodexRemoteStopExecutor,
		RecoveryImageDigest: image, StartedAt: now, LastAttemptAt: now, Phase: v1alpha1.CodexRemoteStopPending,
	}
	s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop = capability.DeepCopy(), operation.DeepCopy()
	if err := f.c.Status().Update(ctx, &s); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		usage      bool
		before     []byte
	}{
		{"show", detail, false, showBefore},
		{"usage export", detail, true, usageBefore},
		{"list", apiv1.SessionsPath, false, listBefore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strict := func(body []byte) apiv1.Session {
				t.Helper()
				var got apiv1.Session
				dec := json.NewDecoder(bytes.NewReader(body))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&got); err != nil || dec.Decode(new(any)) != io.EOF || got.Name != name || got.UID != string(s.UID) {
					t.Fatalf("strict session decode failed: %v", err)
				}
				return got
			}
			before, after := tc.before, get(tc.path, tc.usage)
			if tc.path == apiv1.SessionsPath {
				before = unmarshal[struct{ Sessions []json.RawMessage }](t, before).Sessions[0]
				after = unmarshal[struct{ Sessions []json.RawMessage }](t, after).Sessions[0]
			}
			// Freeze the 2b9a2dc4 keys for this fixture, including the usage
			// export variant. A strict old client expects this shape.
			keys := slices.Sorted(maps.Keys(unmarshal[map[string]json.RawMessage](t, before)))
			want := []string{"agent", "createdAt", "mode", "model", "name", "parent", "phase", "repo", "uid"}
			if tc.usage {
				want = append(want, "capturedUsage")
				slices.Sort(want)
			}
			if !slices.Equal(keys, want) || strict(before).CodexStopWaiting() {
				t.Fatalf("no-operation keys %v, want %v", keys, want)
			}
			got := strict(after)
			if !got.CodexStopWaiting() || got.Phase != "Pending" || !strings.HasPrefix(got.Pending, "Resume is waiting.") ||
				!strings.Contains(string(after), `"type":"PodReady","status":"False"`) {
				t.Fatalf("active stop not projected: %s", after)
			}
			keys = slices.Sorted(maps.Keys(unmarshal[map[string]json.RawMessage](t, after)))
			want = append(want, "conditions", "pending")
			slices.Sort(want)
			if !slices.Equal(keys, want) {
				t.Fatalf("operation keys %v, want %v", keys, want)
			}
		})
	}

	// A stale kubelet observation cannot escape either resume response.
	s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := f.c.Update(ctx, &s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase = v1alpha1.PhaseRunning
	s.Status.Conditions = []metav1.Condition{{Type: "PodReady", Status: metav1.ConditionTrue, Reason: "PodReady", Message: "stale kubelet readiness"}}
	if err := f.c.Status().Update(ctx, &s); err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{http.StatusAccepted, http.StatusOK, http.StatusOK} {
		w := f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil)
		if w.Code != code {
			t.Fatalf("resume: %d want %d: %s", w.Code, code, w.Body)
		}
		v := unmarshal[apiv1.Session](t, w.Body.Bytes())
		if v.OperatingMode != "Running" || v.Phase != "Pending" || !v.CodexStopWaiting() || !strings.HasPrefix(v.Pending, "Resume is waiting.") ||
			strings.Contains(w.Body.String(), "stale kubelet readiness") {
			t.Fatalf("resume: %s", w.Body)
		}
	}
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(&s), &s); err != nil || !apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, operation) {
		t.Fatalf("resume changed operation: %v", err)
	}

	// The same API server can accept new heartbeat fields while ignoring any
	// attempted edits to the operator-owned fields, including explicit null.
	hb := map[string]any{
		"session":                   name,
		"agent":                     map[string]any{"state": protocol.AgentIdle},
		"codexRemoteStop":           map[string]any{"operationID": "different"},
		"codexRemoteStopCapability": nil,
	}
	w := f.do(http.MethodPost, protocol.HeartbeatPath(name), token, hb)
	if w.Code != http.StatusNoContent && w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body)
	}
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(&s), &s); err != nil {
		t.Fatal(err)
	}
	if s.Status.Agent == nil || s.Status.Agent.Status != protocol.AgentIdle ||
		!apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStopCapability, capability) || !apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, operation) {
		t.Fatalf("heartbeat did not preserve operator-owned records: %+v", s.Status)
	}
}

func TestEnvtestCodexStopResumeReportsCompletedOperation(t *testing.T) {
	l := startLive(t)
	ctx := t.Context()
	const name = "codex-stop-resume-complete"
	const operationID = "4c3eeaa1-3c42-4440-918f-b16cee651f57"
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: sessionNS, Name: name},
		Spec: v1alpha1.AgentSessionSpec{
			Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote, Model: "gpt-6.1-sol", Repo: "dev-env",
			OperatingMode: v1alpha1.OperatingModeSuspended, Parent: humanSA,
		},
	}
	if err := l.k8s.Create(ctx, s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.IgnoreNotFound(l.k8s.Delete(context.WithoutCancel(ctx), s, client.Preconditions{UID: &s.UID})); err != nil {
			t.Errorf("clean up Codex stop Session: %v", err)
		}
	})
	now := metav1.NewTime(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	image := "example.com/dev/agent@sha256:" + strings.Repeat("a", 64)
	capability := &v1alpha1.CodexRemoteStopCapability{
		Version: 1, SessionUID: string(s.UID), PodUID: "pod-uid", HomeClaimName: "home-" + name,
		HomeClaimUID: "home-uid", NodeName: "node", NodeUID: "node-uid", AgentVersion: "dev",
		ImageID: image, ImageDigest: image, VerifiedAt: now,
	}
	s.Status.CodexRemoteStopCapability = capability
	s.Status.CodexRemoteStop = &v1alpha1.CodexRemoteStopStatus{
		Version: capability.Version, OperationID: operationID, SessionUID: capability.SessionUID,
		PodUID: capability.PodUID, HomeClaimName: capability.HomeClaimName, HomeClaimUID: capability.HomeClaimUID,
		NodeName: capability.NodeName, NodeUID: capability.NodeUID, PodRole: v1alpha1.CodexRemoteStopExecutor,
		RecoveryImageDigest: image, StartedAt: now, LastAttemptAt: now, Phase: v1alpha1.CodexRemoteStopPending,
	}
	if err := l.k8s.Status().Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	resume := func(code int, status, reason string) {
		t.Helper()
		b := l.want(http.MethodPost, apiv1.SessionResumePath(name), human, nil, code)
		got := unmarshal[apiv1.Session](t, b)
		want := apiv1.Condition{Type: "CodexStopWaiting", Status: status, Reason: reason, Message: operationID}
		conditions := slices.DeleteFunc(slices.Clone(got.Conditions), func(c apiv1.Condition) bool { return c.Type != want.Type })
		if got.UID != capability.SessionUID || !slices.Equal(conditions, []apiv1.Condition{want}) {
			t.Fatalf("resume returned %s, want Session %s and condition %+v", b, capability.SessionUID, want)
		}
	}
	resume(http.StatusAccepted, "True", "Active")
	if err := l.k8s.Get(ctx, client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	op := s.Status.CodexRemoteStop
	op.Phase = v1alpha1.CodexRemoteStopRemovalCommitted
	op.Receipt = &v1alpha1.CodexRemoteStopReceipt{Version: op.Version, OperationID: op.OperationID, SessionUID: op.SessionUID, PodUID: op.PodUID}
	op.Rescue = &v1alpha1.CodexRemoteStopRescue{PodUID: op.PodUID, Generation: s.Generation, Stamp: "fixture-rescue", Result: string(v1alpha1.RescueVerified)}
	op.RemovalCommittedAt = &now
	s.Status.Rescue = &v1alpha1.RescueStatus{PodUID: op.PodUID, Generation: op.Rescue.Generation, Stamp: op.Rescue.Stamp, Result: v1alpha1.RescueVerified, At: &now}
	if err := l.k8s.Status().Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	resume(http.StatusOK, "True", "Active")
	s.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopComplete
	if err := l.k8s.Status().Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	resume(http.StatusOK, "False", "Complete")
}
