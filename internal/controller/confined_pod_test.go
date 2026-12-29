package controller

import (
	"path"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/templates"
)

func bindConfinedPodFixture(s *v1alpha1.AgentSession, attempt string) {
	s.Name = protocol.ConfinedSessionName(attempt)
	s.Spec.Confined = true
	s.Annotations = map[string]string{v1alpha1.AnnotationDuetCreateAttempt: attempt}
}

func assertConfinedPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("confined pod can automount a Kubernetes token")
	}
	wantMounts := map[string]string{
		"home": "/home/dev", "scratch": "/home/dev/.shared", "tmp": "/tmp",
		"rescue":    path.Join("/home/dev/.shared/rescue", pod.Name),
		"api-token": "/var/run/secrets/dev-env",
	}
	configPaths := map[string]string{
		"config-claude": "/opt/dev-env/config/claude", "config-codex": "/opt/dev-env/config/codex",
		"scripts": "/opt/dev-env/scripts", "codex-requirements": "/etc/codex", "api-ca": "/opt/dev-env/api-ca",
	}
	for _, volume := range pod.Spec.Volumes {
		switch volume.Name {
		case "home":
			if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName != HomeClaimName(pod.Name) {
				t.Fatal("confined HOME is not the session's own claim")
			}
		case "scratch":
			if volume.EmptyDir == nil || volume.EmptyDir.SizeLimit == nil || volume.EmptyDir.SizeLimit.String() != "128Mi" {
				t.Fatal("confined scratch is not a small emptyDir")
			}
		case "tmp":
			if volume.EmptyDir == nil || volume.EmptyDir.SizeLimit == nil {
				t.Fatal("confined tmp is not a bounded emptyDir")
			}
		case "rescue":
			if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName != "dev-env-shared" {
				t.Fatal("rescue does not use the existing shelf")
			}
		case "api-token":
			if volume.Projected == nil || len(volume.Projected.Sources) != 1 ||
				volume.Projected.Sources[0].ServiceAccountToken == nil ||
				volume.Projected.Sources[0].ServiceAccountToken.Audience != APITokenAudience ||
				volume.Projected.Sources[0].ServiceAccountToken.Path != "token" {
				t.Fatal("confined pod needs exactly the operator-audience token")
			}
		case "gh-token", "codex-access":
			secret, key, mount := "dev-env-duet-gh-token", "gh_token", "/creds"
			if volume.Name == "codex-access" {
				secret, key, mount = "dev-env-codex-live", "access.json", "/opt/dev-env/codex-access"
			}
			if volume.Secret == nil || volume.Secret.SecretName != secret || len(volume.Secret.Items) != 1 ||
				volume.Secret.Items[0].Key != key || volume.Secret.Items[0].Path != key {
				t.Fatalf("unreviewed credential in %s", volume.Name)
			}
			wantMounts[volume.Name] = mount
		default:
			mount, ok := configPaths[volume.Name]
			if !ok || volume.ConfigMap == nil || volume.ConfigMap.Name != "dev-env-"+volume.Name {
				t.Fatalf("unlisted confined volume %s", volume.Name)
			}
			wantMounts[volume.Name] = mount
		}
	}
	if len(pod.Spec.Volumes) != len(wantMounts) || len(pod.Spec.Containers) != 1 ||
		len(pod.Spec.InitContainers) != 0 || len(pod.Spec.EphemeralContainers) != 0 {
		t.Fatal("confined pod has an extra container or an unexpected volume set")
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
		if len(c.VolumeMounts) != len(wantMounts) {
			t.Fatal("confined pod has a missing or extra mount")
		}
		for _, m := range c.VolumeMounts {
			subPath := ""
			if m.Name == "rescue" {
				subPath = path.Join("rescue", pod.Name)
			}
			if m.MountPath != wantMounts[m.Name] || m.SubPath != subPath || m.SubPathExpr != "" {
				t.Fatalf("unexpected confined mount: %+v", m)
			}
			delete(wantMounts, m.Name)
		}
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			switch e.Name {
			case "CLAUDE_CODE_OAUTH_TOKEN":
				if e.ValueFrom.SecretKeyRef == nil || e.ValueFrom.SecretKeyRef.Name != "dev-env-claude-secret" ||
					e.ValueFrom.SecretKeyRef.Key != "CLAUDE_CODE_OAUTH_TOKEN" {
					t.Fatal("unexpected secret source for the model login")
				}
			case protocol.PodNamespaceEnv, protocol.PodUIDEnv:
				if e.ValueFrom.FieldRef == nil {
					t.Fatal("missing downward metadata field")
				}
			case "DEV_ENV_CPU_LIMIT":
				if e.ValueFrom.ResourceFieldRef == nil {
					t.Fatal("CPU limit must be read from the pod spec")
				}
			default:
				t.Fatalf("unexpected confined environment source %s", e.Name)
			}
		}
	}
}

func TestConfinedAgentAndHoldPodTemplates(t *testing.T) {
	tmpl := exampleTemplates(t)
	sess := taskSession()
	bindConfinedPodFixture(sess, "00000000-0000-4000-8000-000000000001")
	sess.Spec.Profile = "dev"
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
			profile.Env = []corev1.EnvVar{
				{Name: "OPWORK_TOKEN_FILE", Value: "/made-up/credential"},
				{Name: "OPENPROJECT_API_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "fixture"}, Key: "fixture",
				}}},
			}
			profile.Mounts = []templates.Mount{
				{Name: "gh-token", Path: "/creds", Secret: "dev-env-duet-gh-token"},
				{Name: "codex-access", Path: projectcanary.CodexAccessPath, Secret: projectcanary.CodexAccessSecret},
				{Name: "hw-ssh", Path: "/opt/fixture", Secret: "fixture"},
			}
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
		bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000002")
		s.Spec.Profile = "duet"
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
