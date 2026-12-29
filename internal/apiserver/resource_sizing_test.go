package apiserver

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

const sizingSessionName = "resource-fixture"

func sizingObjects(now time.Time) (*v1alpha1.AgentSession, *corev1.Pod, *corev1.PersistentVolumeClaim) {
	start := metav1.NewTime(now.Add(-time.Hour))
	at := metav1.NewMicroTime(now.Add(-time.Second))
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: sizingSessionName, Namespace: sessionNS, UID: "11111111-1111-1111-1111-111111111111", CreationTimestamp: start},
		Spec:       v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentClaude, Mode: v1alpha1.ModeRemote, Repo: "dev-env", Size: v1alpha1.SizeM, Model: "claude-opus-5-5", Parent: humanSA},
		Status: v1alpha1.AgentSessionStatus{Phase: v1alpha1.PhaseRunning, NodeName: "fixture-node", Agent: &v1alpha1.AgentStatus{
			Status: "busy", LastHeartbeat: &metav1.Time{Time: now}, PodUID: "fixture-pod",
			SessionMemory: &v1alpha1.SessionMemoryStatus{CurrentBytes: 11 << 30, LimitBytes: 12 << 30, ObservedAt: at},
			HomeHeadroom: &v1alpha1.HomeHeadroomStatus{ObservedAt: at,
				Bytes: &v1alpha1.HomeHeadroomFigure{Total: 100, Available: 14}, Inodes: &v1alpha1.HomeHeadroomFigure{Total: 100, Available: 1}},
		}},
	}
	p := fleetPod(s.Name, s.Namespace, s.Status.Agent.PodUID, "250m", fleetOwner(s))
	p.Spec.NodeName = "fixture-node"
	p.Spec.ServiceAccountName = controller.ServiceAccountName
	p.Spec.Containers[0].Image = "fixture"
	p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "home", MountPath: templates.HomePath}}
	p.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse("2Gi")
	p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("24Gi")}
	claimName := controller.HomeClaimName(s.Name)
	capacity := resource.MustParse("16Gi")
	p.Spec.Volumes = []corev1.Volume{
		{Name: "home", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &capacity}}},
	}
	enacted := p.Spec.Containers[0].Resources.DeepCopy()
	enacted.Requests[corev1.ResourceCPU] = resource.MustParse("500m")
	enacted.Limits[corev1.ResourceMemory] = resource.MustParse("12Gi")
	p.Status.Phase = corev1.PodRunning
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "agent", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: start}},
		Resources: enacted, Started: boolPtr(true)}}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: s.Namespace, UID: "fixture-claim", OwnerReferences: []metav1.OwnerReference{fleetOwner(s)}},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "fixture-volume", Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}}},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound, Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}},
	}
	return s, &p, claim
}

func TestResourceSizingShowAndFleetAgree(t *testing.T) {
	now := newFixture(t).now
	s, p, claim := sizingObjects(now)
	f := newFixture(t, s, p, claim)
	show := readSizing(t, f)
	if show.Requested == nil || show.Requested.Preset != "M" || show.Requested.MemoryLimit != "8Gi" || show.Requested.HomeRequest != "20Gi" {
		t.Fatalf("requested = %+v", show.Requested)
	}
	if show.Configured == nil || show.Configured.Compute.MemoryLimit != "24Gi" || show.Configured.TmpLimit != "16Gi" ||
		!slices.Contains(show.Configured.Differences, "memory limit") {
		t.Fatalf("configured = %+v", show.Configured)
	}
	if show.Actual == nil || show.Actual.Compute == nil || show.Actual.Compute.CPURequest != "500m" ||
		show.Actual.Compute.MemoryLimit != "12Gi" || !slices.Contains(show.Actual.Differences, "memory limit") ||
		show.Actual.Memory == nil || !show.Actual.Memory.NearLimit || show.Actual.Home == nil ||
		show.Actual.Home.Bytes.Pressure != apiv1.HomePressureLow || show.Actual.Home.Inodes.Pressure != apiv1.HomePressureCritical {
		t.Fatalf("actual = %+v", show.Actual)
	}
	fleet := decode[apiv1.Fleet](t, f.do(http.MethodGet, apiv1.FleetPath+"?resize=v1", tokHuman, nil))
	show.ResizeAdvice = nil
	if len(fleet.Sessions) != 1 || !reflect.DeepEqual(fleet.Sessions[0].ResourceSizing, show) || fleet.Sessions[0].Resources != nil {
		t.Fatalf("fleet sizing differs: %+v", fleet.Sessions)
	}
}

