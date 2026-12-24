package apiserver

import (
	"context"
	"net/http"
	"strings"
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
	maximum := resource.MustParse("40Gi")
	l := startLiveWith(t, func(s *Server) { s.HomeResizeMaximum = &maximum })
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
		Templates:         client.ObjectKey{Namespace: "dev-env-system", Name: templates.DefaultName},
		HomeResizeMaximum: &maximum,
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
		l.want(http.MethodPost, resumePath, human, nil, http.StatusConflict)
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		readResizeClaim(t, l, home, "40Gi")
		got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", human, nil, http.StatusOK))
		if got.HomeResize == nil || got.HomeResize.State != "Requested" || got.HomeResize.Storage != "40Gi" {
			t.Fatalf("HOME resize state: %+v", got.HomeResize)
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
	maximum := resource.MustParse("40Gi")
	l := startLiveWith(t, func(s *Server) { s.HomeResizeMaximum = &maximum })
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
	if e.Error.Message != "The original HOME claim cannot be verified for resume." {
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
	req := apiv1.CreateSessionRequest{Repo: "dev-env", Agent: "claude", Model: "claude-opus-5-5", Mode: "remote", Size: string(size)}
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
	for _, field := range []string{"podSize", "homeResize"} {
		if _, ok := body[field]; ok {
			t.Fatalf("legacy Session read includes the unfamiliar key %q", field)
		}
	}
	if body["size"] != size {
		t.Fatalf("legacy size=%v want %s", body["size"], size)
	}
}
