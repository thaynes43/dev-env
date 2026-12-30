package controller

import (
	"encoding/json"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/modelgate"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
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
	hasGate := envOf(pod.Spec.Containers[0], modelgate.AnthropicBaseURL) != nil
	wantMounts := map[string]string{
		"home": "/home/dev", "scratch": "/home/dev/.shared", "tmp": "/tmp",
		"rescue": path.Join("/home/dev/.shared/rescue", pod.Name),
	}
	configPaths := map[string]string{
		"config-claude": "/opt/dev-env/config/claude", "config-codex": "/opt/dev-env/config/codex",
		"scripts": "/opt/dev-env/scripts", "codex-requirements": "/etc/codex", "api-ca": "/opt/dev-env/api-ca",
	}
	if hasGate {
		wantMounts["model-gate-token"] = modelgate.PodTokenDir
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
			if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName != "dev-env-duet-rescue" {
				t.Fatal("rescue does not use the existing shelf")
			}
		case "api-token":
			wantMounts["api-token"] = "/var/run/secrets/dev-env"
			if isHoldPod(pod) || volume.Projected == nil || len(volume.Projected.Sources) != 1 ||
				volume.Projected.Sources[0].ServiceAccountToken == nil ||
				volume.Projected.Sources[0].ServiceAccountToken.Audience != APITokenAudience ||
				volume.Projected.Sources[0].ServiceAccountToken.Path != "token" {
				t.Fatal("confined pod needs exactly the operator-audience token")
			}

		case "model-gate-token":
			if !hasGate || isHoldPod(pod) || volume.Projected == nil || len(volume.Projected.Sources) != 1 {
				t.Fatal("unexpected projected model token")
			}
			token := volume.Projected.Sources[0].ServiceAccountToken
			if token == nil || token.Audience != modelgate.PodAudience || token.Path != "token" ||
				token.ExpirationSeconds == nil || *token.ExpirationSeconds != apiTokenSeconds {
				t.Fatal("model credential did not use the gate audience")
			}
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
		if len(c.EnvFrom) != 0 || envOf(c, "OPWORK_TOKEN_FILE") != nil || envOf(c, "OPENPROJECT_API_TOKEN") != nil ||
			envOf(c, "CLAUDE_CODE_OAUTH_TOKEN") != nil || envOf(c, "ANTHROPIC_API_KEY") != nil {
			t.Fatal("confined pod can import a board or model credential")
		}
		tokenPath := APITokenFile
		if isHoldPod(pod) {
			tokenPath = ""
		}
		for key, want := range map[string]string{
			protocol.KubernetesAccessEnv: "none", protocol.ConfinedEnv: "true",
			protocol.KubeconfigEnv: "", "AGENTD_API_TOKEN_FILE": tokenPath,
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
				if m.ReadOnly == isHoldPod(pod) {
					t.Fatalf("only the hold pod may write to the rescue mount: %+v", m)
				}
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
			profile.Mounts = nil
			profile.Env = []corev1.EnvVar{
				{Name: "OPWORK_TOKEN_FILE", Value: "/made-up/credential"},
				{Name: "OPENPROJECT_API_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "fixture"}, Key: "fixture",
				}}},
			}
			profile.Mounts = []templates.Mount{
				{Name: "hw-ssh", Path: "/opt/fixture", Secret: "fixture"},
			}
			tmpl.Profiles["dev"] = profile
			pod, err := build.pod()
			if err != nil {
				t.Fatal(err)
			}
			assertConfinedPod(t, pod)
			if isHoldPod(pod) {
				if pod.Spec.ActiveDeadlineSeconds == nil || *pod.Spec.ActiveDeadlineSeconds != 900 || pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
					t.Fatalf("confined hold pod must end within 15 minutes: %+v", pod.Spec.ActiveDeadlineSeconds)
				}
				c := pod.Spec.Containers[0]
				if strings.Join(c.Command, " ") != "/usr/local/bin/tini -- /usr/bin/sleep" || strings.Join(c.Args, " ") != "150" {
					t.Fatalf("confined hold needs a container-started 150 second limit: %v %v", c.Command, c.Args)
				}
				return
			}
			for _, name := range []string{"gh-token", "codex-access"} {
				profile.Mounts = []templates.Mount{{Name: name, Path: "/creds", Secret: "fixture"}}
				tmpl.Profiles["dev"] = profile
				if _, err := build.pod(); err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("%s mount accepted: %v", name, err)
				}
			}
			profile.Mounts = nil
			tmpl.Profiles["dev"] = profile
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
		s.Spec.Profile, s.Spec.Parent = "duet", v1alpha1.DuetServiceAccount
		s.Spec.Limits = &v1alpha1.SessionLimits{Timeout: &metav1.Duration{Duration: 3 * time.Hour}}
	})
	claim := waitClaim(t, sess.Name)
	pod := markRunning(t, waitPod(t, sess.Name), "fixture-node")
	assertConfinedPod(t, pod)
	if got := pod.Annotations[v1alpha1.AnnotationDuetCoordinatorUID]; got != string(sess.UID) {
		t.Fatalf("coordinator pod has cohort UID %q, want %s", got, sess.UID)
	}
	waitStatus(t, sess.Name, "Running", phaseIs(v1alpha1.PhaseRunning))
	rescuer.answer(t, sess.Name, reportFor(goodReport))
	setMode(t, sess.Name, v1alpha1.OperatingModeSuspended)
	finishPodDelete(t, pod)
	hold := waitHoldPod(t, sess.Name)
	assertConfinedPod(t, hold)
	if hold.UID == pod.UID || rescuer.callsFor(sess.Name) != 0 {
		t.Fatal("rescue started before the hold pod was running")
	}
	hold = markRunning(t, hold, "fixture-node")
	finishPodDelete(t, hold)
	stopped := waitStatus(t, sess.Name, "Suspended", phaseIs(v1alpha1.PhaseSuspended))
	writes := op.writes.orderLog()
	record := slices.Index(writes, "record rescue of "+string(hold.UID))
	if stopped.Status.Rescue == nil || stopped.Status.Rescue.Result != v1alpha1.RescueVerified ||
		record < 0 || !slices.Contains(writes[record+1:], "delete *v1.Pod "+hold.Name) {
		t.Fatalf("hold pod stopped without verified rescue: %+v", stopped.Status.Rescue)
	}
	setMode(t, sess.Name, v1alpha1.OperatingModeRunning)
	replacement := waitPod(t, sess.Name)
	assertConfinedPod(t, replacement)
	if replacement.UID == pod.UID || replacement.UID == hold.UID || waitClaim(t, sess.Name).UID != claim.UID {
		t.Fatal("resume did not replace the executor on the original HOME")
	}
}

