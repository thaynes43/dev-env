package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/projectcanary"
)

const SuspendBeforeResizing = "Suspend the session before resizing it."

// ResizeWindowRefusal checks the stored half of the suspension proof. Both callers
// also check the pod name against the live API before writing.
func ResizeWindowRefusal(s *v1alpha1.AgentSession) string {
	if s.UID == "" || !s.DeletionTimestamp.IsZero() || s.Status.ArchivedAt != nil {
		return "Resize requires a retained session that is neither being reaped nor archived."
	}
	if s.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || s.Status.Phase != v1alpha1.PhaseSuspended || s.Status.PodName != "" {
		return SuspendBeforeResizing
	}
	if s.Spec.Caller != "" || s.Spec.Workspace != nil || s.Spec.ProjectCanary != nil || projectcanary.IsPilot(s) || budgetBound(s) {
		return "This session has a fixed launch or preservation contract and cannot be resized."
	}
	if codexStopPending(s) {
		return "Wait for the current stop operation to finish before resizing the session."
	}
	if h := s.Status.PrivateHistory; h != nil && (h.StopRequest != nil || h.Expiry != nil) {
		return "A private HOME stop or expiry is already recorded for this session."
	}
	if rescue := s.Status.Rescue; rescue != nil && !rescue.Superseded && rescue.Result == v1alpha1.RescueFailed &&
		rescue.Generation == s.Generation && rescue.NotificationKey != "" {
		return "Resolve the current rescue incident before resizing the session."
	}
	return ""
}

const ResizeHomeUnavailable = "Resize requires the session's original bound HOME claim."

var ErrResizeHomeUnavailable = errors.New("cannot verify the resized session's original bound HOME claim")

// CheckResizeOriginalHome uses the same volume binding checks as resume, but
// accepts a suspended Session already read live and fenced by the caller.
func CheckResizeOriginalHome(ctx context.Context, live client.Reader, s *v1alpha1.AgentSession, config *homeguard.Binding) error {
	b, err := homeguard.Select(config, s.Namespace, s.Name, string(s.UID), s.Annotations)
	if err != nil || b == nil {
		return err
	}
	return checkOriginalHomeVolumes(ctx, live, s, b, false)
}

// ReadResizeHome checks ownership against the live Session UID and any recorded
// retained-HOME identity. It never finds a claim via a mutable label.
func ReadResizeHome(ctx context.Context, live client.Reader, s *v1alpha1.AgentSession) (*corev1.PersistentVolumeClaim, error) {
	key := client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}
	var claim corev1.PersistentVolumeClaim
	if err := live.Get(ctx, key, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrResizeHomeUnavailable
		}
		return nil, err
	}
	if !MatchesSessionHome(s, &claim) || claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" {
		return nil, ErrResizeHomeUnavailable
	}
	return &claim, nil
}

// MatchesSessionHome checks the owned claim and every retained identity
// recorded on the Session. Pending claims can already carry a storage request.
func MatchesSessionHome(s *v1alpha1.AgentSession, claim *corev1.PersistentVolumeClaim) bool {
	if claim.UID == "" || claim.ResourceVersion == "" || !claim.DeletionTimestamp.IsZero() ||
		claim.Name != HomeClaimName(s.Name) || claim.Namespace != s.Namespace || !controlledBySessionObject(claim, s) {
		return false
	}
	if uid := s.ResizeHomeUID(); uid != "" && uid != string(claim.UID) {
		return false
	}
	if h := s.Status.PrivateHistory; h != nil && (h.HomeClaim != claim.Name || h.HomeUID != string(claim.UID)) {
		return false
	}
	if name, uid, recorded := codexStopRecordedHome(s); recorded && (name != claim.Name || uid != string(claim.UID)) {
		return false
	}
	return true
}

// PatchResizeHome changes only the request, against the same resource version
// read by the caller. Kubernetes admission checks StorageClass expansion and
// resource quotas on both the dry run and the actual write.
func PatchResizeHome(ctx context.Context, c client.Client, claim *corev1.PersistentVolumeClaim, size resource.Quantity, opts ...client.PatchOption) error {
	updated := claim.DeepCopy()
	updated.Spec.Resources.Requests[corev1.ResourceStorage] = size
	return c.Patch(ctx, updated, client.MergeFromWithOptions(claim, client.MergeFromWithOptimisticLock{}), opts...)
}

