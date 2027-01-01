package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/templates"
)

func (s *Server) resizeSession(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	key, err := s.sessionKey(r)
	if err != nil {
		return 0, nil, err
	}
	req, err := decodeResizeRequest(w, r)
	if err != nil {
		return 0, nil, err
	}
	if s.Live == nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The session cannot be read.")
	}

	var sess v1alpha1.AgentSession
	if err := s.Live.Get(ctx, key, &sess); err != nil {
		if c.kind == kindCoordinator {
			return 0, nil, coordinatorDenied()
		}
		return 0, nil, fromKubeError(err, "session "+key.Name)
	}
	pod, err := s.authorizeResize(ctx, &sess, c, req)
	if err != nil {
		return 0, nil, err
	}
	if refusal := controller.ResizeWindowRefusal(&sess); refusal != "" {
		return 0, nil, resizeConflict(refusal)
	}
	if c.kind != kindCoordinator {
		var current corev1.Pod
		err := s.Live.Get(ctx, key, &current)
		if err == nil {
			pod = &current
		} else if !apierrors.IsNotFound(err) {
			return 0, nil, fromKubeError(err, "session pod")
		}
	}
	if pod != nil {
		return 0, nil, resizeConflict(controller.SuspendBeforeResizing)
	}
	if err := s.admitCodexHost(ctx, &sess, nil, false); err != nil {
		return 0, nil, err
	}
	if refusal := s.namedCoordinatorResizeRefusal(&sess); refusal != "" {
		return 0, nil, forbidden("%s", refusal)
	}
	if _, err := s.callerForBoundedResume(ctx, &sess, false); err != nil {
		return 0, nil, err
	}
	if err := controller.CheckResizeOriginalHome(ctx, s.Live, &sess, s.OriginalHome); err != nil {
		return 0, nil, resizeConflict("The original HOME binding cannot be verified.")
	}
	claim, err := controller.ReadResizeHome(ctx, s.Live, &sess)
	if errors.Is(err, controller.ErrResizeHomeUnavailable) {
		return 0, nil, resizeConflict(controller.ResizeHomeUnavailable)
	}
	if err != nil {
		return 0, nil, fromKubeError(err, "session HOME")
	}

	if req.Resources != nil {
		return s.requestResourceResize(ctx, &sess, string(claim.UID), *req.Resources, c)
	}
	if req.Home != "" {
		return s.requestHomeResize(ctx, &sess, claim, req.Home, c)
	}
	return s.requestSizeResize(ctx, &sess, string(claim.UID), v1alpha1.SizeClass(req.Size), c)
}

func (s *Server) namedCoordinatorResizeRefusal(sess *v1alpha1.AgentSession) string {
	if sess.Labels[templates.CoordinatorIdentityLabel] != "" && !s.Policy.NamedCoordinatorSessionEligible(sess) {
		return "The session is not eligible to run as its named coordinator identity."
	}
	return ""
}

func decodeResizeRequest(w http.ResponseWriter, r *http.Request) (apiv1.ResizeSessionRequest, error) {
	var req apiv1.ResizeSessionRequest
	var body json.RawMessage
	if err := decodeJSON(w, r, 1024, &body, false); err != nil {
		return req, err
	}
	var fields struct {
		Size      json.RawMessage `json:"size"`
		Home      json.RawMessage `json:"home"`
		Resources json.RawMessage `json:"resources"`
	}
	strict, err := kjson.UnmarshalStrict(body, &fields)
	if err != nil || len(strict) != 0 {
		return req, badRequest("Use one resize operation: size, home or resources.")
	}
	for _, field := range []struct {
		raw    json.RawMessage
		target *string
	}{{fields.Size, &req.Size}, {fields.Home, &req.Home}} {
		if field.raw != nil && (json.Unmarshal(field.raw, field.target) != nil || *field.target == "") {
			return req, badRequest("Specify a nonempty size or HOME quantity.")
		}
	}
	if fields.Resources != nil {
		if err := v1alpha1.ValidateResourceChoiceJSON(fields.Resources); err != nil {
			return req, badRequest("Invalid resize resources: %v", err)
		}
		wire := struct {
			apiv1.ComputeResourceChoices
			Home json.RawMessage `json:"home"`
		}{}
		if err := json.Unmarshal(fields.Resources, &wire); err != nil || wire.Home != nil {
			return req, badRequest("Resize resources may contain only CPU, memory and /tmp.")
		}
		req.Resources = &wire.ComputeResourceChoices
	}
	if req.OperationCount() != 1 {
		return req, badRequest("Specify exactly one of size, home or resources.")
	}
	return req, nil
}

