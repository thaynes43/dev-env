package apiserver

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestEnvtestResizeKeepsSessionAndHomeOnResume(t *testing.T) {
	l, ceilingKey, _ := startLiveResize(t, "home: 40Gi")
	ctx := context.Background()
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	stranger := l.token("upgrade-agent/alert-responder", []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-expandable", true)
	s, home := createResizeSession(t, l, human, class, v1alpha1.SizeM)
	key := client.ObjectKeyFromObject(s)
	resizePath := apiv1.SessionResizePath(s.Name)
	size := apiv1.ResizeSessionRequest{Size: "L"}
	grow := apiv1.ResizeSessionRequest{Home: "40Gi"}
	resumePath := apiv1.SessionResumePath(s.Name)

	t.Run("caller without lifecycle access", func(t *testing.T) {
		l.want(http.MethodPost, resumePath, stranger, nil, http.StatusForbidden)
		l.want(http.MethodPost, resizePath, stranger, size, http.StatusForbidden)
	})

	t.Run("pod present despite suspended status", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace, Labels: map[string]string{v1alpha1.LabelSize: "S"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
			Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName, Containers: []corev1.Container{{Name: "agent", Image: "agent"}}},
		}
		if err := l.k8s.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
		for _, req := range []apiv1.ResizeSessionRequest{size, grow} {
			e := unmarshal[apiv1.ErrorResponse](t, l.want(http.MethodPost, resizePath, human, req, http.StatusConflict))
			if e.Error.Message != controller.SuspendBeforeResizing {
				t.Fatalf("refusal: %+v", e)
			}
		}
		var after corev1.Pod
		if err := l.k8s.Get(ctx, key, &after); err != nil || after.ResourceVersion != pod.ResourceVersion || after.UID != pod.UID {
			t.Fatalf("resize changed the existing pod: %v, %s", err, after.ResourceVersion)
		}

		// Make the different current preset visible only to the new show view.
		path := apiv1.SessionPath(s.Name)
		got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, path+"?resize=v1", human, nil, http.StatusOK))
		if got.Size != "M" || got.PodSize != "S" {
			t.Fatalf("show presets: next=%q current=%q", got.Size, got.PodSize)
		}
		checkLegacyResizeView(t, l, human, path, "M")

		if err := l.k8s.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
	})
	if t.Failed() {
		t.FailNow()
	}

	t.Run("raise compute preserves UID and HOME", func(t *testing.T) {
		result := unmarshal[apiv1.ResizeSessionResult](t, l.want(http.MethodPost, resizePath, human, size, http.StatusOK))
		if result.SessionUID != string(s.UID) || result.Name != s.Name || result.Size != "L" {
			t.Fatalf("resize receipt: %+v", result)
		}
		var saved v1alpha1.AgentSession
		if err := l.k8s.Get(ctx, key, &saved); err != nil {
			t.Fatal(err)
		}
		audit := saved.Spec.SizeResize
		if audit == nil || audit.Previous != "M" || audit.Size != "L" || audit.HomeUID != string(home.UID) || audit.Caller != "human/"+humanSA || audit.At.IsZero() ||
			saved.UID != s.UID || saved.Generation != s.Generation+1 || saved.Spec.Size != "M" {
			t.Fatalf("resize audit=%+v generation=%d creation size=%s", audit, saved.Generation, saved.Spec.Size)
		}
		readResizeClaim(t, l, home, "20Gi")
		l.want(http.MethodPost, resizePath, human, apiv1.ResizeSessionRequest{Size: "S"}, http.StatusConflict)
		l.want(http.MethodPost, resizePath, human, size, http.StatusOK)
	})
	if t.Failed() {
		t.FailNow()
	}

	r := &controller.Reconciler{
		Client: l.k8s, APIReader: l.k8s, SessionNamespace: sessionNS,
		Templates: ceilingKey,
	}
	t.Run("grow HOME and reject shrink", func(t *testing.T) {
		result := unmarshal[apiv1.ResizeSessionResult](t, l.want(http.MethodPost, resizePath, human, grow, http.StatusAccepted))
		if result.Home == nil || result.Home.State != "Pending" || result.Home.Storage != "40Gi" {
			t.Fatalf("HOME request receipt: %+v", result.Home)
		}
		var saved v1alpha1.AgentSession
		if err := l.k8s.Get(ctx, key, &saved); err != nil {
			t.Fatal(err)
		}
		if !saved.HomeResizePending() || saved.Spec.HomeResize.ClaimUID != saved.Spec.SizeResize.HomeUID ||
			saved.Spec.HomeResize.ClaimUID != string(home.UID) {
			t.Fatalf("resize records do not both name the retained HOME: size=%+v HOME=%+v", saved.Spec.SizeResize, saved.Spec.HomeResize)
		}
		readResizeClaim(t, l, home, "20Gi")
		l.want(http.MethodPost, resizePath, human, grow, http.StatusAccepted)
		l.want(http.MethodPost, apiv1.SessionSuspendPath(s.Name), human, nil, http.StatusOK)
		var afterSuspend v1alpha1.AgentSession
		if err := l.k8s.Get(ctx, key, &afterSuspend); err != nil || !apiequality.Semantic.DeepEqual(saved.Spec.HomeResize, afterSuspend.Spec.HomeResize) {
			t.Fatalf("repeated suspend changed pending intent: %v", err)
		}
		l.want(http.MethodPost, resumePath, human, nil, http.StatusConflict)
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		readResizeClaim(t, l, home, "40Gi")
		var provisioned corev1.PersistentVolumeClaim
		if err := l.k8s.Get(ctx, client.ObjectKeyFromObject(home), &provisioned); err != nil {
			t.Fatal(err)
		}
		provisioned.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}
		provisioned.Status.Conditions = []corev1.PersistentVolumeClaimCondition{
			{Type: corev1.PersistentVolumeClaimControllerResizeError, Status: corev1.ConditionTrue, Message: "fixture backend detail"},
			{Type: corev1.PersistentVolumeClaimNodeResizeError, Status: corev1.ConditionFalse},
		}
		if err := l.k8s.Status().Update(ctx, &provisioned); err != nil {
			t.Fatal(err)
		}
		got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", human, nil, http.StatusOK))
		if got.HomeResize == nil || got.HomeResize.State != "Requested" || got.HomeResize.Storage != "40Gi" {
			t.Fatalf("HOME resize state: %+v", got.HomeResize)
		}
		if got.HomeClaim == nil || got.HomeClaim.Request != "40Gi" || got.HomeClaim.Capacity != "20Gi" ||
			strings.Join(got.HomeClaim.ResizeErrors, ",") != "ControllerResizeError" {
			t.Fatalf("show conflated intent and actual claim capacity: %+v", got.HomeClaim)
		}
		l.want(http.MethodPost, resizePath, human, apiv1.ResizeSessionRequest{Home: "30Gi"}, http.StatusConflict)
		readResizeClaim(t, l, home, "40Gi")
	})
	if t.Failed() {
		t.FailNow()
	}

	t.Run("strict default read after resize", func(t *testing.T) {
		checkLegacyResizeView(t, l, human, apiv1.SessionPath(s.Name), "L")
	})

	t.Run("resume uses larger preset and leaves larger-than-template HOME", func(t *testing.T) {
		pr := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: controller.PriorityClassName}, Value: -10}
		if err := l.k8s.Create(ctx, pr); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		l.want(http.MethodPost, resumePath, human, nil, http.StatusAccepted)
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var pod corev1.Pod
		if err := l.k8s.Get(ctx, key, &pod); err != nil {
			t.Fatal(err)
		}
		c := pod.Spec.Containers[0]
		if pod.Labels[v1alpha1.LabelSize] != "L" || c.Resources.Limits.Cpu().String() != "8" ||
			c.Resources.Limits.Memory().String() != "24Gi" || c.Resources.Requests.Memory().String() != "6Gi" {
			t.Fatalf("next pod: preset=%s resources=%+v", pod.Labels[v1alpha1.LabelSize], c.Resources)
		}
		var current v1alpha1.AgentSession
		if err := l.k8s.Get(ctx, key, &current); err != nil {
			t.Fatal(err)
		}
		if current.UID != s.UID || !metav1.IsControlledBy(&pod, s) {
			t.Fatal("resume did not preserve the Session identity")
		}
		if current.Status.Agent == nil || current.Status.Agent.ConversationID != s.Status.Agent.ConversationID {
			t.Fatal("resume did not retain the saved conversation identity")
		}
		for _, v := range pod.Spec.Volumes {
			if v.Name == "home" && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == home.Name {
				readResizeClaim(t, l, home, "40Gi")
				return
			}
		}
		t.Fatal("resume did not mount the same HOME claim")
	})
}

