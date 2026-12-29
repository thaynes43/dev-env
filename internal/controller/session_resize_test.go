package controller

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/taskbudget"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestResizeRefusesFixedSessionTypes(t *testing.T) {
	const fixed = "This session has a fixed launch or preservation contract and cannot be resized."
	const removed = "Resize requires a retained session that is neither being reaped nor archived."
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.AgentSession)
		want   string
	}{
		{"summoned", func(s *v1alpha1.AgentSession) { s.Spec.Caller = "caller-policy" }, fixed},
		{"workspace", func(s *v1alpha1.AgentSession) { s.Spec.Workspace = &v1alpha1.WorkspaceSpec{} }, fixed},
		{"canary", func(s *v1alpha1.AgentSession) { s.Spec.ProjectCanary = &v1alpha1.ProjectCanaryBinding{} }, fixed},
		{"pilot", func(s *v1alpha1.AgentSession) { s.Spec.PrivatePilot = &v1alpha1.PrivatePilotBinding{} }, fixed},
		{"task budget", func(s *v1alpha1.AgentSession) { s.Annotations = map[string]string{taskbudget.UIDAnnotation: "budget"} }, fixed},
		{"Codex stop", func(s *v1alpha1.AgentSession) {
			s.Spec.Agent, s.Spec.Mode = v1alpha1.AgentCodex, v1alpha1.ModeRemote
			s.Status.CodexRemoteStop = &v1alpha1.CodexRemoteStopStatus{Phase: v1alpha1.CodexRemoteStopPending}
		}, "Wait for the current stop operation to finish before resizing the session."},
		{"private stop", func(s *v1alpha1.AgentSession) {
			s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{StopRequest: &v1alpha1.PrivateExecutorStopRequestStatus{}}
		}, "A private HOME stop or expiry is already recorded for this session."},
		{"failed rescue", func(s *v1alpha1.AgentSession) {
			s.Status.Rescue = &v1alpha1.RescueStatus{Result: v1alpha1.RescueFailed, Generation: s.Generation, NotificationKey: "incident"}
		}, "Resolve the current rescue incident before resizing the session."},
		{"reap", func(s *v1alpha1.AgentSession) { s.DeletionTimestamp = ptr.To(metav1.Now()) }, removed},
		{"archive", func(s *v1alpha1.AgentSession) { s.Status.ArchivedAt = ptr.To(metav1.Now()) }, removed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := pendingHomeResize()
			tc.change(s)
			if got := ResizeWindowRefusal(s); got != tc.want {
				t.Fatalf("refusal %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReconcileHomeResizeChecksLivePrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name, request, maximum, reason string
		mutate                         func(*v1alpha1.AgentSession)
		livePod                        bool
	}{
		{name: "operating mode", request: "20Gi", maximum: "40Gi", reason: SuspendBeforeResizing, mutate: func(s *v1alpha1.AgentSession) { s.Spec.OperatingMode = v1alpha1.OperatingModeRunning }},
		{name: "observed phase", request: "20Gi", maximum: "40Gi", reason: SuspendBeforeResizing, mutate: func(s *v1alpha1.AgentSession) { s.Status.Phase = v1alpha1.PhaseRunning }},
		{name: "recorded pod", request: "20Gi", maximum: "40Gi", reason: SuspendBeforeResizing, mutate: func(s *v1alpha1.AgentSession) { s.Status.PodName = s.Name }},
		{name: "live pod", request: "20Gi", maximum: "40Gi", reason: SuspendBeforeResizing, livePod: true},
		{name: "pending claim mismatch", request: "20Gi", maximum: "40Gi", reason: "The original HOME claim changed before expansion.", mutate: func(s *v1alpha1.AgentSession) {
			// Bypass schema validation to exercise the independent pending UID check.
			s.Spec.SizeResize = &v1alpha1.SessionSizeResize{HomeUID: s.Spec.HomeResize.ClaimUID}
			s.Spec.HomeResize.ClaimUID = "different-pending-claim"
		}},
		{name: "changed storage", request: "30Gi", maximum: "40Gi", reason: "The HOME storage request changed before expansion."},
		{name: "overtaken by a larger request", request: "50Gi", maximum: "40Gi"},
		{name: "maximum unset", request: "20Gi", reason: "HOME growth is not enabled."},
		{name: "maximum lower than pending", request: "20Gi", maximum: "39Gi", reason: "The requested HOME size exceeds the configured maximum."},
		{name: "target equals maximum", request: "20Gi", maximum: "40Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, claim := pendingHomeResize()
			if tc.mutate != nil {
				tc.mutate(s)
			}
			claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(tc.request)
			cm := homeResizeTemplates(t, tc.maximum)
			objects := []client.Object{s, claim, cm}
			if tc.livePod {
				objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace}})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			r := &Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm)}
			ctx := context.Background()
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
				t.Fatal(err)
			}
			wantState, wantStorage := v1alpha1.HomeResizeRefused, tc.request
			if tc.reason == "" {
				wantState = v1alpha1.HomeResizeRequested
				if tc.request == "20Gi" {
					wantStorage = "40Gi"
				}
			}
			checkHomeResize(t, c, s, claim, wantState, tc.reason, wantStorage)
		})
	}
}