// authorizeResize uses the same live Session snapshot as the resize write.
func (s *Server) authorizeResize(ctx context.Context, sess *v1alpha1.AgentSession, c *caller, req apiv1.ResizeSessionRequest) (*corev1.Pod, error) {
	switch {
	case c.kind == kindCoordinator:
		if sess.Spec.Mode != v1alpha1.ModeTask || req.Resources != nil || req.Home != "" || (req.Size != string(v1alpha1.SizeS) && req.Size != string(v1alpha1.SizeM)) {
			return nil, coordinatorDenied()
		}
		return s.authorizeLifecycleMutation(ctx, sess, c)
	case c.kind == kindHuman, c.kind == kindClient, s.isWorkbenchSession(c):
		return nil, nil
	case c.kind == kindSession && sess.UID != "" && sess.Spec.Parent == c.parent &&
		c.session != nil && !c.session.CreationTimestamp.IsZero() && !sess.CreationTimestamp.Before(&c.session.CreationTimestamp):
		return nil, nil
	default:
		return nil, forbidden("Resize access is limited to direct children of the caller.")
	}
}

func (s *Server) requestSizeResize(ctx context.Context, sess *v1alpha1.AgentSession, homeUID string, size v1alpha1.SizeClass, c *caller) (int, any, error) {
	rank := func(size v1alpha1.SizeClass) int {
		switch size {
		case v1alpha1.SizeS:
			return 1
		case v1alpha1.SizeM:
			return 2
		case v1alpha1.SizeL:
			return 3
		default:
			return 0
		}
	}
	previous := sess.NextPodSize()
	switch {
	case rank(size) == 0:
		return 0, nil, badRequest("Use S, M or L for the size class.")
	case size == previous:
		return http.StatusOK, resizeResult(sess, nil), nil
	case rank(size) < rank(previous):
		return 0, nil, resizeConflict("The session size class can only increase.")
	case sess.HomeResizePending():
		return 0, nil, resizeConflict("Wait for the current HOME resize request to finish.")
	}
	if s.Templates == nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The size presets cannot be read.")
	}
	t, err := s.Templates(ctx)
	if err != nil || t == nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The size presets cannot be read.")
	}
	if _, err := t.Size(size); err != nil {
		return 0, nil, resizeConflict("The requested size class is unavailable in the templates.")
	}

	if h := sess.Spec.HomeResize; h != nil && h.ClaimUID != homeUID {
		return 0, nil, resizeConflict(fmt.Sprintf("A preset increase must use the recorded HOME claim %s (UID %s).", controller.HomeClaimName(sess.Name), h.ClaimUID))
	}
	before := sess.DeepCopy()
	sess.Spec.SizeResize = &v1alpha1.SessionSizeResize{
		Previous: previous, Size: size, HomeUID: homeUID, Caller: c.String(), At: metav1.NewTime(s.now().UTC()),
	}
	if err := s.writeSessionResize(ctx, before, sess); err != nil {
		return 0, nil, err
	}
	if sess.Spec.SizeResize == nil || sess.Spec.SizeResize.Size != size || sess.Spec.SizeResize.HomeUID != homeUID {
		return 0, nil, resizeSchemaUnavailable()
	}
	s.Log.Info("session size increased", "session", sess.Name, "uid", sess.UID, "previous", previous, "size", size, "caller", c.String())
	return http.StatusOK, resizeResult(sess, nil), nil
}