func TestEnvtestHomeResizeRefusesStorageClassWithoutExpansion(t *testing.T) {
	l, _, _ := startLiveResize(t, "home: 40Gi")
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-fixed", false)
	s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
	path := apiv1.SessionResizePath(s.Name)
	e := unmarshal[apiv1.ErrorResponse](t, l.want(http.MethodPost, path, human, apiv1.ResizeSessionRequest{Home: "40Gi"}, http.StatusConflict))
	if !strings.Contains(e.Error.Message, "storage class that allows expansion") {
		t.Fatalf("expected the admission refusal, got %+v", e)
	}
	readResizeClaim(t, l, home, "20Gi")
	got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", human, nil, http.StatusOK))
	if got.HomeResize != nil {
		t.Fatalf("admission refusal left a HOME request: %+v", got.HomeResize)
	}
	checkLegacyResizeView(t, l, human, apiv1.SessionPath(s.Name), "S")
}

func TestEnvtestResizedSessionCannotStartWithoutOriginalHome(t *testing.T) {
	l := startLive(t)
	ctx := context.Background()
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-start-missing-home", true)
	s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
	key := client.ObjectKeyFromObject(s)
	l.want(http.MethodPost, apiv1.SessionResizePath(s.Name), human, apiv1.ResizeSessionRequest{Size: "M"}, http.StatusOK)

	// Envtest has no controller to clear the synthetic claim's protection finalizer.
	home.Finalizers = nil
	if err := l.k8s.Update(ctx, home); err != nil {
		t.Fatal(err)
	}
	if err := l.k8s.Delete(ctx, home); err != nil {
		t.Fatal(err)
	}
	if err := l.k8s.Get(ctx, client.ObjectKeyFromObject(home), &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected a missing HOME, got %v", err)
	}
	e := unmarshal[apiv1.ErrorResponse](t, l.want(http.MethodPost, apiv1.SessionResumePath(s.Name), human, nil, http.StatusConflict))
	if !strings.Contains(e.Error.Message, home.Name+" is gone") {
		t.Fatalf("unexpected resume refusal: %+v", e)
	}

	// The controller must also fence an already-recorded start if HOME disappears.
	if err := l.k8s.Get(ctx, key, s); err != nil {
		t.Fatal(err)
	}
	s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
	if err := l.k8s.Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	r := &controller.Reconciler{
		Client: l.k8s, APIReader: l.k8s, SessionNamespace: sessionNS,
		Templates: client.ObjectKey{Namespace: "dev-env-system", Name: templates.DefaultName},
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := l.k8s.Get(ctx, key, s); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(s.Status.Conditions, controller.ConditionPodReady); ready == nil || ready.Reason != "OriginalHomeUnavailable" {
		t.Fatalf("expected OriginalHomeUnavailable, got %+v", ready)
	}
	if err := l.k8s.Get(ctx, key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("executor appeared without original HOME: %v", err)
	}
	if err := l.k8s.Get(ctx, client.ObjectKeyFromObject(home), &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
		t.Fatalf("replacement HOME appeared: %v", err)
	}
}

func TestEnvtestRecordedHomeLossHoldsRebuild(t *testing.T) {
	l, key, _ := startLiveResize(t, "home: 40Gi")
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	r := controller.Reconciler{Client: l.k8s, APIReader: l.k8s, Templates: key}
	for _, state := range []v1alpha1.SessionHomeResizeState{v1alpha1.HomeResizeRefused, v1alpha1.HomeResizePending, v1alpha1.HomeResizeRequested} {
		for _, withSize := range []bool{false, true} {
			name := strings.ToLower(string(state))
			if withSize {
				name += "-with-preset"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				class := createResizeClass(t, l, "resize-loss-"+name, true)
				s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
				sessionKey, claimKey := client.ObjectKeyFromObject(s), client.ObjectKeyFromObject(home)
				path := apiv1.SessionResizePath(s.Name)
				if withSize {
					l.want(http.MethodPost, path, human, apiv1.ResizeSessionRequest{Size: "M"}, http.StatusOK)
				}
				l.want(http.MethodPost, path, human, apiv1.ResizeSessionRequest{Home: "40Gi"}, http.StatusAccepted)
				if err := l.k8s.Get(ctx, sessionKey, s); err != nil {
					t.Fatal(err)
				}
				if state != v1alpha1.HomeResizePending {
					s.Spec.HomeResize.State = state
					if err := l.k8s.Update(ctx, s); err != nil {
						t.Fatal(err)
					}
				}
				home.Finalizers = nil // envtest has no PVC protection controller
				if err := l.k8s.Update(ctx, home); err != nil {
					t.Fatal(err)
				}
				if err := l.k8s.Delete(ctx, home); err != nil {
					t.Fatal(err)
				}
				wantMissing := home.Name + " is gone"
				show := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", human, nil, http.StatusOK))
				if show.HomeClaim == nil || !strings.Contains(show.HomeClaim.UnavailableReason, wantMissing) {
					t.Errorf("show did not identify missing HOME: %+v", show.HomeClaim)
				}
				req := ctrl.Request{NamespacedName: sessionKey}
				if state == v1alpha1.HomeResizePending {
					l.want(http.MethodPost, apiv1.SessionResumePath(s.Name), human, nil, http.StatusConflict)
					if _, err := r.Reconcile(ctx, req); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
				if err := l.k8s.Get(ctx, sessionKey, s); err != nil {
					t.Fatal(err)
				}
				if s.HomeResizePending() || s.Status.Phase != v1alpha1.PhaseSuspended {
					t.Fatalf("a missing claim should settle the request and keep the session suspended: %+v", s.Spec.HomeResize)
				}
				ready := meta.FindStatusCondition(s.Status.Conditions, controller.ConditionPodReady)
				if ready == nil || ready.Reason != "OriginalHomeUnavailable" || !strings.Contains(ready.Message, wantMissing) {
					t.Errorf("suspended session condition = %+v", ready)
				}
				e := unmarshal[apiv1.ErrorResponse](t, l.want(http.MethodPost, apiv1.SessionResumePath(s.Name), human, nil, http.StatusConflict))
				if !strings.Contains(e.Error.Message, wantMissing) {
					t.Errorf("resume refusal = %q", e.Error.Message)
				}
				// Simulate a start intent recorded before the claim disappeared.
				s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
				if err := l.k8s.Update(ctx, s); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
				if err := l.k8s.Get(ctx, sessionKey, s); err != nil {
					t.Fatal(err)
				}
				ready = meta.FindStatusCondition(s.Status.Conditions, controller.ConditionPodReady)
				if s.Status.Phase != v1alpha1.PhasePending || ready == nil || ready.Reason != "OriginalHomeUnavailable" || !strings.Contains(ready.Message, wantMissing) {
					t.Errorf("recorded start did not report the missing HOME: phase %s condition %+v", s.Status.Phase, ready)
				}
				if err := l.k8s.Get(ctx, claimKey, &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
					t.Errorf("replacement HOME appeared: %v", err)
				}
				if err := l.k8s.Get(ctx, sessionKey, &corev1.Pod{}); !apierrors.IsNotFound(err) {
					t.Errorf("replacement executor appeared: %v", err)
				}
			})
		}
	}
}

// Every test provisions its own inert ConfigMap in the local envtest.
func startLiveResize(t *testing.T, ceilingYAML string) (*live, client.ObjectKey, func(string)) {
	t.Helper()
	doc, err := os.ReadFile("../templates/testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var liveKey atomic.Pointer[client.ObjectKey]
	l := startLiveWith(t, func(s *Server) {
		s.ResizeTemplates = func(ctx context.Context) (*templates.Templates, error) {
			return TemplatesFrom(s.Live, *liveKey.Load())(ctx)
		}
	})
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dev-env-system", GenerateName: "resize-fixture-"},
		Data:       map[string]string{templates.Key: string(doc) + "\nresourceCeilings: {" + ceilingYAML + "}\n"},
	}
	if err := l.k8s.Create(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKeyFromObject(cm)
	liveKey.Store(&key)
	t.Cleanup(func() {
		if err := l.k8s.Delete(context.Background(), cm); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("remove local resize templates fixture: %v", err)
		}
	})
	return l, key, func(ceilingYAML string) {
		t.Helper()
		cm.Data[templates.Key] = string(doc)
		if ceilingYAML != "" {
			cm.Data[templates.Key] += "\nresourceCeilings: {" + ceilingYAML + "}\n"
		}
		if err := l.k8s.Update(t.Context(), cm); err != nil {
			t.Fatal(err)
		}
	}
}

func createResizeClass(t *testing.T, l *live, name string, expand bool) string {
	t.Helper()
	class := &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: name},
		Provisioner:          "resize-fixture.example",
		AllowVolumeExpansion: ptr.To(expand),
	}
	if err := l.k8s.Create(context.Background(), class); err != nil {
		t.Fatal(err)
	}
	return name
}

