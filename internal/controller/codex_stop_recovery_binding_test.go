package controller

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestCodexStopPullableImageRequiresManifestEvidence(t *testing.T) {
	const repo = "registry.example:5000/dev/agent"
	digest := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	pin := repo + "@" + digest
	for _, tc := range []struct {
		name, spec, runtime, want string
	}{
		{"pinned manifest", pin, pin, pin},
		{"pinned identity", pin, digest, pin},
		{"tagged manifest", repo + ":v2", "docker-pullable://" + pin, pin},
		{"tag alone", repo + ":v2", repo + ":v2", ""},
		{"bare hash with tag", repo + ":v2", digest, ""},
		{"different bare hash", pin, other, ""},
		{"different manifest", pin, repo + "@" + other, ""},
		{"different repository", repo + ":v2", "other.example/dev/agent@" + digest, ""},
		{"runtime-specific hash", repo + ":v2", "containerd://" + digest, ""},
		{"empty pin", repo + "@", pin, ""},
		{"malformed digest", repo + ":v2", repo + "@sha256:bad", ""},
		{"oversized", strings.Repeat("a", 513), strings.Repeat("a", 513) + "@" + digest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexStopPullableImage(tc.spec, tc.runtime); got != tc.want {
				t.Fatalf("pullable image = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexStopConstructionHomeRequiresOwnedCurrentClaimAndFullMount(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	if f.pod.Annotations[codexStopHomeUIDAnnotation] != string(f.home.UID) {
		t.Fatal("the executor did not retain the exact HOME UID from construction")
	}

	for _, name := range []string{
		"missing reader", "missing claim", "missing UID", "changed UID",
		"foreign claim", "terminating claim", "wrong PVC", "mount absent",
		"read only mount", "subPath mount", "subPathExpr mount",
	} {
		t.Run(name, func(t *testing.T) {
			pod, claim := f.pod.DeepCopy(), f.home.DeepCopy()
			delete(pod.Annotations, codexStopHomeUIDAnnotation)
			r := &Reconciler{APIReader: codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
				if name == "missing UID" {
					t.Fatal("the binding tried to acquire a HOME UID from storage")
				}
				current, ok := obj.(*corev1.PersistentVolumeClaim)
				if !ok {
					return
				}
				switch name {
				case "changed UID":
					current.UID = "replacement-uid"
				case "foreign claim":
					current.OwnerReferences = nil
				case "terminating claim":
					current.DeletionTimestamp = &metav1.Time{Time: f.now}
				}
			}}}
			switch name {
			case "missing reader":
				r.APIReader = nil
			case "missing claim":
				claim = nil
			case "missing UID":
				claim.UID = ""
			case "wrong PVC":
				for i := range pod.Spec.Volumes {
					volume := &pod.Spec.Volumes[i]
					if volume.Name == "home" {
						volume.PersistentVolumeClaim.ClaimName = "different-home"
					}
				}
			case "mount absent":
				codexStopAgentContainer(pod).VolumeMounts = nil
			}
			for i := range codexStopAgentContainer(pod).VolumeMounts {
				mount := &codexStopAgentContainer(pod).VolumeMounts[i]
				if mount.Name != "home" {
					continue
				}
				switch name {
				case "read only mount":
					mount.ReadOnly = true
				case "subPath mount":
					mount.SubPath = "other"
				case "subPathExpr mount":
					mount.SubPathExpr = "other"
				}
			}

			if err := r.bindCodexStopPodHome(t.Context(), f.s, pod, claim); !errors.Is(err, errCodexStopOriginalHome) {
				t.Fatalf("unproven construction HOME returned %v", err)
			}
			if pod.Annotations[codexStopHomeUIDAnnotation] != "" {
				t.Fatal("unproven HOME obtained a construction binding")
			}
		})
	}
}