func TestReconcileHomeResizeRetriesOriginalHomeRead(t *testing.T) {
	s, claim, volume, _ := originalFixture()
	setPendingHomeResize(s, claim)
	transient := errors.New("temporary volume read failure")
	readErr := transient
	cm := homeResizeTemplates(t, "40Gi")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, claim, volume, cm).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.PersistentVolume); ok && readErr != nil {
				return readErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizePending, "The original HOME binding could not be read.", "20Gi")
	readErr = nil
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRequested, "", "40Gi")
}

func TestReconcileHomeResizeRecoversUnrecordedPatch(t *testing.T) {
	s, claim := pendingHomeResize()
	writeErr := errors.New("temporary failure recording the result")
	recordErr := writeErr
	pvcPatches := 0
	cm := homeResizeTemplates(t, "40Gi")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, claim, cm).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			switch obj.(type) {
			case *corev1.PersistentVolumeClaim:
				pvcPatches++
			case *v1alpha1.AgentSession:
				if recordErr != nil {
					return recordErr
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
	if _, err := r.Reconcile(context.Background(), req); !errors.Is(err, writeErr) {
		t.Fatalf("reconcile error %v, want %v", err, writeErr)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizePending, "", "40Gi")
	recordErr = nil
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRequested, "", "40Gi")
	if pvcPatches != 1 {
		t.Fatalf("patched the claim %d times, want 1", pvcPatches)
	}
}

func pendingHomeResize() (*v1alpha1.AgentSession, *corev1.PersistentVolumeClaim) {
	s := taskSession()
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: HomeClaimName(s.Name), Namespace: s.Namespace, UID: "retained-home",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "retained-pv"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	setPendingHomeResize(s, claim)
	return s, claim
}

func setPendingHomeResize(s *v1alpha1.AgentSession, claim *corev1.PersistentVolumeClaim) {
	if claim.Spec.Resources.Requests == nil {
		claim.Spec.Resources.Requests = corev1.ResourceList{}
	}
	s.Spec.OperatingMode, s.Status.Phase = v1alpha1.OperatingModeSuspended, v1alpha1.PhaseSuspended
	s.Spec.HomeResize = &v1alpha1.SessionHomeResize{
		ClaimUID: string(claim.UID), Previous: "20Gi", Storage: "40Gi", State: v1alpha1.HomeResizePending, At: metav1.Now(),
	}
	claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("20Gi")
}

func checkHomeResize(t *testing.T, c client.Reader, s *v1alpha1.AgentSession, claim *corev1.PersistentVolumeClaim, state v1alpha1.SessionHomeResizeState, reason, storage string) {
	t.Helper()
	ctx := context.Background()
	var saved v1alpha1.AgentSession
	var current corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKeyFromObject(s), &saved); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(claim), &current); err != nil {
		t.Fatal(err)
	}
	record := saved.Spec.HomeResize
	if record == nil || record.State != state || record.Reason != reason {
		t.Errorf("HOME record %+v, want state %s and reason %q", record, state, reason)
	}
	if got := current.Spec.Resources.Requests.Storage().String(); got != storage {
		t.Errorf("HOME requested storage %s, want %s", got, storage)
	}
}