func createResizeSession(t *testing.T, l *live, token, class string, size v1alpha1.SizeClass) (*v1alpha1.AgentSession, *corev1.PersistentVolumeClaim) {
	t.Helper()
	ctx := context.Background()
	req := apiv1.CreateSessionRequest{Repo: class, Agent: "claude", Model: "claude-opus-5-5", Mode: "remote", Size: string(size)}
	created := unmarshal[apiv1.Session](t, l.want(http.MethodPost, apiv1.SessionsPath, token, req, http.StatusCreated))
	l.want(http.MethodPost, apiv1.SessionSuspendPath(created.Name), token, nil, http.StatusAccepted)
	var s v1alpha1.AgentSession
	key := client.ObjectKey{Namespace: sessionNS, Name: created.Name}
	if err := l.k8s.Get(ctx, key, &s); err != nil {
		t.Fatal(err)
	}
	s.Finalizers = append(s.Finalizers, controller.Finalizer)
	if err := l.k8s.Update(ctx, &s); err != nil {
		t.Fatal(err)
	}
	s.Status.Phase = v1alpha1.PhaseSuspended
	s.Status.Agent = &v1alpha1.AgentStatus{ConversationID: "session-resize-fixture-conversation"}
	if err := l.k8s.Status().Update(ctx, &s); err != nil {
		t.Fatal(err)
	}
	home := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: controller.HomeClaimName(s.Name), Namespace: s.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&s, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			VolumeName:       "pv-" + s.Name,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")},
			},
		},
	}
	if err := l.k8s.Create(ctx, home); err != nil {
		t.Fatal(err)
	}
	home.Status.Phase = corev1.ClaimBound
	if err := l.k8s.Status().Update(ctx, home); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []client.Object{&s, home} {
		t.Cleanup(func() {
			ctx := context.Background()
			live := fixture.DeepCopyObject().(client.Object)
			if err := l.k8s.Get(ctx, client.ObjectKeyFromObject(fixture), live); apierrors.IsNotFound(err) {
				return
			} else if err != nil || live.GetUID() != fixture.GetUID() {
				t.Errorf("read local resize fixture for cleanup: %v", err)
				return
			}
			live.SetFinalizers(nil)
			if err := l.k8s.Update(ctx, live); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("clear local resize fixture finalizers: %v", err)
			}
			uid := live.GetUID()
			if err := l.k8s.Delete(ctx, live, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete local resize fixture: %v", err)
			}
		})
	}
	t.Cleanup(func() {
		ctx := context.Background()
		var pod corev1.Pod
		if err := l.k8s.Get(ctx, key, &pod); apierrors.IsNotFound(err) {
			return
		} else if err != nil {
			t.Errorf("read local resize pod fixture: %v", err)
			return
		}
		if !metav1.IsControlledBy(&pod, &s) {
			t.Errorf("resize pod fixture has an unexpected owner")
			return
		}
		if err := l.k8s.Delete(ctx, &pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &pod.UID}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete local resize pod fixture: %v", err)
		}
	})

	return &s, home
}

