package apiserver

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/templates"
)

const sessionResourceReadTimeout = 2 * time.Second

func mayReadSessionDiagnostics(kind callerKind) bool {
	switch kind {
	case kindHuman, kindClient, kindSession:
		return true
	default:
		return false
	}
}

func (s *Server) readResourcePod(ctx context.Context, sess *v1alpha1.AgentSession) []corev1.Pod {
	if s.Live == nil || sess.UID == "" {
		return nil
	}
	var pod corev1.Pod
	if s.Live.Get(ctx, client.ObjectKeyFromObject(sess), &pod) != nil {
		return nil
	}
	return []corev1.Pod{pod}
}

// projectResourceSizing joins independently verified sources. HOME claim data
// can outlive a pod. Actual usage must belong to this running container.
func projectResourceSizing(now time.Time, sess *v1alpha1.AgentSession, pod *corev1.Pod, claim *corev1.PersistentVolumeClaim, tmpl *templates.Templates, beforeProvisioning bool) (*apiv1.ResourceSizing, string) {
	requested, why := sessionRequestedResources(tmpl, sess, claim, beforeProvisioning)
	out := &apiv1.ResourceSizing{Requested: requested}
	if claim != nil {
		out.HomeClaim = homeClaimResources(claim)
	}
	if sess.HomeResizePending() {
		out.PendingHome = sess.Spec.HomeResize.Storage
	}
	phase := phaseOf(sess)
	if pod == nil || phase == string(v1alpha1.PhaseSuspended) || phase == string(v1alpha1.PhaseArchived) ||
		len(pod.Spec.Containers) > fleetResourcesMaxContainers || len(pod.Status.ContainerStatuses) > fleetResourcesMaxContainers {
		return out, why
	}
	var agent *corev1.Container
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "agent" {
			agent = &pod.Spec.Containers[i]
			break
		}
	}
	if agent == nil {
		return out, why
	}
	configured := &apiv1.ConfiguredResources{Compute: computeResources(&agent.Resources)}
	homeVolume := false
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == "tmp" && volume.EmptyDir != nil && volume.EmptyDir.SizeLimit != nil && volume.EmptyDir.SizeLimit.Sign() > 0 {
			configured.TmpLimit = volume.EmptyDir.SizeLimit.String()
		}
		if volume.PersistentVolumeClaim != nil && claim != nil && volume.PersistentVolumeClaim.ClaimName == claim.Name {
			for _, mount := range agent.VolumeMounts {
				if mount.Name == volume.Name && mount.MountPath == templates.HomePath {
					homeVolume = true
				}
			}
		}
	}
	if pod.Status.Phase == corev1.PodPending {
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
				configured.Pending = clip(condition.Reason, maxShort)
				break
			}
		}
	}
	configured.Differences = computeDifferences(requested, configured.Compute)
	if requested != nil && differentResource(requested.TmpLimit, configured.TmpLimit) {
		configured.Differences = append(configured.Differences, "/tmp limit")
	}
	out.Configured = configured
	if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		return out, why
	}
	for i := range pod.Status.ContainerStatuses {
		runtime := &pod.Status.ContainerStatuses[i]
		if runtime.Name != "agent" || runtime.State.Running == nil || runtime.State.Running.StartedAt.IsZero() ||
			(runtime.Started != nil && !*runtime.Started) {
			continue
		}
		homeMounted := claim != nil && homeVolume && claim.Status.Phase == corev1.ClaimBound &&
			claim.Spec.VolumeName != "" && !claim.CreationTimestamp.After(runtime.State.Running.StartedAt.Time)
		out.Actual = actualResources(now, sess.Status.Agent, pod, runtime, requested, homeMounted)
		break
	}
	return out, why
}

