package apiserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
			body := get(tc.path, tc.usage)
			if !bytes.Equal(body, tc.before) {
				t.Fatalf("stored stop records changed the session wire view: %s", body)
			}
			if tc.path == detail {
				var got apiv1.Session
				dec := json.NewDecoder(bytes.NewReader(body))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&got); err != nil || dec.Decode(new(any)) != io.EOF || got.Name != name || got.UID != string(s.UID) {
					t.Fatalf("strict session decode failed: %v", err)
				}
			}
		})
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
