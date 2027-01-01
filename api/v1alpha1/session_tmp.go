package v1alpha1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Fresh uses the session resource readings' three-minute age and one-minute
// clock-skew budgets.
func (r *SessionTmpStatus) Fresh(now time.Time) bool {
	return r != nil && r.UsedBytes >= 0 && r.UsedBytes <= MaxSessionResourceReading &&
		r.LimitBytes > 0 && r.LimitBytes <= MaxSessionTmp &&
		!r.ObservedAt.IsZero() && !r.ObservedAt.After(now.Add(time.Minute)) && now.Sub(r.ObservedAt.Time) <= 3*time.Minute
}

// SessionTmpForPod exposes a reading only for the pod that reported it and
// while the session still owns that running pod.
func (s *AgentSession) SessionTmpForPod(pod *corev1.Pod, now time.Time) *SessionTmpStatus {
	a := s.Status.Agent
	if a == nil || a.PodUID == "" || !a.SessionTmp.Fresh(now) || !s.DeletionTimestamp.IsZero() ||
		s.Status.Phase == PhaseSuspended || s.Status.Phase == PhaseArchived ||
		pod == nil || string(pod.UID) != a.PodUID || pod.Name != s.Name || pod.Namespace != s.Namespace ||
		pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() || pod.Labels[LabelHold] == "true" {
		return nil
	}
	ref := metav1.GetControllerOfNoCopy(pod)
	if s.UID == "" || ref == nil || ref.UID != s.UID || ref.Name != s.Name || ref.Kind != "AgentSession" || ref.APIVersion != GroupVersion.String() {
		return nil
	}
	return a.SessionTmp
}