func actualResources(now time.Time, status *v1alpha1.AgentStatus, pod *corev1.Pod, runtime *corev1.ContainerStatus, requested *apiv1.RequestedResources, homeMounted bool) *apiv1.ActualResources {
	out := &apiv1.ActualResources{}
	if runtime.Resources != nil {
		compute := computeResources(runtime.Resources)
		out.Compute = &compute
		out.Differences = computeDifferences(requested, compute)
	}
	if status == nil || status.PodUID != string(pod.UID) {
		return out
	}
	started := runtime.State.Running.StartedAt.Truncate(time.Second)
	fresh := func(at time.Time) bool {
		// Kubernetes records the start at whole-second precision. A sample in
		// the same second could belong to the container that just restarted.
		return freshSessionReading(at, now) && at.Truncate(time.Second).After(started)
	}
	const bound = v1alpha1.MaxSessionResourceReading
	if m := status.SessionMemory; m != nil && fresh(m.ObservedAt.Time) && m.CurrentBytes >= 0 &&
		m.CurrentBytes <= bound && m.LimitBytes > 0 && m.LimitBytes <= bound {
		out.Memory = &apiv1.MemoryReading{
			WorkingSetBytes: m.CurrentBytes, LimitBytes: m.LimitBytes, ObservedAt: m.ObservedAt.Time,
			NearLimit: m.CurrentBytes*100 >= m.LimitBytes*85,
		}
		if requested != nil && requested.MemoryLimit != "" && !out.Memory.LimitMatches(requested.MemoryLimit) {
			out.Differences = append(out.Differences, "cgroup memory limit")
		}
	}
	if h := status.HomeHeadroom; homeMounted && h != nil && fresh(h.ObservedAt.Time) {
		bytes := projectHomeFigure(h.Bytes, 15, 3)
		inodes := projectHomeFigure(h.Inodes, 10, 2)
		if bytes != nil || inodes != nil {
			out.Home = &apiv1.HomeReading{ObservedAt: h.ObservedAt.Time, Bytes: bytes, Inodes: inodes}
		}
	}
	return out
}

func projectHomeFigure(f *v1alpha1.HomeHeadroomFigure, low, critical int64) *apiv1.HomeFigure {
	if f == nil || f.Total <= 0 || f.Total > v1alpha1.MaxSessionResourceReading || f.Available < 0 || f.Available > f.Total {
		return nil
	}
	out := &apiv1.HomeFigure{Total: f.Total, Available: f.Available}
	switch {
	case f.Available*100 < f.Total*critical:
		out.Pressure = apiv1.HomePressureCritical
	case f.Available*100 < f.Total*low:
		out.Pressure = apiv1.HomePressureLow
	}
	return out
}

func computeResources(r *corev1.ResourceRequirements) apiv1.ComputeResources {
	return apiv1.ComputeResources{
		CPURequest:    finiteComputeQuantity(r.Requests, corev1.ResourceCPU),
		CPULimit:      finiteComputeQuantity(r.Limits, corev1.ResourceCPU),
		MemoryRequest: finiteComputeQuantity(r.Requests, corev1.ResourceMemory),
		MemoryLimit:   finiteComputeQuantity(r.Limits, corev1.ResourceMemory),
	}
}

func finiteComputeQuantity(values corev1.ResourceList, name corev1.ResourceName) string {
	q := values[name]
	if q.Sign() <= 0 {
		return ""
	}
	return observeQuantity(values, name).Value
}

func computeDifferences(requested *apiv1.RequestedResources, measured apiv1.ComputeResources) []string {
	if requested == nil {
		return nil
	}
	var out []string
	for _, field := range []struct{ name, want, got string }{
		{"CPU request", requested.CPURequest, measured.CPURequest},
		{"CPU limit", requested.CPULimit, measured.CPULimit},
		{"memory request", requested.MemoryRequest, measured.MemoryRequest},
		{"memory limit", requested.MemoryLimit, measured.MemoryLimit},
	} {
		if differentResource(field.want, field.got) {
			out = append(out, field.name)
		}
	}
	return out
}

func differentResource(want, got string) bool {
	a, errA := resource.ParseQuantity(want)
	b, errB := resource.ParseQuantity(got)
	return errA == nil && errB == nil && a.Cmp(b) != 0
}