func readResizeClaim(t *testing.T, l *live, home *corev1.PersistentVolumeClaim, size string) {
	t.Helper()
	var current corev1.PersistentVolumeClaim
	if err := l.k8s.Get(context.Background(), client.ObjectKeyFromObject(home), &current); err != nil {
		t.Fatal(err)
	}
	wantSpec := home.Spec.DeepCopy()
	wantSpec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(size)
	if current.UID != home.UID || !apiequality.Semantic.DeepEqual(current.Spec, *wantSpec) {
		t.Fatalf("HOME claim changed unexpectedly: UID=%s spec=%+v", current.UID, current.Spec)
	}
}

func checkLegacyResizeView(t *testing.T, l *live, token, path, size string) {
	t.Helper()
	name := strings.TrimPrefix(path, apiv1.SessionsPath+"/")
	l.waitSession(t, name, token, "next size "+size, func(v apiv1.Session) bool { return v.Size == size })
	body := unmarshal[map[string]any](t, l.want(http.MethodGet, path, token, nil, http.StatusOK))
	for _, field := range []string{"podSize", "homeResize", "requestedResources", "requestedResourcesUnknown", "homeClaim"} {
		if _, ok := body[field]; ok {
			t.Fatalf("legacy Session read includes the unfamiliar key %q", field)
		}
	}
	if body["size"] != size {
		t.Fatalf("legacy size=%v want %s", body["size"], size)
	}
}

