package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/exec"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

type codexStopExecFunc func(context.Context, string, string, string, []string, io.Reader, io.Writer, io.Writer) error

func (f codexStopExecFunc) Run(ctx context.Context, ns, pod, container string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return f(ctx, ns, pod, container, argv, stdin, stdout, stderr)
}

type codexStopReaderFunc struct {
	client.Reader
	get func(*corev1.Pod)
}

func (r codexStopReaderFunc) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	r.get(obj.(*corev1.Pod))
	return nil
}

func codexStopExecFixture() (*v1alpha1.AgentSession, *corev1.Pod) {
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "proof-host", Namespace: "dev-agents", UID: "source-session"},
		Spec:       v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote},
	}
	doc, _ := json.Marshal(protocol.Session{
		CodexStopRecovery: true, SessionUID: string(s.UID), Name: s.Name,
		Repo: "dev-env", Agent: protocol.AgentCodex, Mode: protocol.ModeRemote, Model: "gpt-6.3-astra",
	})
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: s.Name, Namespace: s.Namespace, UID: "source-pod", OwnerReferences: []metav1.OwnerReference{ownerRef(s)},
			Labels: map[string]string{v1alpha1.LabelAgent: string(s.Spec.Agent), v1alpha1.LabelMode: string(s.Spec.Mode)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: ContainerName, Image: "agent:v2.114.0",
			Env: []corev1.EnvVar{
				{Name: protocol.CodexRemoteStopEnv, Value: string(s.UID)},
				{Name: protocol.SessionEnv, Value: string(doc)},
				{Name: protocol.SessionFileEnv, Value: ""},
			},
			SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: ptr.To(true), AllowPrivilegeEscalation: ptr.To(false)},
			VolumeMounts:    []corev1.VolumeMount{{MountPath: "/home/dev"}},
		}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: ContainerName, ImageID: "fixture-image"}}},
	}
	return s, p
}

func TestCodexStopPodConstructionDecision(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.AgentSession, *corev1.Pod)
	}{
		{"shared workspace", func(s *v1alpha1.AgentSession, _ *corev1.Pod) {
			s.Spec.Workspace = new(v1alpha1.WorkspaceSpec)
		}},
		{"private history", func(s *v1alpha1.AgentSession, _ *corev1.Pod) {
			s.Status.PrivateHistory = new(v1alpha1.PrivateHistoryStatus)
		}},
		{"task", func(s *v1alpha1.AgentSession, _ *corev1.Pod) { s.Spec.Mode = v1alpha1.ModeTask }},
		{"different namespace", func(s *v1alpha1.AgentSession, _ *corev1.Pod) { s.Namespace = "other" }},
		{"different owner", func(_ *v1alpha1.AgentSession, p *corev1.Pod) { p.OwnerReferences[0].UID = "other" }},
		{"envFrom", func(_ *v1alpha1.AgentSession, p *corev1.Pod) {
			p.Spec.Containers[0].Env = nil
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "host"}}}}
		}},
		{"valueFrom", func(_ *v1alpha1.AgentSession, p *corev1.Pod) {
			p.Spec.Containers[0].Env[0].ValueFrom = &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}
		}},
		{"mismatched UID", func(_ *v1alpha1.AgentSession, p *corev1.Pod) { p.Spec.Containers[0].Env[0].Value = "other" }},
		{"legacy construction without recovery document", func(_ *v1alpha1.AgentSession, p *corev1.Pod) {
			p.Spec.Containers[0].Env = p.Spec.Containers[0].Env[:1]
		}},
		{"duplicate", func(_ *v1alpha1.AgentSession, p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.Env = append(c.Env, c.Env[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := codexStopExecFixture()
			if !CodexStopPodNamed(s, p) {
				t.Fatal("fixture's immutable decision was ignored")
			}
			tc.edit(s, p)
			if CodexStopPodNamed(s, p) {
				t.Fatal("ineligible pod inherited stop decision")
			}
		})
	}
}

