package apiserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/testenv"
	portalsession "github.com/thaynes43/dev-env/web/portal/session"
)

func TestEnvtestResourceSizingHeartbeatAndViews(t *testing.T) {
	l := startLiveWith(t, func(s *Server) { s.Policy.PortalReaderEnabled = true })
	s, pod := createResourceSizingExecutor(t, l)
	portalToken := resourcePortalToken(t, l)
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	l.waitSession(t, s.Name, human, "resource test session", func(s apiv1.Session) bool { return s.Phase == "Running" })
	startedAt := pod.Status.ContainerStatuses[0].State.Running.StartedAt.Truncate(time.Second)
	if wait := time.Until(startedAt.Add(time.Second)); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}

	proofDir := os.Getenv("OP1547_PROOF_DIR")
	now := time.Now().UTC()
	beat := protocol.Status{Session: s.Name, Boot: protocol.BootReady, Agent: protocol.AgentState{State: protocol.AgentBusy}, ObservedAt: now}
	beat.SessionMemory, beat.HomeHeadroom = fixtureResourceReadings(now)
	if proofDir != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		beat.SessionMemory = agentd.SampleSessionMemory(now)
		beat.HomeHeadroom = agentd.SampleHomeHeadroom(home, now)
		if beat.SessionMemory == nil || beat.HomeHeadroom == nil || beat.HomeHeadroom.Bytes == nil || beat.HomeHeadroom.Inodes == nil {
			t.Fatal("the current pod did not supply finite cgroup and HOME readings")
		}
	}
	sendResourceSizingHeartbeat(t, l, pod, beat)

	query := "?resize=v1"
	detail := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+query, human, nil, http.StatusOK))
	sizing := detail.ResourceSizing
	if sizing == nil || sizing.Requested == nil || sizing.Requested.MemoryLimit != "8Gi" ||
		sizing.Configured == nil || sizing.Configured.Compute.MemoryLimit != "24Gi" ||
		sizing.Actual == nil || sizing.Actual.Compute == nil || sizing.Actual.Compute.MemoryLimit != "12Gi" ||
		sizing.Actual.Memory == nil || sizing.Actual.Memory.WorkingSetBytes != beat.SessionMemory.CurrentBytes ||
		sizing.Actual.Memory.LimitBytes != beat.SessionMemory.LimitBytes || sizing.Actual.Home == nil ||
		sizing.Actual.Home.Bytes == nil || sizing.Actual.Home.Bytes.Total != int64(beat.HomeHeadroom.Bytes.Total) ||
		sizing.Actual.Home.Bytes.Available != int64(beat.HomeHeadroom.Bytes.Available) || sizing.Actual.Home.Inodes == nil ||
		sizing.Actual.Home.Inodes.Total != int64(beat.HomeHeadroom.Inodes.Total) || sizing.Actual.Home.Inodes.Available != int64(beat.HomeHeadroom.Inodes.Available) {
		t.Fatalf("resource readings did not cross envtest intact: %s", mustJSON(t, sizing))
	}
	want := *sizing
	want.ResizeAdvice = nil
	// Fleet reads the ordinary cache, which can still be between the pod's
	// heartbeat and the watch event. Wait for the exact updated Session.
	l.waitSession(t, s.Name, human, "resource test heartbeat", func(s apiv1.Session) bool {
		return s.AgentStatus != nil && s.AgentStatus.LastHeartbeat != nil
	})
	fleet := unmarshal[apiv1.Fleet](t, l.want(http.MethodGet, apiv1.FleetPath+query, human, nil, http.StatusOK))
	found := false
	for _, row := range fleet.Sessions {
		if row.Name == s.Name {
			found = reflect.DeepEqual(row.ResourceSizing, &want)
			break
		}
	}
	if !found {
		t.Fatal("fleet and show sizing differ")
	}

	portalQuery := url.Values{
		"limit": {"50"}, "view": {apiv1.PortalViewActivity}, apiv1.SessionResizeQuery: {apiv1.SessionResizeV1},
		apiv1.PortalResourceSessionQuery: {string(s.UID)},
	}
	var raw []byte
	found = false
	for i := 0; i < 20 && !found; i++ {
		raw = l.want(http.MethodGet, apiv1.SessionsPath+"?"+portalQuery.Encode(), portalToken, nil, http.StatusOK)
		page := unmarshal[apiv1.PortalSessionPage](t, raw)
		for _, row := range page.Sessions {
			if row.UID == string(s.UID) {
				found = reflect.DeepEqual(row.ResourceSizing, &want)
				break
			}
		}
		if page.NextCursor == "" {
			break
		}
		portalQuery.Set("cursor", page.NextCursor)
	}
	if !found {
		t.Fatal("portal and show sizing differ")
	}
	preview, err := json.Marshal(map[string]any{"version": 1, "now": time.Now().UTC(), "session": s.UID, "body": json.RawMessage(raw)})
	if err != nil {
		t.Fatal(err)
	}
	html, err := portalsession.RenderSessionsFixture(bytes.NewReader(preview))
	if err != nil || !bytes.Contains(html, []byte("Differs from request")) ||
		!bytes.Contains(html, []byte(want.Actual.Memory.InUseText(true))) {
		t.Fatalf("portal sizing failed to render: %v", err)
	}
	if proofDir != "" {
		writeResourceSizingProof(t, proofDir, l, human, s.Name, &beat, &want, html)
	}
}