func TestFleetResourceSizingReadsClaimsOnce(t *testing.T) {
	now := newFixture(t).now
	s, p, claim := sizingObjects(now)
	other := s.DeepCopy()
	other.Name, other.UID = "second-fixture", "second-uid"
	// This same-name claim belongs to the first session and cannot be used by
	// the second one, even though both appear in the same list.
	foreign := claim.DeepCopy()
	foreign.Name, foreign.UID = controller.HomeClaimName(other.Name), "foreign-claim"
	f := newFixture(t, s, p, claim, other, foreign)
	reader := &fleetHomeReader{Reader: f.c}
	f.srv.Live = reader
	read := func() apiv1.Fleet {
		w := f.do(http.MethodGet, apiv1.FleetPath+"?resize=v1", tokHuman, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("fleet answered %d", w.Code)
		}
		return decode[apiv1.Fleet](t, w)
	}
	got := read()
	if len(got.Sessions) != 2 || reader.pvcLists != 1 || reader.pvcGets != 0 || reader.namespace != sessionNS {
		t.Fatalf("fleet claim reads: %+v", reader)
	}
	if a, b := got.Sessions[0].ResourceSizing, got.Sessions[1].ResourceSizing; a == nil || a.HomeClaim == nil ||
		a.Actual == nil || a.Actual.Home == nil || b == nil || b.HomeClaim != nil || b.Requested == nil || b.Requested.HomeRequest != "" {
		t.Fatalf("fleet lost or attached unowned claim evidence: %+v", got.Sessions)
	}
	reader.readErr = context.DeadlineExceeded
	got = read()
	if a := got.Sessions[0].ResourceSizing; a == nil || a.HomeClaim != nil || a.Actual == nil || a.Actual.Home != nil ||
		a.Requested == nil || a.Requested.HomeRequest != "" || a.Requested.MemoryLimit == "" {
		t.Fatalf("unreadable list looked like a new or measured HOME: %+v", a)
	}
}

func TestFleetResourceSizingIsUnavailableWhenPodListTimesOut(t *testing.T) {
	now := newFixture(t).now
	s, pod, claim := sizingObjects(now)
	f := newFixture(t, s, pod, claim)
	f.srv.Live = &podListSpy{Reader: f.c, err: context.DeadlineExceeded}
	w := f.do(http.MethodGet, apiv1.FleetPath+"?resize=v1", tokHuman, nil)
	got := decode[apiv1.Fleet](t, w)
	if w.Code != http.StatusOK || len(got.Sessions) != 1 || got.Sessions[0].Phase != "Running" ||
		got.Sessions[0].ResourceSizing == nil || !got.Sessions[0].ResourceSizing.Unavailable {
		t.Fatalf("unreadable Pods hid the running fleet: %d %s", w.Code, w.Body.String())
	}
}

type fleetHomeReader struct {
	client.Reader
	pvcLists, pvcGets int
	namespace         string
	readErr           error
}

func (r *fleetHomeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
		r.pvcLists++
		r.namespace = (&client.ListOptions{}).ApplyOptions(opts).Namespace
		if r.readErr != nil {
			return r.readErr
		}
	}
	return r.Reader.List(ctx, list, opts...)
}