func TestCodexStopBoundRescueRequiresRecoveryDocument(t *testing.T) {
	valueFrom := &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}
	for _, tc := range []struct {
		name     string
		document func(*protocol.Session)
		env      func([]corev1.EnvVar) []corev1.EnvVar
	}{
		{name: "older operator without recovery bit", document: func(doc *protocol.Session) {
			doc.CodexStopRecovery = false
		}},
		{name: "different session in document", document: func(doc *protocol.Session) {
			doc.SessionUID = "different-session"
		}},
		{name: "different agent in document", document: func(doc *protocol.Session) {
			doc.Agent, doc.Model = protocol.AgentClaude, "claude-opus-5-5"
		}},
		{name: "local mode in document", document: func(doc *protocol.Session) {
			doc.Mode = protocol.ModeLocal
		}},
		{name: "workspace in document", document: func(doc *protocol.Session) {
			doc.Workspace = &protocol.WorkspaceBinding{ID: "fixture", SessionUID: doc.SessionUID}
		}},
		{name: "retained history in document", document: func(doc *protocol.Session) {
			doc.PrivateHistoryRetained = true
		}},
		{name: "missing file selector", env: func(env []corev1.EnvVar) []corev1.EnvVar {
			return env[:2]
		}},
		{name: "nonempty file selector", env: func(env []corev1.EnvVar) []corev1.EnvVar {
			env[2].Value = "/fixture/session.json"
			return env
		}},
		{name: "file selector from field", env: func(env []corev1.EnvVar) []corev1.EnvVar {
			env[2].ValueFrom = valueFrom
			return env
		}},
		{name: "duplicate file selector", env: func(env []corev1.EnvVar) []corev1.EnvVar {
			return append(env, env[2])
		}},
		{name: "duplicate inline document", env: func(env []corev1.EnvVar) []corev1.EnvVar {
			return append(env, env[1])
		}},
		{name: "inline document from field", env: func(env []corev1.EnvVar) []corev1.EnvVar {
			env[1].Value = ""
			env[1].ValueFrom = valueFrom
			return env
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pod := codexStopExecFixture()
			if !CodexStopPodNamed(s, pod) {
				t.Fatal("fixture is missing the recovery construction decision")
			}
			c := &pod.Spec.Containers[0]
			if tc.document != nil {
				doc, err := protocol.ParseSession([]byte(c.Env[1].Value))
				if err != nil {
					t.Fatal(err)
				}
				tc.document(&doc)
				data, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := protocol.ParseSession(data); err != nil {
					t.Fatalf("test must preserve a valid inline document: %v", err)
				}
				c.Env[1].Value = string(data)
			} else {
				c.Env = tc.env(c.Env)
				if codexStopInlineSession(c) != nil {
					t.Error("ambiguous session environment selected an inline document")
				}
			}
			if CodexStopPodNamed(s, pod) {
				t.Error("pod qualified as named for a bound stop")
			}
			e := &ExecRescuer{exec: codexStopExecFunc(func(context.Context, string, string, string, []string, io.Reader, io.Writer, io.Writer) error {
				t.Fatal("pod reached bound stop exec without the recovery construction decision")
				return nil
			})}
			binding := protocol.CodexStopBinding{
				OperationID: "62cd2664-1c33-4c7f-9d3a-048a5cdc25ae", SessionUID: string(s.UID), PodUID: string(pod.UID),
			}
			if _, err := e.RescueCodexStop(t.Context(), s, pod, binding); !errors.Is(err, errCodexStopExecTarget) {
				t.Fatalf("bound stop refusal = %v", err)
			}
		})
	}
}