func TestEnvtestHomeResizeRechecksLiveMaximum(t *testing.T) {
	l, key, changeCeilings := startLiveResize(t, "home: 40Gi")
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-change-ceiling", true)
	s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
	path := apiv1.SessionResizePath(s.Name)
	request := apiv1.ResizeSessionRequest{Home: "40Gi"}
	l.want(http.MethodPost, path, human, request, http.StatusAccepted)
	changeCeilings("")
	r := controller.Reconciler{Client: l.k8s, APIReader: l.k8s, Templates: key}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	readResizeClaim(t, l, home, "20Gi")
	got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", human, nil, http.StatusOK))
	if got.HomeResize == nil || got.HomeResize.State != "Refused" || got.HomeResize.Reason != "HOME growth is not enabled." {
		t.Fatalf("unexpected HOME status: %+v", got.HomeResize)
	}
	l.want(http.MethodPost, path, human, request, http.StatusConflict)
	readResizeClaim(t, l, home, "20Gi")
}

func TestEnvtestRefusedHomeRecordAllowsResume(t *testing.T) {
	l, key, _ := startLiveResize(t, "home: 40Gi")
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	priority := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: controller.PriorityClassName}, Value: -10}
	if err := l.k8s.Create(t.Context(), priority); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	class := createResizeClass(t, l, "resize-refused-uid", true)
	s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
	s.Spec.HomeResize = &v1alpha1.SessionHomeResize{
		ClaimUID: "different-claim", Previous: "20Gi", Storage: "40Gi", Caller: "test/operator",
		At: metav1.Now(), State: v1alpha1.HomeResizePending,
	}
	if err := l.k8s.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	resumePath := apiv1.SessionResumePath(s.Name)
	l.want(http.MethodPost, resumePath, human, nil, http.StatusConflict)
	r := controller.Reconciler{Client: l.k8s, APIReader: l.k8s, Templates: key}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	if err := l.k8s.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil || s.Spec.HomeResize == nil ||
		s.Spec.HomeResize.State != v1alpha1.HomeResizeRefused || s.ResizeHomeUID() != "" {
		t.Fatalf("refused record retained an active binding: %v %+v", err, s.Spec.HomeResize)
	}
	// The installed schema still preserves the historic UID on both legacy
	// resize operations. Neither operation may touch the replacement claim.
	for _, tc := range []struct {
		name string
		req  apiv1.ResizeSessionRequest
	}{
		{"HOME refusal names the prior claim", apiv1.ResizeSessionRequest{Home: "40Gi"}},
		{"preset refusal names the prior claim", apiv1.ResizeSessionRequest{Size: "M"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := unmarshal[apiv1.ErrorResponse](t, l.want(http.MethodPost, apiv1.SessionResizePath(s.Name), human, tc.req, http.StatusConflict))
			if !strings.Contains(e.Error.Message, home.Name) || !strings.Contains(e.Error.Message, "UID different-claim") {
				t.Fatalf("refusal did not identify the recorded claim: %q", e.Error.Message)
			}
		})
	}
	readResizeClaim(t, l, home, "20Gi")
	l.want(http.MethodPost, resumePath, human, nil, http.StatusAccepted)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}); err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := l.k8s.Get(t.Context(), client.ObjectKeyFromObject(s), &pod); err != nil {
		t.Fatalf("resume did not mount the replacement claim: %v", err)
	}
	if !metav1.IsControlledBy(&pod, s) || !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == "home" && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == home.Name
	}) {
		t.Fatal("the session's resumed pod did not use the replacement claim")
	}
	readResizeClaim(t, l, home, "20Gi")
}

