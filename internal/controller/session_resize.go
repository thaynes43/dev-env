package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/templates"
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
	if refusal := SessionResizeContractRefusal(s); refusal != "" {
		return refusal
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

// SessionResizeContractRefusal applies even after the session is suspended.
func SessionResizeContractRefusal(s *v1alpha1.AgentSession) string {
	if s.Spec.Caller != "" || s.Spec.Workspace != nil || s.Spec.ProjectCanary != nil || projectcanary.IsPilot(s) || budgetBound(s) {
		return "This session has a fixed launch or preservation contract and cannot be resized."
	}
	return ""
}

const ResizeHomeUnavailable = "Resize requires the session's original bound HOME claim."

var ErrResizeHomeUnavailable = errors.New("cannot verify the resized session's original bound HOME claim")
var ErrResizeHomeMissing = errors.New("the recorded HOME claim is missing")

func MissingResizeHomeMessage(s *v1alpha1.AgentSession) string {
	return fmt.Sprintf("The recorded HOME claim %s is gone. The session needs HOME recovery before it can start.", HomeClaimName(s.Name))
}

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
	return readResizeHome(ctx, live, s, false)
}

// ReadResizeHomeForStart checks retained HOME before a resume or pod build.
// A Refused record allows a recovered claim with a new UID, but still proves
// that the session previously had HOME and must never provision an empty one.
func ReadResizeHomeForStart(ctx context.Context, live client.Reader, s *v1alpha1.AgentSession) (*corev1.PersistentVolumeClaim, error) {
	if !s.HasResizeHomeRecord() {
		return nil, nil
	}
	return readResizeHome(ctx, live, s, true)
}

func readResizeHome(ctx context.Context, live client.Reader, s *v1alpha1.AgentSession, starting bool) (*corev1.PersistentVolumeClaim, error) {
	if live == nil {
		return nil, ErrResizeHomeUnavailable
	}
	key := client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}
	var claim corev1.PersistentVolumeClaim
	if err := live.Get(ctx, key, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			if starting {
				return nil, ErrResizeHomeMissing
			}
			return nil, ErrResizeHomeUnavailable
		}
		return nil, err
	}
	if !MatchesSessionHome(s, &claim) ||
		((!starting || s.ResizeHomeUID() != "") && (claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "")) {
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

// PatchResizeHome changes only the storage request on the exact claim read by
// the caller. The preconditions are checked atomically with the patch.
func PatchResizeHome(ctx context.Context, c client.Client, claim *corev1.PersistentVolumeClaim, size resource.Quantity, opts ...client.PatchOption) error {
	current := claim.Spec.Resources.Requests.Storage()
	if claim.UID == "" || claim.ResourceVersion == "" || current.Sign() <= 0 || size.Cmp(*current) <= 0 {
		return errors.New("HOME expansion requires a verified claim and an increased storage request")
	}
	patch, err := json.Marshal([]struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value string `json:"value"`
	}{
		{"test", "/metadata/uid", string(claim.UID)},
		{"test", "/metadata/resourceVersion", claim.ResourceVersion},
		{"replace", "/spec/resources/requests/storage", size.String()},
	})
	if err != nil {
		return err
	}
	updated := claim.DeepCopy()
	updated.Spec.Resources.Requests[corev1.ResourceStorage] = size
	if err := c.Patch(ctx, updated, client.RawPatch(types.JSONPatchType, patch), opts...); err != nil {
		return err
	}
	if updated.UID != claim.UID || updated.Spec.Resources.Requests.Storage().Cmp(size) < 0 {
		return errors.New("the HOME claim patch did not confirm the requested size")
	}
	return nil
}

// HomeResizeAdmissionRefusal classifies definite admission refusals without
// copying raw Kubernetes errors onto a Session.
func HomeResizeAdmissionRefusal(err error) string {
	switch {
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		if strings.Contains(err.Error(), "storageclass that provisions the pvc must support resize") {
			return "The HOME claim must be dynamically provisioned by a storage class that allows expansion."
		}
		return "Kubernetes admission refused the HOME expansion."
	}
	return ""
}