func (r *fleetHomeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
		r.pvcGets++
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func readSizing(t *testing.T, f *fixture) *apiv1.ResourceSizing {
	t.Helper()
	w := f.do(http.MethodGet, apiv1.SessionPath(sizingSessionName)+"?resize=v1", tokHuman, nil)
	s := decode[apiv1.Session](t, w)
	if w.Code != http.StatusOK || s.ResourceSizing == nil || s.Size != "M" {
		t.Fatalf("show sizing failed: %d %+v", w.Code, s.ResourceSizing)
	}
	return s.ResourceSizing
}

func TestResourceSizingDoubtfulEvidence(t *testing.T) {
	type edit func(*v1alpha1.AgentSession, *corev1.Pod, *corev1.PersistentVolumeClaim)
	for _, tc := range []struct {
		name                          string
		change                        edit
		configured, actual, mem, home bool
	}{
		{"no sample", func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			s.Status.Agent.SessionMemory, s.Status.Agent.HomeHeadroom = nil, nil
		}, true, true, false, false},
		{"expired samples", changeSampleTime(-3*time.Minute - time.Second), true, true, false, false},
		{"freshness boundary", changeSampleTime(-3 * time.Minute), true, true, true, true},
		{"reader clock behind", changeSampleTime(sessionAllowanceSkew - time.Millisecond), true, true, true, true},
		{"future samples outside skew", changeSampleTime(sessionAllowanceSkew + time.Millisecond), true, true, false, false},
		{"another pod", func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			s.Status.Agent.PodUID = "other-pod"
		}, true, true, false, false},
		{"before container restart", func(s *v1alpha1.AgentSession, p *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			p.Status.ContainerStatuses[0].State.Running.StartedAt = *s.Status.Agent.LastHeartbeat
			p.Status.ContainerStatuses[0].RestartCount = 1
		}, true, true, false, false},
		{"same second as container restart", func(s *v1alpha1.AgentSession, p *corev1.Pod, claim *corev1.PersistentVolumeClaim) {
			started := s.Status.Agent.LastHeartbeat.Add(-time.Second)
			p.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(started)
			p.Status.ContainerStatuses[0].RestartCount = 1
			changeSampleTime(-750*time.Millisecond)(s, p, claim)
		}, true, true, false, false},
		{"next second after container restart", func(s *v1alpha1.AgentSession, p *corev1.Pod, claim *corev1.PersistentVolumeClaim) {
			started := s.Status.Agent.LastHeartbeat.Add(-time.Second)
			p.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(started)
			p.Status.ContainerStatuses[0].RestartCount = 1
			changeSampleTime(0)(s, p, claim)
		}, true, true, true, true},
		{"unlimited cgroup", func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			s.Status.Agent.SessionMemory.LimitBytes = 0
		}, true, true, false, true},
		{"negative memory", func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			s.Status.Agent.SessionMemory.CurrentBytes = -1
		}, true, true, false, true},
		{"huge memory", func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			s.Status.Agent.SessionMemory.CurrentBytes = v1alpha1.MaxSessionResourceReading + 1
		}, true, true, false, true},
		{"HOME timeout", func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			s.Status.Agent.HomeHeadroom = nil
		}, true, true, true, false},
		{"pod gone", func(_ *v1alpha1.AgentSession, p *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			p.Name = "unrelated-fixture"
		}, false, false, false, false},
		{"pod replaced", func(s *v1alpha1.AgentSession, p *corev1.Pod, c *corev1.PersistentVolumeClaim) {
			s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{SessionUID: string(s.UID), HomeUID: string(c.UID), HomeClaim: c.Name,
				LastExecutor: &v1alpha1.PrivateExecutorStatus{PodUID: string(p.UID)}}
			p.UID = "replacement-pod"
		}, false, false, false, false},
		{"claim replaced", func(s *v1alpha1.AgentSession, _ *corev1.Pod, c *corev1.PersistentVolumeClaim) {
			s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{SessionUID: string(s.UID), HomeUID: "before", HomeClaim: c.Name}
		}, true, true, true, false},
		{"pod pending", func(_ *v1alpha1.AgentSession, p *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			p.Status.Phase = corev1.PodPending
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}}
		}, true, false, false, false},
		{"container not started", func(_ *v1alpha1.AgentSession, p *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
			p.Status.ContainerStatuses[0].Started = boolPtr(false)
		}, true, false, false, false},
		{"suspended", func(s *v1alpha1.AgentSession, p *corev1.Pod, c *corev1.PersistentVolumeClaim) {
			s.Status.Phase = v1alpha1.PhaseSuspended
			s.Spec.HomeResize = &v1alpha1.SessionHomeResize{State: v1alpha1.HomeResizePending, Storage: "40Gi", ClaimUID: string(c.UID)}
			p.Name = "unrelated-fixture"
		}, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := newFixture(t).now
			s, pod, claim := sizingObjects(now)
			tc.change(s, pod, claim)
			f := newFixture(t, s, pod, claim)
			size := readSizing(t, f)
			if (size.Configured != nil) != tc.configured || (size.Actual != nil) != tc.actual {
				t.Fatalf("configured %+v, actual %+v", size.Configured, size.Actual)
			}
			if size.Actual != nil && ((size.Actual.Memory != nil) != tc.mem || (size.Actual.Home != nil) != tc.home) {
				t.Fatalf("actual memory %+v, HOME %+v", size.Actual.Memory, size.Actual.Home)
			}
			if tc.name == "suspended" {
				if size.Requested == nil || size.Requested.MemoryLimit != "8Gi" || size.HomeClaim == nil ||
					size.HomeClaim.Capacity != "20Gi" || size.HomeClaim.Request != "20Gi" || size.PendingHome != "40Gi" {
					t.Fatalf("suspended sizing = %+v", size)
				}
				fleet := decode[apiv1.Fleet](t, f.do(http.MethodGet, apiv1.FleetPath+"?resize=v1", tokHuman, nil))
				if len(fleet.Sessions) != 0 || fleet.Phases["Suspended"] != 1 {
					t.Fatalf("fleet phase filter changed: %+v", fleet)
				}
			}
			if tc.name == "pod pending" && size.Configured.Pending != "Unschedulable" {
				t.Fatalf("pending scheduler reason missing: %+v", size.Configured)
			}
		})
	}
}