func TestEnvtestHomeResizeDryRunReportsStaleClaimVersion(t *testing.T) {
	var writes atomic.Int32
	l := startLiveWith(t, func(s *Server) {
		s.ResizeTemplates = func(ctx context.Context) (*templates.Templates, error) {
			tmpl, err := s.Templates(ctx)
			if err == nil {
				tmpl.ResourceCeilings = &v1alpha1.SessionResources{Home: "40Gi"}
			}
			return tmpl, err
		}
		c := s.Client
		s.Client = resizePatchClient{Client: c,
			patch: func(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				claim, ok := obj.(*corev1.PersistentVolumeClaim)
				if !ok || writes.Add(1) != 1 {
					return c.Patch(ctx, obj, patch, opts...)
				}
				var fresh corev1.PersistentVolumeClaim
				if err := s.Live.Get(ctx, client.ObjectKeyFromObject(claim), &fresh); err != nil {
					return err
				}
				fresh.Annotations = map[string]string{"fixture": "new-version"}
				if err := c.Update(ctx, &fresh); err != nil {
					return err
				}
				err := c.Patch(ctx, obj, patch, opts...)
				if !apierrors.IsInvalid(err) {
					t.Errorf("stale JSON patch should return 422 from kube-apiserver, got %v", err)
				}
				return err
			},
		}
	})
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-stale-home-version", true)
	s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
	path := apiv1.SessionResizePath(s.Name)
	request := apiv1.ResizeSessionRequest{Home: "40Gi"}
	e := unmarshal[apiv1.ErrorResponse](t, l.want(http.MethodPost, path, human, request, http.StatusConflict))
	if e.Error.Message != "The HOME claim changed during preflight. Try again." {
		t.Fatalf("stale-claim refusal = %q", e.Error.Message)
	}
	if err := l.k8s.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil || s.Spec.HomeResize != nil {
		t.Fatalf("stale dry run changed the session: %+v, %v", s.Spec.HomeResize, err)
	}
	readResizeClaim(t, l, home, "20Gi")
	l.want(http.MethodPost, path, human, request, http.StatusAccepted)
	readResizeClaim(t, l, home, "20Gi")
}

