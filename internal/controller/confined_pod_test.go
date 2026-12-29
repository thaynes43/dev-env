package controller

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/templates"
)

func assertConfinedPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("confined pod can automount a Kubernetes token")
	}
	count := 0
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == "grants" {
			t.Fatal("confined pod has grant storage")
		}
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				if source.ServiceAccountToken == nil {
					continue
				}
				if volume.Name != "api-token" || source.ServiceAccountToken.Audience != APITokenAudience {
					t.Fatalf("unexpected token projection in volume %s", volume.Name)
				}
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected one operator-audience token, got %d", count)
	}
	for _, c := range pod.Spec.Containers {
		if len(c.EnvFrom) != 0 || envOf(c, "OPWORK_TOKEN_FILE") != nil || envOf(c, "OPENPROJECT_API_TOKEN") != nil {
			t.Fatal("confined pod can import an OpenProject credential")
		}
		for key, want := range map[string]string{
			protocol.KubernetesAccessEnv: "none", protocol.ConfinedEnv: "true",
			protocol.KubeconfigEnv: "", "AGENTD_API_TOKEN_FILE": APITokenFile,
		} {
			if e := envOf(c, key); e == nil || e.Value != want {
				t.Fatalf("bad confined pod setting %s", key)
			}
		}
		if slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
			return m.MountPath == "/var/run/secrets/kubernetes.io/serviceaccount"
		}) {
			t.Fatal("found a Kubernetes ServiceAccount mount")
		}
	}
}

func TestConfinedAgentAndHoldPodTemplates(t *testing.T) {
	tmpl := exampleTemplates(t)
	sess := taskSession()
	sess.Spec.Confined, sess.Spec.Profile = true, "dev"
	for _, build := range []struct {
		name string
		pod  func() (*corev1.Pod, error)
	}{
		{"agent", func() (*corev1.Pod, error) { return buildPod(sess, tmpl, "https://operator.example.invalid") }},
		{"hold and rescue", func() (*corev1.Pod, error) { return buildHoldPod(sess, tmpl) }},
	} {
		t.Run(build.name, func(t *testing.T) {
			profile := tmpl.Profiles["dev"]
			profile.KubernetesAccess = ""
			tmpl.Profiles["dev"] = profile
			if _, err := build.pod(); err == nil {
				t.Fatal("confined pod built on a Kubernetes-enabled profile")
			}
			profile.KubernetesAccess = templates.KubernetesAccessNone
			profile.Env = []corev1.EnvVar{{Name: "OPWORK_TOKEN_FILE", Value: "/made-up/credential"}}
			tmpl.Profiles["dev"] = profile
			pod, err := build.pod()
			if err != nil {
				t.Fatal(err)
			}
			assertConfinedPod(t, pod)
		})
	}

	ordinary := taskSession()
	pod, err := buildPod(ordinary, tmpl, "https://operator.example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if !*pod.Spec.AutomountServiceAccountToken || envOf(pod.Spec.Containers[0], protocol.ConfinedEnv) != nil ||
		envOf(pod.Spec.Containers[0], protocol.KubernetesAccessEnv) != nil || len(pod.Spec.Containers[0].EnvFrom) == 0 {
		t.Fatal("ordinary profile changed")
	}
}

func TestConfinedTaskSuspendsWithRescueAndResumes(t *testing.T) {
	doc := strings.Replace(exampleDoc, "profiles:\n", "profiles:\n  duet:\n    kubernetesAccess: none\n", 1)
	setTemplates(t, doc)
	op := startOperator(t, func(r *Reconciler) { r.APIURL = "https://operator.example.invalid" })
	sess := newSession(t, func(s *v1alpha1.AgentSession) {
		s.Spec.Profile, s.Spec.Confined = "duet", true
	})
	claim := waitClaim(t, sess.Name)
	pod := markRunning(t, waitPod(t, sess.Name), "fixture-node")
	assertConfinedPod(t, pod)
	waitStatus(t, sess.Name, "Running", phaseIs(v1alpha1.PhaseRunning))
	rescuer.answer(t, sess.Name, reportFor(goodReport))
	setMode(t, sess.Name, v1alpha1.OperatingModeSuspended)
	finishPodDelete(t, pod)
	stopped := waitStatus(t, sess.Name, "Suspended", phaseIs(v1alpha1.PhaseSuspended))
	if stopped.Status.Rescue == nil || stopped.Status.Rescue.Result != v1alpha1.RescueVerified ||
		!op.writes.before("record rescue of "+string(pod.UID), "delete *v1.Pod "+pod.Name) {
		t.Fatalf("pod stopped without verified rescue: %+v", stopped.Status.Rescue)
	}
	setMode(t, sess.Name, v1alpha1.OperatingModeRunning)
	replacement := waitPod(t, sess.Name)
	assertConfinedPod(t, replacement)
	if replacement.UID == pod.UID || waitClaim(t, sess.Name).UID != claim.UID {
		t.Fatal("resume did not replace the executor on the original HOME")
	}
}