func TestCodexStopGitRefusalStatusKeepsSubsectionMasked(t *testing.T) {
	const masked = "url.<subsection>.insteadof"
	rep := cleanReport("s1")
	rep.OK, rep.CleanAndPushed = false, false
	rep.Repos[0].Worktrees = nil
	// Agentd's real Git fixture covers the masking before this wire report.
	rep.Repos[0].Error = `the Codex stop rescue refused an unverified Git configuration or worktree: Git config key "` + masked + `"`

	status, reason := verdictFor(rep)
	if status.Result != v1alpha1.RescueFailed || reason != "RepoError" || !strings.Contains(status.Message, masked) {
		t.Fatalf("Git policy refusal did not reach status: %+v, reason %q", status, reason)
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "fixture-token.12345") {
		t.Error("rescue status exposed the Git config subsection")
	}
}

func TestCodexStopFeatureExecNeverResolvesHomeShims(t *testing.T) {
	s, pod := codexStopExecFixture()
	binding := protocol.CodexStopBinding{
		OperationID: "62cd2664-1c33-4c7f-9d3a-048a5cdc25ae", SessionUID: string(s.UID), PodUID: string(pod.UID),
	}
	receipt := binding.Receipt()
	for _, test := range []struct {
		name   string
		wants  []string
		invoke func(*ExecRescuer) error
	}{
		{"legacy named", []string{"/usr/local/bin/agentd", "ctl", "rescue", "--stop-agent"}, func(e *ExecRescuer) error {
			withChangedLabels := pod.DeepCopy()
			withChangedLabels.Labels = nil
			_, err := e.Rescue(t.Context(), withChangedLabels)
			return err
		}},
		{"bound", []string{"/usr/local/bin/agentd", "ctl", "rescue", "--stop-agent", "--codex-stop-operation", binding.OperationID, "--expected-session-uid", binding.SessionUID, "--expected-pod-uid", binding.PodUID}, func(e *ExecRescuer) error {
			_, err := e.RescueCodexStop(t.Context(), s, pod, binding)
			return err
		}},
		{"legacy unnamed", []string{"/usr/local/bin/agentd", "ctl", "rescue", "--stop-agent"}, func(e *ExecRescuer) error {
			old := pod.DeepCopy()
			old.Spec.Containers[0].Env = nil
			_, err := e.Rescue(t.Context(), old)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := &ExecRescuer{timeout: RescueTimeout, exec: codexStopExecFunc(func(_ context.Context, ns, name, container string, got []string, stdin io.Reader, stdout, _ io.Writer) error {
				if !slices.Equal(got, test.wants) || stdin != nil || ns != pod.Namespace || name != pod.Name || container != ContainerName {
					t.Fatalf("exec target = %s/%s/%s %q, stdin %v", ns, name, container, got, stdin)
				}
				result := protocol.RescueReport{Session: s.Name, Stamp: "20261213-0100", Agent: &protocol.AgentStop{}}
				if test.name == "bound" {
					result.Agent.CodexRemoteStop = &receipt
				}
				if err := json.NewEncoder(stdout).Encode(result); err != nil {
					t.Fatal(err)
				}
				return exec.CodeExitError{Code: 1, Err: errors.New("completed Git rescue failed")}
			})}
			if err := test.invoke(e); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, tc := range []struct {
		name string
		edit func(*corev1.Container)
	}{
		{"writable root", func(c *corev1.Container) { c.SecurityContext.ReadOnlyRootFilesystem = ptr.To(false) }},
		{"privilege escalation", func(c *corev1.Container) { c.SecurityContext.AllowPrivilegeEscalation = ptr.To(true) }},
		{"agentd shadow", func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{MountPath: "/usr/local/bin/agentd", SubPath: "shim"})
		}},
		{"parent shadow", func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{MountPath: "/usr/local"})
		}},
		{"Git shadow", func(c *corev1.Container) {
			c.VolumeDevices = []corev1.VolumeDevice{{DevicePath: "/usr/bin/git"}}
		}},
		{"library directory shadow", func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{MountPath: "/usr/lib"})
		}},
		{"preload file shadow", func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{MountPath: "/etc/ld.so.preload", SubPath: "preload"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mounted := pod.DeepCopy()
			tc.edit(&mounted.Spec.Containers[0])
			e := &ExecRescuer{exec: codexStopExecFunc(func(context.Context, string, string, string, []string, io.Reader, io.Writer, io.Writer) error {
				t.Fatal("exec used an unprotected image")
				return nil
			})}
			if _, err := e.Rescue(t.Context(), mounted); !errors.Is(err, errCodexStopExecTarget) {
				t.Fatal(err)
			}
		})
	}
}