type resizePatchClient struct {
	client.Client
	patch func(context.Context, client.Object, client.Patch, ...client.PatchOption) error
}

func (c resizePatchClient) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	return c.patch(ctx, obj, p, opts...)
}

func TestEnvtestResourcePreflightByAgent(t *testing.T) {
	l := startLiveWith(t, func(s *Server) {
		read := s.Templates
		s.Templates = func(ctx context.Context) (*templates.Templates, error) {
			tmpl, err := read(ctx)
			if err == nil {
				tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8"}
			}
			return tmpl, err
		}
	})
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	for _, tc := range []struct{ agent, mode, model string }{
		{"claude", "local", "claude-opus-5-5"},
		{"codex", "remote", "gpt-6-luna"},
		{"cursor", "task", "grok-code-fast-1"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			q := url.Values{"agent": {tc.agent}, "mode": {tc.mode}, "model": {tc.model}, "size": {"S"}, "cpu": {"3"}}
			got := unmarshal[apiv1.LaunchPreflight](t, l.want(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), human, nil, http.StatusOK))
			if got.ResourceCheck == nil || got.ResourceCheck.State != apiv1.PreflightReady || got.RequestedResources == nil || got.RequestedResources.CPULimit != "3" {
				t.Fatalf("resource preflight = %+v, resources = %+v", got.ResourceCheck, got.RequestedResources)
			}
		})
	}
	var sessions v1alpha1.AgentSessionList
	if err := l.k8s.List(t.Context(), &sessions, client.InNamespace(sessionNS)); err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions.Items {
		if strings.HasPrefix(s.Name, "resource-preflight-") {
			t.Fatalf("preflight persisted %s", s.Name)
		}
	}
}

func TestEnvtestHomePatchChecksClaimUIDAndVersion(t *testing.T) {
	l := startLive(t)
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-patch-preconditions", true)
	_, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
	for _, edit := range []func(*corev1.PersistentVolumeClaim){
		func(h *corev1.PersistentVolumeClaim) { h.UID = "wrong-claim" },
		func(h *corev1.PersistentVolumeClaim) { h.ResourceVersion = "0" },
	} {
		bad := home.DeepCopy()
		edit(bad)
		if err := controller.PatchResizeHome(t.Context(), l.k8s, bad, resource.MustParse("40Gi")); err == nil {
			t.Fatal("the PVC accepted an incorrect identity or version")
		}
		readResizeClaim(t, l, home, "20Gi")
	}
}