func TestConfinedWorkerBindingSurvivesOnlyOnItsExecutor(t *testing.T) {
	s := taskSession()
	bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000013")
	s.Spec.Profile, s.Spec.Parent = "duet", "fixture-coordinator"
	s.Annotations[v1alpha1.AnnotationCapacityParentUID] = "fixture-coordinator-uid"
	tmpl := exampleTemplates(t)
	tmpl.Profiles["duet"] = templates.Profile{KubernetesAccess: templates.KubernetesAccessNone}
	executor, err := buildPod(s, tmpl, "https://operator.example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	hold, err := buildHoldPod(s, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	if got := executor.Annotations[v1alpha1.AnnotationDuetCoordinatorUID]; got != "fixture-coordinator-uid" {
		t.Fatalf("worker executor cohort UID %q", got)
	}
	if got := hold.Annotations[v1alpha1.AnnotationDuetCoordinatorUID]; got != "" {
		t.Fatalf("rescue-only pod carries executor cohort UID %q", got)
	}
}

func TestConfinedCodexPodNeverGetsTheFleetLogin(t *testing.T) {
	s := taskSession()
	bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000003")
	s.Spec.Agent, s.Spec.Model, s.Spec.Effort = v1alpha1.AgentCodex, "gpt-6.2-sol", "max"
	s.Spec.Repo, s.Spec.Base, s.Spec.Profile, s.Spec.Limits.MaxTurns = "dev-env", "main", "duet", 0
	catalog, err := projectcatalog.Parse([]byte(`{"version":1,"repositories":{"dev-env":{"github":"thaynes43/dev-env"}},"projects":{"dev-env":{"repositories":[{"name":"dev-env"}],"rules":"fixture"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := catalog.Snapshot("dev-env", "dev-env")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	s.Annotations[v1alpha1.AnnotationProjectSnapshot] = string(raw)
	tmpl := exampleTemplates(t)
	tmpl.Profiles["duet"] = templates.Profile{KubernetesAccess: "none"}
	pod, err := buildPod(s, tmpl, "https://operator.example.invalid", true)
	if err != nil {
		t.Fatal(err)
	}
	assertConfinedPod(t, pod)
	executor := pod.Spec.Containers[0]
	se := envOf(executor, protocol.SessionEnv)
	access := envOf(executor, "AGENTD_CODEX_ACCESS_FILE")
	gate := envOf(executor, "AGENTD_ENABLE_CODEX_TASKS")
	doc, err := protocol.ParseSession([]byte(se.Value))
	if err != nil || string(doc.ProjectSnapshot) != string(raw) || gate == nil || gate.Value != "true" ||
		access != nil {
		t.Fatalf("managed Codex lost the admitted project or received a fleet login: %v", err)
	}
}

func TestConfinedRescueReportCannotClaimAnotherSessionsStorage(t *testing.T) {
	s := taskSession()
	bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000004")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace, UID: "fixture-pod"}}
	now := metav1.NewTime(time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC))
	rep := goodReport("other-session")
	rep.Session = s.Name
	verdictResult, reason := verdict(s, pod, rep, now)
	if reason != "ReportMismatch" || verdictResult.Result != v1alpha1.RescueFailed || verdictResult.LastBundle != "" {
		t.Fatalf("foreign rescue data was accepted: %+v", verdictResult)
	}

	// Even an accepted clean report only supplies evidence for this one
	// Session. The deletion fence independently checks the PVC's owner UID.
	cleanReport := protocol.RescueReport{
		Session: s.Name, Stamp: "20261006-1800", OK: true, CleanAndPushed: true,
		VolumeEmpty: true, Agent: &protocol.AgentStop{},
	}
	s.Status.Rescue, _ = verdict(s, pod, cleanReport, now)
	s.Spec.OperatingMode, s.Status.ArchivedAt = v1alpha1.OperatingModeSuspended, &now
	if err := volumeRemovalAllowed(s, false, true); err != nil {
		t.Fatalf("the fixture did not reach the archive delete boundary: %v", err)
	}
	foreign := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: HomeClaimName(s.Name), Namespace: s.Namespace, UID: "other-home",
		OwnerReferences: []metav1.OwnerReference{{Name: s.Name, UID: "different-session", Kind: "AgentSession",
			APIVersion: v1alpha1.GroupVersion.String(), Controller: ptr.To(true)}},
	}}
	if err := deleteVolume(t.Context(), nil, s, foreign, false, true); err == nil ||
		!strings.Contains(err.Error(), "not the confined Session's HOME") {
		t.Fatalf("an accepted report bypassed the HOME owner guard: %v", err)
	}
}

func TestConfinedModelGateURLIsExecutorOnly(t *testing.T) {
	tmpl := exampleTemplates(t)
	sess := taskSession()
	bindConfinedPodFixture(sess, "00000000-0000-4000-8000-000000000001")
	sess.Spec.Profile, sess.Spec.Model = "dev", "claude-opus-5-6"
	profile := tmpl.Profiles["dev"]
	profile.KubernetesAccess = templates.KubernetesAccessNone
	profile.Mounts = nil
	tmpl.Profiles["dev"] = profile
	const url = "https://model-gate.example.invalid"
	r := &Reconciler{ModelGateURL: url}
	pod, err := r.sessionPod(sess, tmpl, r.resolveCodexHost(sess, tmpl))
	if err != nil {
		t.Fatal(err)
	}
	assertConfinedPod(t, pod)
	if e := envOf(pod.Spec.Containers[0], "ANTHROPIC_BASE_URL"); e == nil || e.Value != url {
		t.Fatal("confined executor did not receive the operator's gate URL")
	}
	hold, err := buildHoldPod(sess, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	assertConfinedPod(t, hold)
	if envOf(hold.Spec.Containers[0], "ANTHROPIC_BASE_URL") != nil {
		t.Fatal("a hold pod received a model gate URL")
	}
	ordinarySession, ordinaryTemplates := taskSession(), exampleTemplates(t)
	ordinary, err := r.sessionPod(ordinarySession, ordinaryTemplates, r.resolveCodexHost(ordinarySession, ordinaryTemplates))
	if err != nil {
		t.Fatal(err)
	}
	if envOf(ordinary.Spec.Containers[0], "ANTHROPIC_BASE_URL") != nil || envOf(ordinary.Spec.Containers[0], "CLAUDE_CODE_OAUTH_TOKEN") == nil {
		t.Fatal("model-gate configuration changed ordinary model credentials")
	}
}

func TestConfinedRescueAllowsFullExtraBundleAndKeepsPartialHome(t *testing.T) {
	s := taskSession()
	bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000014")
	s.Spec.Repo, s.Spec.OperatingMode = "haynes-ops", v1alpha1.OperatingModeSuspended
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace, UID: "fixture-pod"}}
	now := metav1.NewTime(time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC))
	report := goodReport(s.Name)
	extra := protocol.RepoRescue{
		Path: "/home/dev/repos/extra", FullBundle: true,
		UnpushedRefs: []protocol.Ref{{Name: "refs/heads/main", Commit: "cccc"}},
		Bundle: &protocol.RepoBundle{
			File: report.Bundle.Dir + "/extra.bundle", Verified: true,
			Refs: []protocol.BundleRef{{Name: "refs/heads/main", Source: "refs/heads/main", Commit: "cccc"}},
		},
	}
	report.Repos = append(report.Repos, extra)
	s.Status.Rescue, _ = verdict(s, pod, report, now)
	if s.Status.Rescue.Result != v1alpha1.RescueVerified {
		t.Fatalf("an offline bundle should count as preserved work: %+v", s.Status.Rescue)
	}
	report.OK = false
	report.Repos = append(report.Repos, protocol.RepoRescue{Path: "/home/dev/repos/refused", Error: "unverified Git storage"})
	s.Status.Rescue, _ = verdict(s, pod, report, now)
	if s.Status.Rescue.Result != v1alpha1.RescueFailed || s.Status.Rescue.LastBundle != report.Bundle.Manifest ||
		!strings.Contains(s.Status.Rescue.Message, "repos/refused") || volumeRemovalAllowed(s, false, true) == nil {
		t.Fatalf("partial rescue did not preserve HOME and the known bundle: %+v", s.Status.Rescue)
	}
}