// HomeResizeLimitRefusal applies the same storage limit in the API and reconciler.
func HomeResizeLimitRefusal(size, maximum resource.Quantity) string {
	if maximum.IsZero() {
		return "HOME growth is not enabled."
	}
	if size.Cmp(maximum) > 0 {
		return "The requested HOME size exceeds the configured maximum."
	}
	return ""
}

const (
	homeResizeTimeout       = 10 * time.Minute
	homeResizeRetry         = 30 * time.Second
	homeResizeClaimUnread   = "The original HOME claim could not be read. Waiting to confirm its storage request."
	homeResizeClaimChanged  = "The original HOME claim changed before expansion."
	homeResizeStorageChange = "The HOME storage request changed before expansion."
	homeResizeTimedOut      = "HOME expansion timed out. The claim still requests its previous size."
	homeResizePatchUnknown  = "The expansion write was unconfirmed. The claim still requests its previous size."
	homeResizeExpiryDue     = "The session's HOME archive or expiry is due."
)

func (r *Reconciler) reconcileHomeResize(ctx context.Context, cached *v1alpha1.AgentSession) (ctrl.Result, error) {
	if r.APIReader == nil {
		return ctrl.Result{}, errors.New("a live reader is required for HOME expansion")
	}
	var s v1alpha1.AgentSession
	key := client.ObjectKeyFromObject(cached)
	if err := r.APIReader.Get(ctx, key, &s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if s.UID != cached.UID || !s.HomeResizePending() {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	state, reason := r.applyHomeResize(ctx, &s)
	record := s.Spec.HomeResize
	wait := time.Second
	if state == v1alpha1.HomeResizePending {
		wait = homeResizeRetry
		if remaining := record.At.Add(homeResizeTimeout).Sub(r.clock()); remaining > 0 {
			wait = min(wait, remaining)
		}
	}
	if record.State == state && record.Reason == reason {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	before := s.DeepCopy()
	record.State, record.Reason = state, reason
	err := r.Client.Patch(ctx, &s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	switch state {
	case v1alpha1.HomeResizeRequested:
		r.event(&s, corev1.EventTypeNormal, "Resize", "HomeResizeRequested", "Requested HOME storage "+record.Storage)
	case v1alpha1.HomeResizeRefused:
		r.event(&s, corev1.EventTypeWarning, "Resize", "HomeResizeRefused", reason)
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// observeHomeResize returns a terminal decision, or the still-unchanged,
// verified claim on which a write can be attempted. A read error after the
// deadline cannot prove that a previous write failed.
func (r *Reconciler) observeHomeResize(ctx context.Context, s *v1alpha1.AgentSession, previous, target resource.Quantity) (*corev1.PersistentVolumeClaim, v1alpha1.SessionHomeResizeState, string) {
	var claim corev1.PersistentVolumeClaim
	key := client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}
	if err := r.APIReader.Get(ctx, key, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			// A definitive absence ends the request. A later claim at the
			// same name would have a different UID.
			return nil, v1alpha1.HomeResizeRefused, ResizeHomeUnavailable
		}
		return nil, v1alpha1.HomeResizePending, homeResizeClaimUnread
	}
	if string(claim.UID) != s.Spec.HomeResize.ClaimUID || !MatchesSessionHome(s, &claim) {
		return nil, v1alpha1.HomeResizeRefused, homeResizeClaimChanged
	}
	current := claim.Spec.Resources.Requests.Storage()
	switch {
	case current.Cmp(target) >= 0:
		// The write may have succeeded before its result was recorded.
		return nil, v1alpha1.HomeResizeRequested, ""
	case claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "":
		return nil, v1alpha1.HomeResizeRefused, ResizeHomeUnavailable
	case current.Cmp(previous) != 0:
		return nil, v1alpha1.HomeResizeRefused, homeResizeStorageChange
	case !r.clock().Before(s.Spec.HomeResize.At.Add(homeResizeTimeout)):
		return nil, v1alpha1.HomeResizeRefused, homeResizeTimedOut
	default:
		return &claim, v1alpha1.HomeResizePending, ""
	}
}

func (r *Reconciler) applyHomeResize(ctx context.Context, s *v1alpha1.AgentSession) (v1alpha1.SessionHomeResizeState, string) {
	record := s.Spec.HomeResize
	target, sizeErr := v1alpha1.ParseSessionResources(&v1alpha1.SessionResources{Home: record.Storage}, false)
	previous, prevErr := v1alpha1.ParseSessionResources(&v1alpha1.SessionResources{Home: record.Previous}, false)
	if sizeErr != nil || prevErr != nil || target.Home.Cmp(previous.Home) <= 0 {
		return v1alpha1.HomeResizeRefused, "The recorded HOME resize is not a valid increase."
	}
	claim, state, reason := r.observeHomeResize(ctx, s, previous.Home, target.Home)
	if claim == nil {
		return state, reason
	}
	if refusal := ResizeWindowRefusal(s); refusal != "" {
		return v1alpha1.HomeResizeRefused, refusal
	}
	var pod corev1.Pod
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &pod)
	if err == nil {
		return v1alpha1.HomeResizeRefused, SuspendBeforeResizing
	}
	if !apierrors.IsNotFound(err) {
		return v1alpha1.HomeResizePending, "The operator could not confirm the absence of the session pod."
	}
	if err := CheckResizeOriginalHome(ctx, r.APIReader, s, r.OriginalHome); err != nil {
		if errors.Is(err, homeguard.ErrUnsafe) {
			return v1alpha1.HomeResizeRefused, "The original HOME binding cannot be verified."
		}
		return v1alpha1.HomeResizePending, "The original HOME binding could not be read."
	}

	// The immutable request and current suspended intent must still be live.
	var live v1alpha1.AgentSession
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &live); err != nil ||
		live.UID != s.UID || live.ResourceVersion != s.ResourceVersion {
		return v1alpha1.HomeResizePending, "The session changed or could not be read before expansion."
	}
	if (s.Status.SuspendedAt != nil && archiveDeadlineReached(s, nil, r.clock())) ||
		(r.taskPolicy(s) && taskCleanupTriggered(s) == expiryTriggered) {
		return v1alpha1.HomeResizeRefused, homeResizeExpiryDue
	}
	var cm corev1.ConfigMap
	if err := r.APIReader.Get(ctx, r.Templates, &cm); err != nil {
		return v1alpha1.HomeResizePending, "The HOME maximum could not be read."
	}
	t, err := templates.Parse(cm.Data)
	if err != nil {
		return v1alpha1.HomeResizePending, "The HOME maximum could not be read."
	}
	// Resolve a pending write ahead of due archive or expiry work. Preserve the
	// original timer and let the normal lifecycle run as soon as it is safe.
	if s.Status.SuspendedAt != nil && archiveDeadlineReached(s, t, r.clock()) {
		return v1alpha1.HomeResizeRefused, homeResizeExpiryDue
	}
	ceilings, err := v1alpha1.ParseSessionResources(t.ResourceCeilings, true)
	if err != nil {
		return v1alpha1.HomeResizePending, "The HOME maximum could not be read."
	}
	if refusal := HomeResizeLimitRefusal(target.Home, ceilings.Home); refusal != "" {
		return v1alpha1.HomeResizeRefused, refusal
	}

	if !r.clock().Before(record.At.Add(homeResizeTimeout)) {
		_, state, reason := r.observeHomeResize(ctx, s, previous.Home, target.Home)
		return state, reason
	}
	if err := PatchResizeHome(ctx, r.Client, claim, target.Home); err != nil {
		latest, state, reason := r.observeHomeResize(ctx, s, previous.Home, target.Home)
		if latest == nil {
			return state, reason
		}
		if latest.ResourceVersion == claim.ResourceVersion {
			if refusal := HomeResizeAdmissionRefusal(err); refusal != "" {
				return v1alpha1.HomeResizeRefused, refusal
			}
		}
		return v1alpha1.HomeResizePending, homeResizePatchUnknown
	}
	return v1alpha1.HomeResizeRequested, ""
}

func archiveDeadlineReached(s *v1alpha1.AgentSession, t *templates.Templates, now time.Time) bool {
	deadline, known := archiveDeadline(s, t)
	return known && !now.Before(deadline)
}