func TestCodexStopProbeRequiresProtectedSameTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
		answer string
		err    error
	}{
		{name: "valid development answer", answer: `{"binary":"agentd","version":"dev","codexStopRecovery":1}`},
		{name: "restarted", change: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount++ }},
		{name: "different pod", change: func(p *corev1.Pod) { p.UID = "replacement" }},
		{name: "decision changed", change: func(p *corev1.Pod) { p.Spec.Containers[0].Env = nil }},
		{name: "image changed", change: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ImageID = "other" }},
		{name: "protected mount changed", change: func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{MountPath: "/usr/lib"})
		}},
		{name: "legacy plain answer", answer: "agentd v2.109.0 (commit 4576341cafd2, go1.27.1, linux/amd64)"},
		{name: "legacy extra-argument rejection", err: exec.CodeExitError{Code: 2, Err: errors.New("old agent usage")}},
		{name: "oversize", answer: `{"binary":"agentd","version":"dev","codexStopRecovery":1}` + strings.Repeat(" ", 4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pod := codexStopExecFixture()
			reads := 0
			reader := codexStopReaderFunc{get: func(cur *corev1.Pod) {
				reads++
				pod.DeepCopyInto(cur)
				if reads == 2 && tc.change != nil {
					tc.change(cur)
				}
			}}
			e := &ExecRescuer{exec: codexStopExecFunc(func(ctx context.Context, _, _, _ string, got []string, stdin io.Reader, stdout, stderr io.Writer) error {
				due, ok := ctx.Deadline()
				buf, capped := stdout.(*cappedBuffer)
				if !capped || buf.max != 4096 {
					t.Fatalf("probe output writer does not enforce the 4 KiB cap")
				}
				if !ok || time.Until(due) > 15*time.Second || reads != 1 || !slices.Equal(got, []string{"/usr/local/bin/agentd", "version", "--format=json"}) || stdin != nil || stderr != io.Discard {
					t.Fatalf("probe target=%q, reads=%d, timeout=%v", got, reads, time.Until(due))
				}
				answer := tc.answer
				if answer == "" {
					answer = `{"binary":"agentd","version":"dev","codexStopRecovery":1}`
				}
				_, _ = io.WriteString(stdout, answer)
				return tc.err
			})}
			got, err := e.ProbeCodexStopRecovery(t.Context(), reader, s, pod)
			if tc.name == "valid development answer" {
				if err != nil || got.Version.CodexStopRecovery != 1 || got.ImageID != "fixture-image" || got.PodImage != pod.Spec.Containers[0].Image || reads != 2 {
					t.Fatalf("probe = %+v, %v; reads=%d", got, err, reads)
				}
			} else if err == nil {
				t.Fatalf("probe qualified %s: %+v", tc.name, got)
			}
		})
	}
}