func homeResizeTemplates(t *testing.T, maximum string) *corev1.ConfigMap {
	t.Helper()
	doc, err := os.ReadFile("../templates/testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if maximum != "" {
		doc = append(doc, []byte("\nresourceCeilings: {home: "+maximum+"}\n")...)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "home-resize-fixture"},
		Data:       map[string]string{templates.Key: string(doc)},
	}
}

func TestHomeResizeTimeoutUsesFreshClaim(t *testing.T) {
	for _, tc := range []struct {
		name, reason, request string
		state                 v1alpha1.SessionHomeResizeState
		unreadable, absent    bool
	}{
		{"old at deadline", homeResizeTimedOut, "20Gi", v1alpha1.HomeResizeRefused, false, false},
		{"committed at deadline with ceiling removed", "", "40Gi", v1alpha1.HomeResizeRequested, false, false},
		{"claim read unavailable", homeResizeClaimUnread, "20Gi", v1alpha1.HomeResizePending, true, false},
		{"claim absent", ResizeHomeUnavailable, "20Gi", v1alpha1.HomeResizeRefused, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, claim := pendingHomeResize()
			now := time.Now().UTC().Truncate(time.Second)
			s.Spec.HomeResize.At = metav1.NewTime(now.Add(-homeResizeTimeout))
			claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(tc.request)
			cm := homeResizeTemplates(t, "")
			denyRead := tc.unreadable
			objects := []client.Object{s, cm}
			if !tc.absent {
				objects = append(objects, claim)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && denyRead {
						return errors.New("synthetic private backend details")
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						t.Fatal("attempted a write after the deadline")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm), Now: func() time.Time { return now }}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			denyRead = false
			if tc.absent {
				var saved v1alpha1.AgentSession
				if err := c.Get(t.Context(), req.NamespacedName, &saved); err != nil ||
					saved.Spec.HomeResize.State != tc.state || saved.Spec.HomeResize.Reason != tc.reason || saved.ResizeHomeUID() != "" {
					t.Fatalf("missing claim blocked the request: %+v, %v", saved.Spec.HomeResize, err)
				}
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), claim); !apierrors.IsNotFound(err) {
					t.Fatalf("missing claim unexpectedly appeared: %v", err)
				}
				return
			}
			checkHomeResize(t, c, s, claim, tc.state, tc.reason, tc.request)
			if tc.unreadable {
				if _, err := r.Reconcile(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRefused, homeResizeTimedOut, tc.request)
			}
		})
	}
}

func TestHomeResizeReadsClaimAfterLostWriteReply(t *testing.T) {
	for _, committed := range []bool{false, true} {
		s, claim := pendingHomeResize()
		cm := homeResizeTemplates(t, "40Gi")
		writes, readsAfterWrite := 0, 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, claim, cm).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && writes != 0 {
					readsAfterWrite++
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					writes++
					if committed {
						if err := c.Patch(ctx, obj, patch, opts...); err != nil {
							t.Fatal(err)
						}
					}
					return errors.New("synthetic lost write reply")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm)}
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
			t.Fatal(err)
		}
		if writes != 1 || readsAfterWrite != 1 {
			t.Fatalf("got %d writes and %d recovery reads", writes, readsAfterWrite)
		}
		if committed {
			checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRequested, "", "40Gi")
		} else {
			checkHomeResize(t, c, s, claim, v1alpha1.HomeResizePending, homeResizePatchUnknown, "20Gi")
		}
	}
}

func TestHomeResizeCoordinationWithArchiveDeadline(t *testing.T) {
	s, claim := pendingHomeResize()
	cm := homeResizeTemplates(t, "40Gi")
	now := time.Now().UTC().Truncate(time.Second)
	s.Spec.HomeResize.At = metav1.NewTime(now)
	s.Status.SuspendedAt = ptr.To(metav1.NewTime(now.Add(-time.Hour)))
	s.Spec.Lifecycle = &v1alpha1.Lifecycle{ArchiveAfter: &metav1.Duration{Duration: time.Hour}}
	s.Status.Rescue = &v1alpha1.RescueStatus{PodUID: "stopped-pod", Result: v1alpha1.RescueVerified}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s, claim, cm).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
				t.Fatal("the due archive must take priority over expansion")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm), Now: func() time.Time { return now }}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRefused, homeResizeExpiryDue, "20Gi")
	var saved v1alpha1.AgentSession
	if err := c.Get(t.Context(), req.NamespacedName, &saved); err != nil || !saved.Status.SuspendedAt.Equal(s.Status.SuspendedAt) {
		t.Fatalf("resize changed the archive timer: %v", err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, &saved); err != nil || saved.Status.ArchivedAt == nil {
		t.Fatalf("normal archival did not proceed: %v %+v", err, saved.Status)
	}
}

