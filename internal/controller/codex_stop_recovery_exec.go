package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/podexec"
)

const (
	codexStopTini         = "/usr/local/bin/tini"
	codexStopGit          = "/usr/bin/git"
	codexStopProbeTimeout = 15 * time.Second
)

var (
	errCodexStopExecTarget = errors.New("recovery exec requires an owned, explicitly named Codex stop pod with protected image paths")
	errCodexStopReceipt    = errors.New("the Codex stop rescue receipt does not match the operation and pod")
)

// CodexStopPodNamed reads the construction decision from the actual pod. The
// live stop-name flag has no bearing on this already constructed pod.
func CodexStopPodNamed(s *v1alpha1.AgentSession, p *corev1.Pod) bool {
	if !codexStopRecoveryEligible(s) ||
		s.UID == "" || p == nil || p.Namespace != s.Namespace || p.Name != s.Name {
		return false
	}
	owner := metav1.GetControllerOf(p)
	if owner == nil || owner.APIVersion != v1alpha1.GroupVersion.String() || owner.Kind != "AgentSession" || owner.Name != s.Name || owner.UID != s.UID {
		return false
	}
	if !codexStopDecision(p, string(s.UID)) {
		return false
	}
	session := codexStopInlineSession(codexStopAgentContainer(p))
	if session == nil {
		return false
	}
	doc, err := protocol.ParseSession([]byte(session.Value))
	return err == nil && doc.CodexStopRecovery && codexStopEligibleDocument(doc, string(s.UID))
}

func codexStopRecoveryEligible(s *v1alpha1.AgentSession) bool {
	return s != nil && codexworkbench.IsHost(s) && s.Spec.Workspace == nil && s.Status.PrivateHistory == nil
}

func codexStopEligibleDocument(doc protocol.Session, uid string) bool {
	return doc.SessionUID == uid && doc.Agent == protocol.AgentCodex && doc.Mode == protocol.ModeRemote &&
		doc.Workspace == nil && !doc.PrivateHistoryRetained
}

// The empty file selector keeps envFrom from redirecting agentd away from the
// same explicit inline document the controller observes.
func codexStopInlineSession(c *corev1.Container) *corev1.EnvVar {
	var session *corev1.EnvVar
	fileDisabled := false
	for i := range c.Env {
		entry := &c.Env[i]
		switch entry.Name {
		case protocol.SessionEnv:
			if session != nil || entry.ValueFrom != nil {
				return nil
			}
			session = entry
		case protocol.SessionFileEnv:
			if fileDisabled || entry.ValueFrom != nil || entry.Value != "" {
				return nil
			}
			fileDisabled = true
		}
	}
	if !fileDisabled {
		return nil
	}
	return session
}

func codexStopDecision(p *corev1.Pod, uid string) bool {
	c := codexStopAgentContainer(p)
	if c == nil || uid == "" {
		return false
	}
	matches := false
	for _, entry := range c.Env {
		if entry.Name != protocol.CodexRemoteStopEnv {
			continue
		}
		if matches || entry.ValueFrom != nil || entry.Value != uid {
			return false
		}
		matches = true
	}
	return matches
}

func codexStopAgentContainer(p *corev1.Pod) *corev1.Container {
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == ContainerName {
			return &p.Spec.Containers[i]
		}
	}
	return nil
}

func codexStopProtectedExec(p *corev1.Pod) bool {
	c := codexStopAgentContainer(p)
	if c == nil || c.SecurityContext == nil || c.SecurityContext.ReadOnlyRootFilesystem == nil ||
		!*c.SecurityContext.ReadOnlyRootFilesystem || c.SecurityContext.AllowPrivilegeEscalation == nil ||
		*c.SecurityContext.AllowPrivilegeEscalation {
		return false
	}
	overlaps := func(mount string) bool {
		mount = path.Clean(mount)
		for _, executable := range []string{podexec.AgentdPath, codexStopTini, codexStopGit, "/bin", "/usr/bin", "/lib", "/lib64", "/usr/lib", "/usr/lib64", "/usr/share/git-core", "/etc/ld.so.preload", "/etc/ld.so.cache"} {
			if mount == "/" || mount == executable || strings.HasPrefix(executable, mount+"/") || strings.HasPrefix(mount, executable+"/") {
				return true
			}
		}
		return false
	}
	for _, m := range c.VolumeMounts {
		if overlaps(m.MountPath) {
			return false
		}
	}
	for _, m := range c.VolumeDevices {
		if overlaps(m.DevicePath) {
			return false
		}
	}
	return true
}

type codexStopImageObservation struct {
	specImage, imageID string
	restarts           int32
}