func TestEnvtestExactResourcesSurvivePresetRaisesAndReplacement(t *testing.T) {
	l, templateKey, changeCeilings := startLiveResize(t, "cpu: '8', memory: 24Gi, tmp: 64Gi")
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	class := createResizeClass(t, l, "resize-exact-replacement", true)
	r := controller.Reconciler{Client: l.k8s, APIReader: l.k8s, Templates: templateKey}
	pr := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: controller.PriorityClassName}, Value: -10}
	if err := l.k8s.Create(t.Context(), pr); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	for _, presetFirst := range []bool{false, true} {
		changeCeilings("cpu: '8', memory: 24Gi, tmp: 64Gi")
		s, home := createResizeSession(t, l, human, class, v1alpha1.SizeS)
		key := client.ObjectKeyFromObject(s)
		resizePath := apiv1.SessionResizePath(s.Name)
		raise := func(req apiv1.ResizeSessionRequest) apiv1.ResizeSessionResult {
			t.Helper()
			return unmarshal[apiv1.ResizeSessionResult](t, l.want(http.MethodPost, resizePath, human, req, http.StatusOK))
		}
		if presetFirst {
			raise(apiv1.ResizeSessionRequest{Size: "M"})
		}
		exact := apiv1.ResizeSessionRequest{Resources: &apiv1.ComputeResourceChoices{CPU: "6000m", Memory: "16Gi", Tmp: "32Gi"}}
		receipt := raise(exact)
		if receipt.SessionUID != string(s.UID) || receipt.Resources == nil || receipt.Resources.CPU != "6" {
			t.Fatalf("exact resize receipt: %+v", receipt)
		}
		var current v1alpha1.AgentSession
		if err := l.k8s.Get(t.Context(), key, &current); err != nil {
			t.Fatal(err)
		}
		accepted := current.Spec.ResourceResize
		previous := v1alpha1.SessionComputeResources{CPU: "2", Memory: "4Gi", Tmp: "8Gi"}
		if presetFirst {
			previous.CPU, previous.Memory = "4", "8Gi"
		}
		if accepted == nil || accepted.HomeUID != string(home.UID) || accepted.Caller != "human/"+humanSA ||
			accepted.Previous != previous || current.Generation <= s.Generation || accepted.At.IsZero() {
			t.Fatalf("exact resize audit: %+v", accepted)
		}
		if !presetFirst {
			raise(apiv1.ResizeSessionRequest{Size: "M"})
		}
		showPath := apiv1.SessionPath(s.Name) + "?resize=v1"
		got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, showPath, human, nil, http.StatusOK))
		res := got.RequestedResources
		if res == nil || res.Preset != "M" || res.CPULimit != "6" || res.CPURequest != "250m" ||
			res.MemoryLimit != "16Gi" || res.MemoryRequest != "4Gi" || res.TmpLimit != "32Gi" || res.HomeRequest != "20Gi" {
			t.Fatalf("M should combine preset requests with larger choices: %+v", res)
		}
		changeCeilings("cpu: '2', memory: 4Gi, tmp: 48Gi")
		beforeRetry := &v1alpha1.AgentSession{}
		if err := l.k8s.Get(t.Context(), key, beforeRetry); err != nil {
			t.Fatal(err)
		}
		raise(exact)
		if err := l.k8s.Get(t.Context(), key, &current); err != nil || current.ResourceVersion != beforeRetry.ResourceVersion {
			t.Fatalf("equal retry changed the Session: %v", err)
		}
		raise(apiv1.ResizeSessionRequest{Size: "L"})
		raise(apiv1.ResizeSessionRequest{Resources: &apiv1.ComputeResourceChoices{Tmp: "48Gi"}})
		if err := l.k8s.Get(t.Context(), key, &current); err != nil {
			t.Fatal(err)
		}
		if audit := current.Spec.ResourceResize; audit.Overrides != (v1alpha1.SessionComputeResources{CPU: "6", Memory: "16Gi", Tmp: "48Gi"}) ||
			audit.Previous != (v1alpha1.SessionComputeResources{Tmp: "32Gi"}) || audit.HomeUID != string(home.UID) {
			t.Fatalf("later raise overwrote older fields: %+v", audit)
		}
		checkLegacyResizeView(t, l, human, apiv1.SessionPath(s.Name), "L")
		l.want(http.MethodPost, apiv1.SessionResumePath(s.Name), human, nil, http.StatusAccepted)
		var priorUID string
		for _, tmpCeiling := range []string{"tmp: 8Gi", ""} {
			changeCeilings(tmpCeiling)
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			var pod corev1.Pod
			if err := l.k8s.Get(t.Context(), key, &pod); err != nil {
				t.Fatal(err)
			}
			c := pod.Spec.Containers[0]
			if string(pod.UID) == priorUID || !metav1.IsControlledBy(&pod, s) ||
				c.Resources.Requests.Cpu().String() != "1" || c.Resources.Limits.Cpu().String() != "8" ||
				c.Resources.Requests.Memory().String() != "6Gi" || c.Resources.Limits.Memory().String() != "24Gi" {
				t.Fatalf("replacement did not resolve maximum fields: %s %+v", pod.UID, c.Resources)
			}
			var tmp, mountedHome string
			for _, v := range pod.Spec.Volumes {
				if v.Name == "tmp" && v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil {
					tmp = v.EmptyDir.SizeLimit.String()
				}
				if v.Name == "home" && v.PersistentVolumeClaim != nil {
					mountedHome = v.PersistentVolumeClaim.ClaimName
				}
			}
			if tmp != "48Gi" || mountedHome != home.Name {
				t.Fatalf("replacement did not keep its raised /tmp and HOME: tmp=%q home=%q", tmp, mountedHome)
			}
			readResizeClaim(t, l, home, "20Gi")
			if err := l.k8s.Get(t.Context(), key, &current); err != nil || current.UID != s.UID ||
				current.Status.Agent == nil || current.Status.Agent.ConversationID != s.Status.Agent.ConversationID {
				t.Fatalf("replacement lost session or conversation identity: %v", err)
			}
			priorUID = string(pod.UID)
			if err := l.k8s.Delete(t.Context(), &pod, client.GracePeriodSeconds(0)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