func (s *Server) requestHomeResize(ctx context.Context, sess *v1alpha1.AgentSession, claim *corev1.PersistentVolumeClaim, storage string, c *caller) (int, any, error) {
	values, err := v1alpha1.ParseSessionResources(&v1alpha1.SessionResources{Home: storage}, false)
	if err != nil {
		return 0, nil, invalid(fieldError("home", "%v", err))
	}
	size := values.Home
	t, err := s.readResizeTemplates(ctx)
	if err != nil {
		return 0, nil, err
	}
	ceilings, err := v1alpha1.ParseSessionResources(t.ResourceCeilings, true)
	if err != nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The resource ceilings cannot be read.")
	}
	if ceilings.Home.IsZero() {
		return 0, nil, resizeConflict(controller.HomeResizeLimitRefusal(size, ceilings.Home))
	}

	if sess.HomeResizePending() {
		h := sess.Spec.HomeResize
		pending, err := v1alpha1.ParseSessionResources(&v1alpha1.SessionResources{Home: h.Storage}, false)
		if err == nil && h.ClaimUID == string(claim.UID) && pending.Home.Cmp(size) == 0 {
			return http.StatusAccepted, resizeResult(sess, homeResizeView(h)), nil
		}
		return 0, nil, resizeConflict("Wait for the current HOME resize request to finish.")
	}
	current := claim.Spec.Resources.Requests.Storage()
	switch size.Cmp(*current) {
	case -1:
		return 0, nil, resizeConflict("The HOME storage request can only increase.")
	case 0:
		result := &apiv1.HomeResize{Storage: current.String(), State: string(v1alpha1.HomeResizeRequested)}
		return http.StatusOK, resizeResult(sess, result), nil
	}
	if refusal := controller.HomeResizeLimitRefusal(size, ceilings.Home); refusal != "" {
		return 0, nil, resizeConflict(refusal)
	}
	if h := sess.Spec.HomeResize; h != nil && h.ClaimUID != string(claim.UID) {
		return 0, nil, resizeConflict(fmt.Sprintf("A HOME increase must use the recorded HOME claim %s (UID %s).", claim.Name, h.ClaimUID))
	}
	if current.Sign() <= 0 || claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName == "" {
		return 0, nil, resizeConflict("The HOME claim has no expandable storage class or existing storage request.")
	}
	if err := controller.PatchResizeHome(ctx, s.Client, claim, size, client.DryRunAll); err != nil {
		var latest corev1.PersistentVolumeClaim
		readErr := s.Live.Get(ctx, client.ObjectKeyFromObject(claim), &latest)
		if apierrors.IsNotFound(readErr) || (readErr == nil && (latest.UID != claim.UID || latest.ResourceVersion != claim.ResourceVersion)) || apierrors.IsConflict(err) {
			return 0, nil, resizeConflict("The HOME claim changed during preflight. Try again.")
		}
		if reason := controller.HomeResizeAdmissionRefusal(err); reason != "" {
			return 0, nil, resizeConflict(reason)
		}
		return 0, nil, fromKubeError(err, "HOME expansion preflight")
	}

	before := sess.DeepCopy()
	sess.Spec.HomeResize = &v1alpha1.SessionHomeResize{
		ClaimUID: string(claim.UID), Previous: current.String(), Storage: size.String(), State: v1alpha1.HomeResizePending,
		At: metav1.NewTime(s.now().UTC()), Caller: c.String(),
	}
	if err := s.writeSessionResize(ctx, before, sess); err != nil {
		return 0, nil, err
	}
	if !sess.HomeResizePending() || sess.Spec.HomeResize.Storage != size.String() {
		return 0, nil, resizeSchemaUnavailable()
	}
	s.Log.Info("session HOME resize requested", "session", sess.Name, "uid", sess.UID, "claim", claim.Name, "claimUID", claim.UID,
		"previous", current.String(), "storage", size.String(), "caller", c.String())
	return http.StatusAccepted, resizeResult(sess, homeResizeView(sess.Spec.HomeResize)), nil
}

