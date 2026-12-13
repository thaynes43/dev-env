package controller

import (
	"encoding/json"
	"errors"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/templates"
)

// Only construction calls these helpers. A flag change never updates, relabels,
// replaces or restarts a running pod. An explicit UID overrides envFrom.
func (r *Reconciler) applyCodexRemoteStop(pod *corev1.Pod, s *v1alpha1.AgentSession) error {
	if !r.CodexRemoteStopHosts.Names(s) {
		if r.CodexRemoteStopHosts.Lists(s) {
			log.Log.Info("codex-remote-stop-hosts name has no effect on this session: it is not a Codex remote host", "session", s.Name)
		}
		return nil
	}
	return markCodexRemoteStopPod(pod, s)
}

func markCodexRemoteStopPod(pod *corev1.Pod, s *v1alpha1.AgentSession) error {
	c := codexStopAgentContainer(pod)
	if s.UID == "" || c == nil {
		return errors.New("codex remote stop requires its Session UID and agent container")
	}
	if codexStopRecoveryEligible(s) {
		entry := codexStopInlineSession(c)
		if entry == nil {
			return errors.New("codex stop recovery requires the explicit inline session document")
		}
		doc, err := protocol.ParseSession([]byte(entry.Value))
		if err != nil || !codexStopEligibleDocument(doc, string(s.UID)) {
			return errors.New("codex stop recovery requires the owning private Codex remote session document")
		}
		doc.CodexStopRecovery = true
		data, err := json.Marshal(doc)
		if err != nil || len(data) > protocol.MaxSessionBytes {
			return errors.New("codex stop recovery session document exceeds the bounded transport")
		}
		entry.Value = string(data)
	}
	c.Env = append(c.Env, corev1.EnvVar{Name: protocol.CodexRemoteStopEnv, Value: string(s.UID)})
	return nil
}

func (r *Reconciler) holdPod(s *v1alpha1.AgentSession, t *templates.Templates) (*corev1.Pod, error) {
	pod, err := buildHoldPod(s, t)
	if err != nil {
		return nil, err
	}
	if err := r.applyCodexRemoteStop(pod, s); err != nil {
		return nil, err
	}
	return pod, nil
}