func TestEnvtestResourceSizingWithPreviousCRD(t *testing.T) {
	raw, err := os.ReadFile("../../config/crd/dev-env.haynesops.com_agentsessions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var old apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	for _, version := range old.Spec.Versions {
		fields := version.Schema.OpenAPIV3Schema.Properties["status"].Properties["agent"].Properties
		delete(fields, "sessionMemory")
		delete(fields, "homeHeadroom")
	}
	env, err := testenv.StartWithCRDs(&old)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	l := startLiveWithConfig(t, env.Config, nil)
	s, pod := createResourceSizingExecutor(t, l)
	beat := status(s.Name)
	beat.SessionMemory, beat.HomeHeadroom = fixtureResourceReadings(time.Now().UTC())
	sendResourceSizingHeartbeat(t, l, pod, beat)
	if err := l.k8s.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	agent := s.Status.Agent
	if agent == nil || agent.LastHeartbeat == nil || agent.PodUID != string(pod.UID) || agent.SessionMemory != nil || agent.HomeHeadroom != nil {
		t.Fatalf("old CRD dropped liveness or did not prune the new readings: %+v", agent)
	}
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	view := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", human, nil, http.StatusOK))
	if view.ResourceSizing == nil {
		t.Fatal("opted-in show omitted sizing")
	}
	if a := view.ResourceSizing.Actual; a == nil || a.Compute == nil || a.Memory != nil || a.Home != nil {
		t.Fatalf("old CRD presents pruned readings as known: %+v", a)
	}
}

func TestEnvtestSessionTmpWithPreviousCRD(t *testing.T) {
	raw, err := os.ReadFile("../../config/crd/dev-env.haynesops.com_agentsessions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var old apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	for _, version := range old.Spec.Versions {
		fields := version.Schema.OpenAPIV3Schema.Properties["status"].Properties["agent"].Properties
		delete(fields, "sessionTmp")
	}
	env, err := testenv.StartWithCRDs(&old)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	l := startLiveWithConfig(t, env.Config, nil)
	s, pod := createResourceSizingExecutor(t, l)
	beat := status(s.Name)
	beat.SessionMemory, beat.HomeHeadroom = fixtureResourceReadings(time.Now().UTC())
	beat.SessionTmp = &protocol.SessionTmp{UsedBytes: 1 << 30, LimitBytes: 8 << 30, Complete: true, ObservedAt: time.Now().UTC()}
	sendResourceSizingHeartbeat(t, l, pod, beat)
	if err := l.k8s.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	agent := s.Status.Agent
	if agent == nil || agent.LastHeartbeat == nil || agent.PodUID != string(pod.UID) || agent.SessionMemory == nil || agent.HomeHeadroom == nil || agent.SessionTmp != nil {
		t.Fatalf("old CRD dropped liveness or did not prune the new readings: %+v", agent)
	}
}

func createResourceSizingExecutor(t *testing.T, l *live) (*v1alpha1.AgentSession, *corev1.Pod) {
	t.Helper()
	ctx := t.Context()
	s, pod, claim := sizingObjects(time.Now().UTC())
	podStatus, claimStatus := pod.Status, claim.Status
	s.Status.Agent = nil
	s.UID, pod.UID, claim.UID = "", "", ""
	if err := l.k8s.Create(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase, s.Status.NodeName = v1alpha1.PhaseRunning, "fixture-node"
	if err := l.k8s.Status().Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	claim.OwnerReferences = []metav1.OwnerReference{fleetOwner(s)}
	claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	if err := l.k8s.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	claim.Status = claimStatus
	if err := l.k8s.Status().Update(ctx, claim); err != nil {
		t.Fatal(err)
	}
	pod.OwnerReferences = []metav1.OwnerReference{fleetOwner(s)}
	if err := l.k8s.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	podStatus.ContainerStatuses[0].State.Running.StartedAt = metav1.Now()
	pod.Status = podStatus
	if err := l.k8s.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	return s, pod
}

func fixtureResourceReadings(now time.Time) (*protocol.CodexHostMemory, *protocol.HomeHeadroom) {
	return &protocol.CodexHostMemory{CurrentBytes: 2 << 30, LimitBytes: 4 << 30, ObservedAt: now}, &protocol.HomeHeadroom{
		Version: protocol.HomeHeadroomVersion, State: protocol.HeadroomOK, ObservedAt: now,
		Bytes:  &protocol.HeadroomFigure{State: protocol.HeadroomOK, Total: 20 << 30, Available: 15 << 30},
		Inodes: &protocol.HeadroomFigure{State: protocol.HeadroomOK, Total: 1310720, Available: 1000000},
	}
}

func sendResourceSizingHeartbeat(t *testing.T, l *live, pod *corev1.Pod, beat protocol.Status) {
	t.Helper()
	token := l.token(pod.Namespace+"/"+pod.Spec.ServiceAccountName, []string{apiv1.TokenAudience}, pod)
	tokenPath := filepath.Join(t.TempDir(), "agent-token")
	if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	heartbeat, err := agentd.NewHeartbeatClient(agentd.Settings{APIURL: l.base, APICAFile: l.caFile, APITokenFile: tokenPath}, pod.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := heartbeat.Send(t.Context(), beat); err != nil {
		t.Fatal(err)
	}
}

func resourcePortalToken(t *testing.T, l *live) string {
	t.Helper()
	ctx := t.Context()
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: portalReaderAccount, Namespace: portalReaderNamespace}}
	if err := l.k8s.Create(ctx, account); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "resource-sizing-portal", Namespace: portalReaderNamespace},
		Spec:       corev1.PodSpec{ServiceAccountName: account.Name, Containers: []corev1.Container{{Name: "portal", Image: "fixture"}}},
	}
	if err := l.k8s.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	return l.token(portalReaderRef, []string{apiv1.TokenAudience}, pod)
}