func (s *Server) readResizeTemplates(ctx context.Context) (*templates.Templates, error) {
	if s.ResizeTemplates == nil {
		return s.codexHostTemplates(ctx)
	}
	t, err := s.ResizeTemplates(ctx)
	if err != nil || t == nil {
		return nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The resource ceilings cannot be read.")
	}
	return t, nil
}

func (s *Server) writeSessionResize(ctx context.Context, before, after *v1alpha1.AgentSession, opts ...client.PatchOption) error {
	err := s.Client.Patch(ctx, after, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), opts...)
	if apierrors.IsBadRequest(err) && strings.Contains(err.Error(), `unknown field "spec.resourceResize`) {
		return resizeConflict("The installed Session schema cannot record resource increases.")
	}
	if apierrors.IsConflict(err) {
		return resizeConflict("The session changed during the resize request. Try again.")
	}
	if err != nil {
		return fromKubeError(err, "session resize")
	}
	return nil
}

func resizeConflict(message string) *apiError {
	return newError(http.StatusConflict, apiv1.CodeConflict, "%s", message)
}

func resizeSchemaUnavailable() *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The installed session schema cannot record the resize.")
}

func resizeResult(s *v1alpha1.AgentSession, home *apiv1.HomeResize) apiv1.ResizeSessionResult {
	return apiv1.ResizeSessionResult{Name: s.Name, SessionUID: string(s.UID), Size: string(s.NextPodSize()), Home: home}
}

func homeResizeView(h *v1alpha1.SessionHomeResize) *apiv1.HomeResize {
	if h == nil {
		return nil
	}
	return &apiv1.HomeResize{Storage: h.Storage, State: string(h.State), Reason: h.Reason}
}

func (s *Server) attachResizeDetails(ctx context.Context, sess *v1alpha1.AgentSession, v *apiv1.Session, includeSizing, includeTmp bool) {
	if includeSizing {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, fleetPodListTimeout)
		defer cancel()
	}
	legacyHome := sess.Spec.Resources != nil || sess.HasResizeHomeRecord()
	legacyRequested := legacyHome && (sess.Spec.Resources != nil || sess.Spec.ResourceResize != nil)
	var claim *corev1.PersistentVolumeClaim
	var beforeProvisioning, missing bool
	if includeSizing || legacyHome {
		claim, beforeProvisioning, missing = s.sessionHomeClaim(ctx, sess)
	}
	var pods []corev1.Pod
	if includeSizing {
		pods = s.readResourcePod(ctx, sess)
	}
	var tmpl *templates.Templates
	if includeSizing || legacyRequested {
		tmpl, _ = s.codexHostTemplates(ctx)
	}
	if includeSizing {
		pod, _ := boundFleetPod(s.Policy.SessionNamespace, sess, pods)
		sizing, why := projectResourceSizing(s.now(), sess, pod, claim, tmpl, beforeProvisioning)
		if includeTmp {
			if tmp := sess.SessionTmpForPod(pod, s.now()); tmp != nil {
				sizing.TmpUsage = &apiv1.TmpReading{
					UsedBytes: tmp.UsedBytes, LimitBytes: tmp.LimitBytes, Complete: tmp.Complete, ObservedAt: tmp.ObservedAt.Time,
				}
			}
		}
		sizing.ResizeAdvice = s.resourceResizeAdvice(ctx, sess, sizing, claim)
		v.ResourceSizing = sizing
		if legacyRequested {
			v.RequestedResources, v.RequestedResourcesUnknown = sizing.Requested, why
		}
	} else if legacyRequested {
		v.RequestedResources, v.RequestedResourcesUnknown = sessionRequestedResources(tmpl, sess, claim, beforeProvisioning)
	}
	v.HomeResize = homeResizeView(sess.Spec.HomeResize)
	if legacyHome {
		if sess.Spec.ResourceResize != nil || sess.Spec.HomeResize != nil {
			v.HomeClaim = homeClaimResources(claim)
		}
		if missing && sess.HasResizeHomeRecord() {
			v.HomeClaim = &apiv1.HomeClaimResources{UnavailableReason: controller.MissingResizeHomeMessage(sess)}
		}
	}

	if !includeSizing {
		pods = s.readResourcePod(ctx, sess)
	}
	if len(pods) == 0 || !metav1.IsControlledBy(&pods[0], sess) {
		return
	}
	switch size := v1alpha1.SizeClass(pods[0].Labels[v1alpha1.LabelSize]); size {
	case v1alpha1.SizeS, v1alpha1.SizeM, v1alpha1.SizeL:
		if size != sess.NextPodSize() {
			v.PodSize = string(size)
		}
	}
}