func changeSampleTime(offset time.Duration) func(*v1alpha1.AgentSession, *corev1.Pod, *corev1.PersistentVolumeClaim) {
	return func(s *v1alpha1.AgentSession, _ *corev1.Pod, _ *corev1.PersistentVolumeClaim) {
		at := metav1.NewMicroTime(s.Status.Agent.LastHeartbeat.Add(offset))
		s.Status.Agent.SessionMemory.ObservedAt = at
		s.Status.Agent.HomeHeadroom.ObservedAt = at
	}
}

func TestPortalResourceSizingIsOptedInAndSelected(t *testing.T) {
	now := newFixture(t).now
	s, pod, claim := sizingObjects(now)
	other := s.DeepCopy()
	other.Name, other.UID = "other-fixture", "other-uid"
	portal := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "portal-fixture", Namespace: sessionNS, UID: "portal-fixture-uid"},
		Spec:       corev1.PodSpec{ServiceAccountName: portalReaderAccount},
	}
	f := newFixture(t, s, pod, claim, other, portal)
	f.srv.Policy.PortalReaderEnabled = true
	id := saIdentity(portalReaderRef)
	id.PodName, id.PodUID = portal.Name, string(portal.UID)
	f.auth["portal-token"] = id
	const base = apiv1.SessionsPath + "?limit=50&view=activity"
	for _, query := range []string{"", "&resize=v1&sessionUID=" + string(s.UID)} {
		w := f.do(http.MethodGet, base+query, "portal-token", nil)
		page := decode[apiv1.PortalSessionPage](t, w)
		if w.Code != http.StatusOK || len(page.Sessions) != 2 {
			t.Fatal("portal read failed", w.Code, w.Body.String())
		}
		for _, row := range page.Sessions {
			if query != "" && row.UID == string(s.UID) {
				show := readSizing(t, f)
				show.ResizeAdvice = nil
				if !reflect.DeepEqual(row.ResourceSizing, show) {
					t.Fatalf("portal projects different evidence: %+v", row.ResourceSizing)
				}
			} else if row.ResourceSizing != nil {
				t.Fatalf("unsolicited sizing for %s", row.Name)
			}
		}
	}
	for _, query := range []string{"&resize=v1", "&sessionUID=fixture", "&resize=v1&sessionUID=bad%2Fuid", "&resize=v2&sessionUID=fixture"} {
		w := f.do(http.MethodGet, base+query, "portal-token", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("unsupported sizing selector answered %d", w.Code)
		}
	}
}