// HomeResizeAdmissionRefusal returns a concrete, bounded reason for a definite
// admission refusal. Other failures leave the durable request pending.
func HomeResizeAdmissionRefusal(err error) string {
	switch {
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		if strings.Contains(err.Error(), "storageclass that provisions the pvc must support resize") {
			return "The HOME claim must be dynamically provisioned by a storage class that allows expansion."
		}
		// Kubernetes may include a namespace, quota name or object name. Bound
		// this field before storing the message on the Session.
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			message := []rune(strings.Join(strings.Fields(status.Status().Message), " "))
			return string(message[:min(len(message), 256)])
		}
	}
	return ""
}

// HomeResizeLimitRefusal applies the same storage limit in the API and reconciler.
func HomeResizeLimitRefusal(size resource.Quantity, maximum *resource.Quantity) string {
	if maximum == nil {
		return "HOME growth is not enabled."
	}
	if size.Cmp(*maximum) > 0 {
		return "The requested HOME size exceeds the configured maximum."
	}
	return ""
}

func (r *Reconciler) reconcileHomeResize(ctx context.Context, cached *v1alpha1.AgentSession) (ctrl.Result, error) {
	var s v1alpha1.AgentSession
	key := client.ObjectKeyFromObject(cached)
	if err := r.APIReader.Get(ctx, key, &s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if s.UID != cached.UID || !s.HomeResizePending() {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	state, reason, err := r.applyHomeResize(ctx, &s)
	if err != nil {
		return ctrl.Result{}, err
	}
	before := s.DeepCopy()
	record := s.Spec.HomeResize
	record.State, record.Reason = state, reason
	err = r.Client.Patch(ctx, &s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	if state == v1alpha1.HomeResizeRequested {
		r.event(&s, corev1.EventTypeNormal, "Resize", "HomeResizeRequested", "Requested HOME storage "+record.Storage)
	} else {
		r.event(&s, corev1.EventTypeWarning, "Resize", "HomeResizeRefused", reason)
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *Reconciler) applyHomeResize(ctx context.Context, s *v1alpha1.AgentSession) (v1alpha1.SessionHomeResizeState, string, error) {
	if refusal := ResizeWindowRefusal(s); refusal != "" {
		return v1alpha1.HomeResizeRefused, refusal, nil
	}
	var pod corev1.Pod
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &pod)
	if err == nil {
		return v1alpha1.HomeResizeRefused, SuspendBeforeResizing, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", "", err
	}
	claim, err := ReadResizeHome(ctx, r.APIReader, s)
	if errors.Is(err, ErrResizeHomeUnavailable) {
		return v1alpha1.HomeResizeRefused, ResizeHomeUnavailable, nil
	}
	if err != nil {
		return "", "", err
	}

	record := s.Spec.HomeResize
	if string(claim.UID) != record.ClaimUID {
		return v1alpha1.HomeResizeRefused, "The original HOME claim changed before expansion.", nil
	}
	// For configured original-HOME sessions, check the complete binding before
	// patching as well as when resize is admitted and on the normal resume path.
	if err := CheckResizeOriginalHome(ctx, r.APIReader, s, r.OriginalHome); err != nil {
		if errors.Is(err, homeguard.ErrUnsafe) {
			return v1alpha1.HomeResizeRefused, "The original HOME binding cannot be verified.", nil
		}
		return "", "", err
	}
	size, sizeErr := resource.ParseQuantity(record.Storage)
	previous, prevErr := resource.ParseQuantity(record.Previous)
	if sizeErr != nil || prevErr != nil || previous.Sign() <= 0 || size.Cmp(previous) <= 0 {
		return v1alpha1.HomeResizeRefused, "The recorded HOME resize is not a valid increase.", nil
	}
	if refusal := HomeResizeLimitRefusal(size, r.HomeResizeMaximum); refusal != "" {
		return v1alpha1.HomeResizeRefused, refusal, nil
	}
	current := claim.Spec.Resources.Requests.Storage()
	if current.Cmp(size) >= 0 {
		// A prior write may have succeeded before the result was recorded.
		return v1alpha1.HomeResizeRequested, "", nil
	}
	if current.Cmp(previous) != 0 {
		return v1alpha1.HomeResizeRefused, "The HOME storage request changed before expansion.", nil
	}
	if err := PatchResizeHome(ctx, r.Client, claim, size); err != nil {
		if reason := HomeResizeAdmissionRefusal(err); reason != "" {
			return v1alpha1.HomeResizeRefused, reason, nil
		}
		return "", "", err
	}
	return v1alpha1.HomeResizeRequested, "", nil
}