func sessionRequestedResources(tmpl *templates.Templates, sess *v1alpha1.AgentSession, claim *corev1.PersistentVolumeClaim, beforeProvisioning bool) (*apiv1.RequestedResources, string) {
	if tmpl == nil {
		return nil, "The resource templates could not be read."
	}
	resolved, err := tmpl.EffectiveResources(sess)
	if err != nil {
		return nil, "The recorded resources or preset could not be resolved."
	}
	requested := requestedResources(resolved)
	if !beforeProvisioning {
		requested.HomeRequest = homeClaimResources(claim).Request
	}
	return requested, ""
}

func (s *Server) sessionHomeClaim(ctx context.Context, sess *v1alpha1.AgentSession) (claim *corev1.PersistentVolumeClaim, beforeProvisioning, missing bool) {
	if s.Live == nil || sess.UID == "" {
		return nil, false, false
	}
	var home corev1.PersistentVolumeClaim
	err := s.Live.Get(ctx, client.ObjectKey{Namespace: sess.Namespace, Name: controller.HomeClaimName(sess.Name)}, &home)
	if apierrors.IsNotFound(err) {
		return s.observedSessionHomeClaim(sess, nil)
	}
	if err != nil {
		return nil, false, false
	}
	return s.observedSessionHomeClaim(sess, &home)
}

// observedSessionHomeClaim checks a claim from a successful read. A nil
// claim here means missing in the snapshot, not an unreadable snapshot.
func (s *Server) observedSessionHomeClaim(sess *v1alpha1.AgentSession, home *corev1.PersistentVolumeClaim) (claim *corev1.PersistentVolumeClaim, beforeProvisioning, missing bool) {
	if sess.UID == "" {
		return nil, false, false
	}
	binding, err := homeguard.Select(s.OriginalHome, sess.Namespace, sess.Name, string(sess.UID), sess.Annotations)
	if err != nil {
		return nil, false, false
	}
	if home == nil {
		// A missing claim can be initial intent only when there is no prior binding.
		initial := !sess.HasResizeHomeRecord() && sess.Status.PrivateHistory == nil && sess.Status.CodexRemoteStop == nil && binding == nil
		return nil, initial, true
	}
	if !controller.MatchesSessionHome(sess, home) || (binding != nil && string(home.UID) != binding.PVCUID) {
		return nil, false, false
	}
	return home, false, false
}

func homeClaimResources(claim *corev1.PersistentVolumeClaim) *apiv1.HomeClaimResources {
	result := &apiv1.HomeClaimResources{}
	if claim == nil {
		return result
	}
	if size := claim.Spec.Resources.Requests.Storage(); size.Sign() > 0 {
		result.Request = size.String()
	}
	if capacity := claim.Status.Capacity.Storage(); capacity.Sign() > 0 {
		result.Capacity = capacity.String()
	}
	for _, condition := range claim.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case corev1.PersistentVolumeClaimControllerResizeError, corev1.PersistentVolumeClaimNodeResizeError:
			result.ResizeErrors = append(result.ResizeErrors, string(condition.Type))
		}
	}
	return result
}
