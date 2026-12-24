package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func TestChoicesSurvivePodRebuild(t *testing.T) {
	startOperator(t)
	setTemplates(t, exampleDoc+"\nresourceCeilings: {cpu: '6', memory: 16Gi, tmp: 32Gi, home: 40Gi}\n")
	s := newSession(t, func(s *v1alpha1.AgentSession) {
		s.Spec.Size = v1alpha1.SizeS
		s.Spec.Resources = &v1alpha1.SessionResources{CPU: "3", Memory: "16Gi", Tmp: "32Gi", Home: "40Gi"}
	})
	claim := waitClaim(t, s.Name)
	first := waitPod(t, s.Name)
	assertBoundPodResources(t, first, "100m", "3", "4Gi", "16Gi", "32Gi")
	if claim.Spec.Resources.Requests.Storage().String() != "40Gi" || *claim.Spec.StorageClassName != "gasha01-rbd" {
		t.Fatalf("unexpected HOME claim: %+v", claim.Spec)
	}

	markRunning(t, first, "fixture-node")
	waitStatus(t, s.Name, "Running", phaseIs(v1alpha1.PhaseRunning))
	rescuer.answer(t, s.Name, reportFor(goodReport))
	setMode(t, s.Name, v1alpha1.OperatingModeSuspended)
	finishPodDelete(t, first)
	waitStatus(t, s.Name, "Suspended", phaseIs(v1alpha1.PhaseSuspended))

	// Envtest runs no volume binder. Model the existing bound claim locally.
	claim.Spec.VolumeName = "fixture-volume"
	if err := k8s.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	claim.Status.Phase = corev1.ClaimBound
	if err := k8s.Status().Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}

	// The M preset now supplies CPU, while the accepted create settings
	// still supply memory, /tmp and the unchanged HOME.
	eventually(t, "size promotion recorded", func() error {
		suspended := session(t, s.Name)
		suspended.Spec.SizeResize = &v1alpha1.SessionSizeResize{
			Previous: v1alpha1.SizeS, Size: v1alpha1.SizeM, HomeUID: string(claim.UID), Caller: "fixture", At: metav1.Now(),
		}
		return k8s.Update(context.Background(), suspended)
	})
	setTemplates(t, exampleDoc+"\nresourceCeilings: {cpu: '2', memory: 8Gi, tmp: 8Gi, home: 20Gi}\n")
	setMode(t, s.Name, v1alpha1.OperatingModeRunning)
	resumed := waitPod(t, s.Name)
	if resumed.UID == first.UID {
		t.Fatal("resume reused the deleted pod")
	}
	assertBoundPodResources(t, resumed, "250m", "4", "4Gi", "16Gi", "32Gi")

	setTemplates(t, exampleDoc)
	if err := k8s.Delete(context.Background(), resumed, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	var replacement *corev1.Pod
	eventually(t, "replacement pod after ceiling removal", func() error {
		p, err := get(t, sessionNS, s.Name, &corev1.Pod{})
		if err != nil {
			return err
		}
		if p.UID == resumed.UID {
			return fmt.Errorf("still the resumed pod")
		}
		replacement = p
		return nil
	})
	assertBoundPodResources(t, replacement, "250m", "4", "4Gi", "16Gi", "32Gi")
	home := waitClaim(t, s.Name)
	if home.UID != claim.UID || home.Spec.Resources.Requests.Storage().String() != "40Gi" {
		t.Fatalf("HOME changed after rebuild: %+v", home)
	}
}

func assertBoundPodResources(t *testing.T, pod *corev1.Pod, cpuReq, cpuLim, memReq, memLim, tmp string) {
	t.Helper()
	c := pod.Spec.Containers[0]
	if c.Resources.Requests.Cpu().String() != cpuReq || c.Resources.Limits.Cpu().String() != cpuLim ||
		c.Resources.Requests.Memory().String() != memReq || c.Resources.Limits.Memory().String() != memLim {
		t.Fatalf("unexpected resources: %+v", c.Resources)
	}
	if e := envOf(c, "DEV_ENV_CPU_LIMIT"); e == nil || e.ValueFrom == nil || e.ValueFrom.ResourceFieldRef == nil || e.ValueFrom.ResourceFieldRef.Resource != "limits.cpu" {
		t.Fatalf("CPU limit environment reference: %+v", e)
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "tmp" && v.EmptyDir != nil && v.EmptyDir.SizeLimit != nil && v.EmptyDir.SizeLimit.String() == tmp {
			return
		}
	}
	t.Fatalf("missing /tmp size %s", tmp)
}

func TestChoicesHoldUsesSmallAndKeepsClaim(t *testing.T) {
	conf := exampleTemplates(t)
	s := taskSession()
	s.Spec.Resources = &v1alpha1.SessionResources{CPU: "8", Memory: "24Gi", Tmp: "64Gi", Home: "40Gi"}
	hold, err := buildHoldPod(s, conf)
	if err != nil {
		t.Fatal(err)
	}
	// A hold has its own minimal environment, but inherits the same
	// resource-field reference and mounts the original claim.
	assertBoundPodResources(t, hold, "100m", "2", "1Gi", "4Gi", "8Gi")
	if hold.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != HomeClaimName(s.Name) {
		t.Fatal("hold did not mount the retained claim")
	}
}

func TestBadStoredChoicesRefuseRebuild(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    v1alpha1.SessionResources
	}{
		{"malformed", v1alpha1.SessionResources{CPU: "5.0000000001"}},
		{"above cap", v1alpha1.SessionResources{CPU: "9"}},
		{"empty", v1alpha1.SessionResources{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := taskSession()
			s.Spec.Resources = &tc.r
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s).Build()
			r := &Reconciler{Client: store, APIReader: store}
			obs := observation{pod: owned[*corev1.Pod]{missing: true}, claim: owned[*corev1.PersistentVolumeClaim]{missing: true}}
			if err := r.ensure(ctx, s, exampleTemplates(t), &obs); err != nil {
				t.Fatal(err)
			}
			_, cond := podPhase(s, obs)
			if cond.Reason != "PodSpecInvalid" || !strings.Contains(cond.Message, "spec.resources") {
				t.Fatalf("bad record did not produce an actionable condition: %+v", cond)
			}
			if err := store.Get(ctx, client.ObjectKeyFromObject(s), &corev1.Pod{}); !apierrors.IsNotFound(err) {
				t.Fatalf("bad record got a pod: %v", err)
			}
			if err := store.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}, &corev1.PersistentVolumeClaim{}); !apierrors.IsNotFound(err) {
				t.Fatalf("bad record got a new claim: %v", err)
			}
		})
	}
}

func TestCreateHomeUsesOriginalStorageClass(t *testing.T) {
	conf := exampleTemplates(t)
	small := conf.Sizes[v1alpha1.SizeS]
	small.StorageClassName = "initial-class"
	conf.Sizes[v1alpha1.SizeS] = small
	conf.Home.StorageClassName = "default-class"
	s := taskSession()
	s.Spec.Size = v1alpha1.SizeS
	s.Spec.SizeResize = &v1alpha1.SessionSizeResize{Size: v1alpha1.SizeL}
	s.Spec.Resources = &v1alpha1.SessionResources{Home: "40Gi"}
	claim, err := buildHomeClaim(s, conf)
	if err != nil || *claim.Spec.StorageClassName != "initial-class" || claim.Spec.Resources.Requests.Storage().String() != "40Gi" {
		t.Fatalf("creation HOME changed: %+v, %v", claim, err)
	}
}
