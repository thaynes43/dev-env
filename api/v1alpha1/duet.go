package v1alpha1

import "time"

const (
	DuetServiceAccount = "dev-env-system/dev-env-claude-duet"

	// AnnotationCapacityParentUID binds a bounded worker to its parent Session.
	AnnotationCapacityParentUID = LabelPrefix + "caller-capacity-parent-uid"
	// AnnotationDuetRun identifies a coordinator's run after a resume.
	// A worker carries the value it was admitted under. The first run has no value.
	AnnotationDuetRun = LabelPrefix + "duet-run"
	// AnnotationDuetCoordinatorUID is set on confined executor Pods. It
	// binds a worker to its coordinator even after the worker Session is gone.
	// A coordinator executor carries its own Session UID.
	AnnotationDuetCoordinatorUID = LabelPrefix + "duet-coordinator-uid"
)

func (s *AgentSession) IsConfinedCoordinator() bool {
	return s.Spec.Confined && s.Spec.Parent == DuetServiceAccount
}

func (s *AgentSession) OwnsConfinedWorker(worker *AgentSession) bool {
	return s.IsConfinedCoordinator() && s.UID != "" && worker.Spec.Confined && worker.UID != "" &&
		worker.Spec.Parent == s.Name && worker.Namespace == s.Namespace &&
		worker.Annotations[AnnotationCapacityParentUID] == string(s.UID)
}

// ConfinedDeadline uses Kubernetes object creation time and the immutable limit.
// Queueing, suspending and resuming all spend the same wall-clock budget.
func (s *AgentSession) ConfinedDeadline() time.Time {
	if !s.Spec.Confined || s.CreationTimestamp.IsZero() || s.Spec.Limits == nil ||
		s.Spec.Limits.Timeout == nil || s.Spec.Limits.Timeout.Duration <= 0 {
		return time.Time{}
	}
	return s.CreationTimestamp.Add(s.Spec.Limits.Timeout.Duration)
}