func TestShowResourceResizeAdviceUsesEnabledCeilings(t *testing.T) {
	now := newFixture(t).now
	s, pod, claim := sizingObjects(now)
	class := "fixture-expandable"
	claim.Spec.StorageClassName = &class
	f := newFixture(t, s, pod, claim)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Memory: "20Gi"}
	advice := readSizing(t, f).ResizeAdvice
	if advice == nil || advice.Memory == nil || advice.Memory.Target != "20Gi" ||
		advice.HomeBytes == nil || advice.HomeBytes.Target != "" || advice.HomeBytes.Reason != "HOME growth is disabled." {
		t.Fatalf("capped memory / disabled HOME = %+v", advice)
	}
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Memory: "12Gi", Home: "32Gi"}
	advice = readSizing(t, f).ResizeAdvice
	if advice == nil || advice.Memory == nil || advice.Memory.Target != "" || advice.Memory.Reason == "" ||
		advice.HomeBytes == nil || advice.HomeBytes.Target != "32Gi" {
		t.Fatalf("at memory ceiling / capped HOME = %+v", advice)
	}
}

func TestShowResourceSizingIgnoresCgroupPageRounding(t *testing.T) {
	now := newFixture(t).now
	for _, tc := range []struct {
		limit int64
		drift bool
	}{
		{9999998976, false},
		{9999994880, true},
	} {
		s, pod, claim := sizingObjects(now)
		s.Spec.Resources = &v1alpha1.SessionResources{Memory: "10G"}
		s.Status.Agent.SessionMemory.LimitBytes = tc.limit
		show := readSizing(t, newFixture(t, s, pod, claim))
		if show.Actual == nil || show.Actual.Memory == nil ||
			slices.Contains(show.Actual.Differences, "cgroup memory limit") != tc.drift {
			t.Fatalf("cgroup limit %d, drift %t: %+v", tc.limit, tc.drift, show.Actual)
		}
	}
}

func TestShowResourceSizingKeepsResizeViewReadBudget(t *testing.T) {
	now := newFixture(t).now
	s, pod, claim := sizingObjects(now)
	s.Spec.Resources = &v1alpha1.SessionResources{Memory: "10Gi"}
	f := newFixture(t, s, pod, claim)
	var budget time.Duration
	f.srv.Templates = func(ctx context.Context) (*templates.Templates, error) {
		if deadline, ok := ctx.Deadline(); ok {
			budget = time.Until(deadline)
		}
		return f.tmpl, nil
	}
	v := decode[apiv1.Session](t, f.do(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", tokHuman, nil))
	if budget <= sessionResourceReadTimeout || budget > fleetPodListTimeout || v.RequestedResources == nil {
		t.Fatalf("old resize fields lost their read budget: %s, requested %+v", budget, v.RequestedResources)
	}
}

func TestShowResourceResizeAdviceRespectsFixedContract(t *testing.T) {
	now := newFixture(t).now
	s, pod, claim := sizingObjects(now)
	s.Spec.Caller = "fixture-caller"
	f := newFixture(t, s, pod, claim)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Memory: "20Gi", Home: "40Gi"}
	advice := readSizing(t, f).ResizeAdvice
	refusal := controller.SessionResizeContractRefusal(s)
	if advice == nil || advice.Memory == nil || advice.HomeBytes == nil || refusal == "" ||
		advice.Memory.Target != "" || advice.HomeBytes.Target != "" || advice.Memory.Reason != refusal || advice.HomeBytes.Reason != refusal {
		t.Fatalf("fixed contract has resize advice: %s", mustJSON(t, advice))
	}
}

func TestShowResourceResizeAdviceCapsNewTask(t *testing.T) {
	now := newFixture(t).now
	s, pod, claim := sizingObjects(now)
	s.Spec.Mode = v1alpha1.ModeTask
	f := newFixture(t, s, pod, claim)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Memory: "20Gi", Home: "40Gi"}
	advice := readSizing(t, f).ResizeAdvice
	if advice == nil || advice.Memory == nil || advice.Memory.Target != "20Gi" ||
		advice.HomeBytes == nil || advice.HomeBytes.Target != "" {
		t.Fatalf("current task has resize advice: %s", mustJSON(t, advice))
	}
}