func TestHomeResizeYieldsToDueTaskExpiry(t *testing.T) {
	s, claim := pendingHomeResize()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s.Spec.HomeResize.At = metav1.NewTime(now)
	s.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{
		HomeClaim: claim.Name, HomeUID: string(claim.UID),
		LastExecutor:     &v1alpha1.PrivateExecutorStatus{PodUID: "stopped-task"},
		ExecutorTerminal: &v1alpha1.PrivateExecutorTerminalStatus{PodUID: "stopped-task"},
	}
	cm := homeResizeTemplates(t, "40Gi")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, claim, cm).Build()
	r := Reconciler{
		Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm), Now: func() time.Time { return now },
		TaskSessionCleanup: true, PrivateTerminalRecord: true, PrivateExecutorStop: true,
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRefused, homeResizeExpiryDue, "20Gi")
}

func TestHomeResizeChecksLiveSessionVersionBeforePatch(t *testing.T) {
	s, claim := pendingHomeResize()
	cm := homeResizeTemplates(t, "40Gi")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, claim, cm).Build()
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	changed := s.DeepCopy()
	changed.Annotations = map[string]string{"fixture": "new-version"}
	if err := c.Update(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
	r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm), Now: func() time.Time { return s.Spec.HomeResize.At.Time }}
	state, reason := r.applyHomeResize(t.Context(), s)
	if state != v1alpha1.HomeResizePending || reason != "The session changed or could not be read before expansion." {
		t.Errorf("stale version gave %s with reason %q", state, reason)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizePending, "", "20Gi")
}

func TestHomeResizeRechecksDeadlineBeforePatch(t *testing.T) {
	s, claim := pendingHomeResize()
	due := s.Spec.HomeResize.At.Add(homeResizeTimeout)
	now := due.Add(-time.Second)
	cm := homeResizeTemplates(t, "40Gi")
	claimReads := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, claim, cm).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *corev1.PersistentVolumeClaim:
				claimReads++
			case *corev1.ConfigMap:
				now = due
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
				t.Fatal("patched HOME after the deadline elapsed during the template read")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm), Now: func() time.Time { return now }}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	if claimReads != 2 {
		t.Errorf("observed %d claim reads before refusal, want 2", claimReads)
	}
	checkHomeResize(t, c, s, claim, v1alpha1.HomeResizeRefused, homeResizeTimedOut, "20Gi")
}

func TestMissingRecordedHomeArchivesWithRescue(t *testing.T) {
	s, claim := pendingHomeResize()
	s.Finalizers = []string{Finalizer}
	s.Spec.HomeResize.State = v1alpha1.HomeResizeRefused
	s.Status.SuspendedAt = ptr.To(metav1.NewTime(time.Now().Add(-2 * time.Hour)))
	s.Spec.Lifecycle = &v1alpha1.Lifecycle{ArchiveAfter: &metav1.Duration{Duration: time.Hour}}
	s.Status.Rescue = &v1alpha1.RescueStatus{PodUID: "stopped-pod", Result: v1alpha1.RescueVerified}
	cm := homeResizeTemplates(t, "")
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s).WithObjects(s, cm).Build()
	r := Reconciler{Client: c, APIReader: c, Templates: client.ObjectKeyFromObject(cm)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	var saved v1alpha1.AgentSession
	if err := c.Get(t.Context(), req.NamespacedName, &saved); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(saved.Status.Conditions, ConditionPodReady); saved.Status.ArchivedAt == nil || ready == nil || ready.Reason != "Archived" {
		t.Fatalf("missing HOME kept the due session from archiving: %+v", saved.Status)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
		t.Fatalf("archive recreated HOME: %v", err)
	}
	if err := c.Get(t.Context(), req.NamespacedName, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("archive created a pod: %v", err)
	}
}