func codexStopObservedImage(p *corev1.Pod) codexStopImageObservation {
	for _, st := range p.Status.ContainerStatuses {
		if st.Name == ContainerName {
			return codexStopImageObservation{specImage: codexStopAgentContainer(p).Image, imageID: st.ImageID, restarts: st.RestartCount}
		}
	}
	return codexStopImageObservation{}
}

// CodexStopProbe carries the identity the protected version answer actually
// describes. ImageID is an observation, never a guessed manifest digest.
type CodexStopProbe struct {
	Version               protocol.CodexStopVersion
	PodImage              string
	ImageID               string
	ContainerRestartCount int32
	VerifiedAt            time.Time
}

// ProbeCodexStopRecovery probes by name but accepts a capability only when
// fresh before and after reads describe the same owned target and image. The
// caller resolves the pullable manifest and confirms the durable binding before
// it can dispatch a stop.
func (e *ExecRescuer) ProbeCodexStopRecovery(ctx context.Context, reader client.Reader, s *v1alpha1.AgentSession, pod *corev1.Pod) (CodexStopProbe, error) {
	var before, after corev1.Pod
	key := client.ObjectKeyFromObject(pod)
	if err := reader.Get(ctx, key, &before); err != nil || pod.UID == "" || before.UID != pod.UID ||
		!CodexStopPodNamed(s, &before) || !codexStopProtectedExec(&before) {
		return CodexStopProbe{}, errCodexStopExecTarget
	}
	observed := codexStopObservedImage(&before)
	stdout := &cappedBuffer{max: protocol.MaxCodexStopVersionBytes}
	probeCtx, cancel := context.WithTimeout(ctx, codexStopProbeTimeout)
	runErr := e.exec.Run(probeCtx, key.Namespace, key.Name, ContainerName, []string{podexec.AgentdPath, "version", "--format=json"}, nil, stdout, io.Discard)
	cancel()
	// Use the reconcile context to confirm the target even when exec timed out.
	if err := reader.Get(ctx, key, &after); err != nil || after.UID != before.UID ||
		!CodexStopPodNamed(s, &after) || !codexStopProtectedExec(&after) || codexStopObservedImage(&after) != observed {
		return CodexStopProbe{}, errCodexStopExecTarget
	}
	if runErr != nil || stdout.err != nil {
		return CodexStopProbe{}, errors.New("could not read protected agentd recovery capability")
	}
	version, err := protocol.ParseCodexStopVersion(stdout.Bytes())
	if err != nil {
		return CodexStopProbe{}, err
	}
	return CodexStopProbe{
		Version: version, PodImage: observed.specImage, ImageID: observed.imageID,
		ContainerRestartCount: observed.restarts, VerifiedAt: time.Now().UTC(),
	}, nil
}

// RescueCodexStop dispatches only the explicit binding supplied by the caller.
// The caller must confirm its durable intent and reread the pod after exec.
func (e *ExecRescuer) RescueCodexStop(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod, binding protocol.CodexStopBinding) (protocol.RescueReport, error) {
	if !CodexStopPodNamed(s, pod) || !binding.Valid() || binding.SessionUID != string(s.UID) || binding.PodUID != string(pod.UID) {
		return protocol.RescueReport{}, errCodexStopExecTarget
	}
	command := []string{podexec.AgentdPath, "ctl", "rescue", "--stop-agent",
		"--codex-stop-operation", binding.OperationID, "--expected-session-uid", binding.SessionUID, "--expected-pod-uid", binding.PodUID}
	rep, err := e.rescueCodexStop(ctx, pod, command)
	if err != nil {
		return protocol.RescueReport{}, err
	}
	if !codexStopReportMatches(rep, binding) {
		return protocol.RescueReport{}, errCodexStopReceipt
	}
	return rep, nil
}

func codexStopReportMatches(rep protocol.RescueReport, binding protocol.CodexStopBinding) bool {
	return rep.Agent != nil && !rep.Agent.Running && rep.Agent.CodexRemoteStop != nil && *rep.Agent.CodexRemoteStop == binding.Receipt()
}

func (e *ExecRescuer) rescueCodexStop(ctx context.Context, pod *corev1.Pod, command []string) (protocol.RescueReport, error) {
	if !codexStopProtectedExec(pod) {
		return protocol.RescueReport{}, errCodexStopExecTarget
	}
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	stdout, stderr := &cappedBuffer{max: maxReport}, &cappedBuffer{max: 64 << 10}
	err := e.exec.Run(ctx, pod.Namespace, pod.Name, ContainerName, command, nil, stdout, stderr)
	if stdout.err == nil && len(stdout.Bytes()) != 0 && !json.Valid(stdout.Bytes()) {
		return protocol.RescueReport{}, errors.New("unreadable Codex stop rescue report")
	}
	return parseRescueOutput(stdout, stderr.String(), err)
}