func TestCodexStopBoundRescueRequiresMatchingReceipt(t *testing.T) {
	s, pod := codexStopExecFixture()
	binding := protocol.CodexStopBinding{
		OperationID: "62cd2664-1c33-4c7f-9d3a-048a5cdc25ae", SessionUID: string(s.UID), PodUID: string(pod.UID),
	}
	for _, test := range []struct {
		name string
		edit func(*protocol.RescueReport)
	}{
		{"missing agent", func(r *protocol.RescueReport) { r.Agent = nil }},
		{"agent still running", func(r *protocol.RescueReport) { r.Agent.Running = true }},
		{"missing receipt", func(r *protocol.RescueReport) { r.Agent.CodexRemoteStop = nil }},
		{"wrong version", func(r *protocol.RescueReport) { r.Agent.CodexRemoteStop.Version++ }},
		{"wrong operation", func(r *protocol.RescueReport) { r.Agent.CodexRemoteStop.OperationID = "older" }},
		{"wrong session", func(r *protocol.RescueReport) { r.Agent.CodexRemoteStop.SessionUID = "other" }},
		{"wrong pod", func(r *protocol.RescueReport) { r.Agent.CodexRemoteStop.PodUID = "original-uid" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := &ExecRescuer{timeout: RescueTimeout, exec: codexStopExecFunc(func(_ context.Context, _, _, _ string, _ []string, _ io.Reader, stdout, _ io.Writer) error {
				receipt := binding.Receipt()
				r := protocol.RescueReport{Session: pod.Name, Stamp: "fixture-stamp", Agent: &protocol.AgentStop{CodexRemoteStop: &receipt}}
				test.edit(&r)
				return json.NewEncoder(stdout).Encode(r)
			})}
			got, err := e.RescueCodexStop(t.Context(), s, pod, binding)
			if err == nil || got.Agent != nil {
				t.Fatalf("contradictory report accepted: %+v, %v", got, err)
			}
		})
	}
	for _, test := range []struct {
		name string
		edit func(*protocol.CodexStopBinding)
	}{
		{"invalid syntax", func(b *protocol.CodexStopBinding) { b.OperationID = "malformed" }},
		{"wrong session", func(b *protocol.CodexStopBinding) { b.SessionUID = "other" }},
		{"wrong pod", func(b *protocol.CodexStopBinding) { b.PodUID = "original" }},
	} {
		t.Run("request/"+test.name, func(t *testing.T) {
			e := &ExecRescuer{exec: codexStopExecFunc(func(context.Context, string, string, string, []string, io.Reader, io.Writer, io.Writer) error {
				t.Fatal("invalid binding reached exec")
				return nil
			})}
			bad := binding
			test.edit(&bad)
			if _, err := e.RescueCodexStop(t.Context(), s, pod, bad); !errors.Is(err, errCodexStopExecTarget) {
				t.Fatal(err)
			}
		})
	}
}

func TestCodexStopRejectsTrailingRescueData(t *testing.T) {
	s, pod := codexStopExecFixture()
	binding := protocol.CodexStopBinding{
		OperationID: "62cd2664-1c33-4c7f-9d3a-048a5cdc25ae", SessionUID: string(s.UID), PodUID: string(pod.UID),
	}
	e := &ExecRescuer{timeout: RescueTimeout, exec: codexStopExecFunc(func(_ context.Context, _, _, _ string, _ []string, _ io.Reader, stdout, _ io.Writer) error {
		receipt := binding.Receipt()
		report := protocol.RescueReport{Session: s.Name, Stamp: "fixture", Agent: &protocol.AgentStop{CodexRemoteStop: &receipt}}
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			return err
		}
		_, err := io.WriteString(stdout, "{}")
		return err
	})}
	if got, err := e.RescueCodexStop(t.Context(), s, pod, binding); err == nil || got.Agent != nil {
		t.Fatalf("accepted additional rescue data: report=%+v, error=%v", got, err)
	}
}

type codexStopProbeDeadlineReader struct {
	client.Reader
	pod *corev1.Pod
}

func (r codexStopProbeDeadlineReader) Get(ctx context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.pod.DeepCopyInto(obj.(*corev1.Pod))
	return nil
}

func TestCodexStopProbeTimeoutStillConfirmsFallbackTarget(t *testing.T) {
	s, pod := codexStopExecFixture()
	e := &ExecRescuer{exec: codexStopExecFunc(func(ctx context.Context, _, _, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			t.Fatal("the protected version command had no deadline")
		}
		return context.DeadlineExceeded
	})}
	_, err := e.ProbeCodexStopRecovery(t.Context(), codexStopProbeDeadlineReader{pod: pod}, s, pod)
	if err == nil || errors.Is(err, errCodexStopExecTarget) {
		t.Fatalf("a timed-out probe misclassified its unchanged fallback target: %v", err)
	}
}
