package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/templates"
)

// Bound the textual exponent and mantissa before Quantity parses them. The
// byte range is Kubernetes' signed 64-bit representation, not a quota.
var resizeStorageFormat = regexp.MustCompile(`^\+?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[numkMGTPE]|[KMGTPE]i|[eE][+-]?[0-9]{1,2})?$`)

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
	if sess.Labels[templates.CoordinatorIdentityLabel] != "" && !s.Policy.NamedCoordinatorSessionEligible(&sess) {
		return 0, nil, forbidden("The session is not eligible to run as its named coordinator identity.")
	}
	if _, err := s.callerForBoundedResume(ctx, &sess); err != nil {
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
	const invalidSize = "Use a positive whole-byte HOME size such as 40Gi."
	if len(storage) > 64 || !resizeStorageFormat.MatchString(storage) {
		return 0, nil, badRequest(invalidSize)
	}
	size, err := resource.ParseQuantity(storage)
	if err != nil || size.Sign() <= 0 || size.CmpInt64(math.MaxInt64) > 0 || size.CmpInt64(size.Value()) != 0 {
		return 0, nil, badRequest(invalidSize)
	}
	if refusal := controller.HomeResizeLimitRefusal(size, s.HomeResizeMaximum); refusal != "" {
		return 0, nil, resizeConflict(refusal)
	}
	if sess.HomeResizePending() {
		h := sess.Spec.HomeResize
		pending, err := resource.ParseQuantity(h.Storage)
		if err == nil && h.ClaimUID == string(claim.UID) && pending.Cmp(size) == 0 {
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
	if current.Sign() <= 0 || claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName == "" {
		return 0, nil, resizeConflict("The HOME claim has no expandable storage class or existing storage request.")
	}
	if err := controller.PatchResizeHome(ctx, s.Client, claim, size, client.DryRunAll); err != nil {
		if reason := controller.HomeResizeAdmissionRefusal(err); reason != "" {
			return 0, nil, resizeConflict(reason)
		}
		if apierrors.IsConflict(err) {
			return 0, nil, resizeConflict("The HOME claim changed during preflight. Try again.")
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

func (s *Server) attachResizeDetails(ctx context.Context, sess *v1alpha1.AgentSession, v *apiv1.Session) {
	v.HomeResize = homeResizeView(sess.Spec.HomeResize)
	if sess.Spec.Resources != nil || sess.Spec.ResourceResize != nil {
		v.RequestedResources, v.RequestedResourcesUnknown = s.sessionRequestedResources(ctx, sess)
	}
	if s.Live == nil || sess.UID == "" {
		return
	}
	var pod corev1.Pod
	if s.Live.Get(ctx, client.ObjectKeyFromObject(sess), &pod) != nil || !metav1.IsControlledBy(&pod, sess) {
		return
	}
	switch size := v1alpha1.SizeClass(pod.Labels[v1alpha1.LabelSize]); size {
	case v1alpha1.SizeS, v1alpha1.SizeM, v1alpha1.SizeL:
		if size != sess.NextPodSize() {
			v.PodSize = string(size)
		}
	}
}

func (s *Server) sessionRequestedResources(ctx context.Context, sess *v1alpha1.AgentSession) (*apiv1.RequestedResources, string) {
	tmpl, err := s.codexHostTemplates(ctx)
	if err != nil {
		return nil, "The resource templates could not be read."
	}
	resolved, err := tmpl.EffectiveResources(sess)
	if err != nil {
		return nil, "The recorded resources or preset could not be resolved."
	}
	requested := requestedResources(resolved)
	if s.Live == nil || sess.UID == "" {
		requested.HomeRequest = ""
		return requested, ""
	}
	binding, err := homeguard.Select(s.OriginalHome, sess.Namespace, sess.Name, string(sess.UID), sess.Annotations)
	if err != nil {
		requested.HomeRequest = ""
		return requested, ""
	}
	var claim corev1.PersistentVolumeClaim
	err = s.Live.Get(ctx, client.ObjectKey{Namespace: sess.Namespace, Name: controller.HomeClaimName(sess.Name)}, &claim)
	size := claim.Spec.Resources.Requests.Storage()
	switch {
	case apierrors.IsNotFound(err) && sess.ResizeHomeUID() == "" && sess.Status.PrivateHistory == nil &&
		sess.Status.CodexRemoteStop == nil && binding == nil:
		// The initial request is still the intent for a claim yet to be made.
	case err != nil || !controller.MatchesSessionHome(sess, &claim) || size.Sign() <= 0 ||
		(binding != nil && string(claim.UID) != binding.PVCUID):
		requested.HomeRequest = ""
	default:
		requested.HomeRequest = size.String()
	}
	return requested, ""
}
