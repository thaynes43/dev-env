package apiserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/templates"
)

// Suspend and resume (DESIGN-001 3.4, D-60). Each sets spec.operatingMode, the
// one spec field a client changes (D-39), and the reconciler does the rest:
// a suspend rescues the pod and deletes it, keeping the volume (D-51); a
// resume marks the last rescue superseded and starts a new pod on the volume,
// whose agentd resumes the conversation (D-58). Coordinator hosts and policy
// callers have route and ownership checks. A summoned session (spec.caller)
// is never resumed, by anyone (DESIGN-064 5.9, N3, OP779).

func (s *Server) suspendSession(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	return s.setOperatingMode(ctx, r, c, v1alpha1.OperatingModeSuspended)
}

func (s *Server) resumeSession(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	return s.setOperatingMode(ctx, r, c, v1alpha1.OperatingModeRunning)
}

// setOperatingMode patches the session's operatingMode with its
// resourceVersion as a precondition, retrying a few times when the operator's
// own writes race it. It answers 200 when the session is already in that
// mode, and 202 once the change is made. A session being reaped is a 409: a
// reap is final.
func (s *Server) setOperatingMode(ctx context.Context, r *http.Request, c *caller, mode v1alpha1.OperatingMode) (int, any, error) {
	ctx = withCodexHostAdmission(ctx)
	key, err := s.sessionKey(r)
	if err != nil {
		if c.kind == kindPolicy {
			return 0, nil, policyCallerDenied(c)
		}
		if c.kind == kindConfined {
			return 0, nil, confinedDenied()
		}
		return 0, nil, err
	}
	var policyTarget, stopUID types.UID
	var stopRun string
	for range 5 {
		var sess v1alpha1.AgentSession
		if err := s.Live.Get(ctx, key, &sess); err != nil {
			if c.kind == kindPolicy {
				return 0, nil, policyCallerDenied(c)
			}
			if c.kind == kindConfined {
				return 0, nil, confinedDenied()
			}
			if c.kind == kindCoordinator {
				return 0, nil, coordinatorDenied()
			}
			return 0, nil, fromKubeError(err, "session "+key.Name)
		}
		if _, err := s.authorizeLifecycleMutation(ctx, &sess, c); err != nil {
			return 0, nil, err
		}
		if c.kind == kindPolicy || c.kind == kindConfined {
			if policyTarget != "" && sess.UID != policyTarget {
				if c.kind == kindConfined {
					return 0, nil, confinedDenied()
				}
				return 0, nil, policyCallerDenied(c)
			}
			policyTarget = sess.UID
		}
		if mode == v1alpha1.OperatingModeRunning && sess.Spec.Confined {
			if err := s.checkConfinedResume(ctx, &sess); err != nil {
				return 0, nil, err
			}
		}
		if mode == v1alpha1.OperatingModeRunning {
			if err := s.admitCodexHost(ctx, &sess, nil, false); err != nil {
				return 0, nil, err
			}
		}
		if mode == v1alpha1.OperatingModeRunning && sess.Spec.Caller != "" {
			// N3 (DESIGN-064 5.9, OP779): nobody resumes a summoned session, a
			// person included. A lost or stopped one is closed, never resumed;
			// a later create starts the work again.
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict,
				"session %s is a summoned session: it is never resumed, by anyone (DESIGN-064 5.9, N3); its caller creates a new one", sess.Name)
		}
		if mode == v1alpha1.OperatingModeRunning {
			if err := s.checkSessionTaskBudget(ctx, &sess); err != nil {
				return 0, nil, err
			}
		}
		if !sess.DeletionTimestamp.IsZero() {
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict,
				"session %s is being reaped: rescued, suspended and archived (D-45); a reap is final", sess.Name)
		}
		if mode == v1alpha1.OperatingModeRunning && sess.Status.ArchivedAt != nil {
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict,
				"session %s was archived at %s: its volume is gone, so a resume would start its task again on a new one; restore it from its bundle instead (D-62)",
				sess.Name, sess.Status.ArchivedAt.UTC().Format("2006-01-02T15:04:05Z"))
		}
		var binding *homeguard.Binding
		if mode == v1alpha1.OperatingModeRunning {
			if sess.HomeResizePending() {
				return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "Wait for the HOME resize request to finish before resuming the session.")
			}
			if _, err := controller.ReadResizeHomeForStart(ctx, s.Live, &sess); err != nil {
				if errors.Is(err, controller.ErrResizeHomeMissing) {
					return 0, nil, resizeConflict(controller.MissingResizeHomeMessage(&sess))
				}
				return 0, nil, resizeConflict("The original HOME claim cannot be verified for resume.")
			}
			var guardErr error
			binding, guardErr = homeguard.Select(s.OriginalHome, sess.Namespace, sess.Name, string(sess.UID), sess.Annotations)
			if guardErr != nil || binding != nil && controller.CheckOriginalHome(ctx, s.Live, &sess, binding, false) != nil {
				return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "original HOME binding is unavailable, changed or unsafe; preserve HOME")
			}
		}
		cur := sess.Spec.OperatingMode
		if cur == "" {
			cur = v1alpha1.OperatingModeRunning
		}
		if cur == mode && (binding == nil || sess.Annotations[homeguard.Annotation] == binding.String()) {
			return http.StatusOK, view(&sess, false), nil
		}
		if sess.Spec.Confined && mode == v1alpha1.OperatingModeSuspended {
			run := sess.Annotations[v1alpha1.AnnotationDuetRun]
			if stopUID != "" && (sess.UID != stopUID || run != stopRun) {
				return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "session %s changed runs during suspend", key.Name)
			}
			stopUID, stopRun = sess.UID, run
			stopped, err := controller.PatchConfinedSuspend(ctx, s.Client, &sess, c.String())
			if apierrors.IsConflict(err) {
				continue
			}
			if err != nil {
				return 0, nil, fromKubeError(err, "suspend confined session "+key.Name)
			}
			s.Log.Info("session operating mode set", "session", stopped.Name, "mode", mode, "caller", c.String())
			return http.StatusAccepted, view(stopped, false), nil
		}
		// A resume of a named coordinator identity's session starts a pod that
		// runs as the account (DESIGN-042 6.4). Its holder check and its patch
		// run under the create lock, as a create's check and Create do, so a
		// resume and a create on this replica cannot both pass.
		identity := mode == v1alpha1.OperatingModeRunning && sess.Labels[templates.CoordinatorIdentityLabel] != ""
		// A resume of a CallerPolicy root or a bounded parent's worker takes a
		// slot again: its live count, excluding itself, and its patch also run
		// under the create lock (DESIGN-060 7.1). Other resumes are unchanged.
		var bounded *caller
		if mode == v1alpha1.OperatingModeRunning {
			var err error
			if bounded, err = s.callerForBoundedResume(ctx, &sess); err != nil {
				return 0, nil, err
			}
		}
		locked := identity || bounded != nil
		if locked {
			s.createMu.Lock()
		}
		if identity {
			if err := s.admitNamedCoordinator(ctx, &sess); err != nil {
				s.createMu.Unlock()
				return 0, nil, err
			}
		}
		viaDuetLedger := bounded != nil && bounded.isDuetPolicy()
		viaDuetWorker := bounded != nil && bounded.kind == kindConfined
		if bounded != nil && !viaDuetLedger && !viaDuetWorker {
			if err := s.admitCallerCapacityExcept(ctx, bounded, sess.UID); err != nil {
				s.createMu.Unlock()
				return 0, nil, err
			}
		}
		orig := sess.DeepCopy()
		if binding != nil {
			if sess.Annotations == nil {
				sess.Annotations = map[string]string{}
			}
			sess.Annotations[homeguard.Annotation] = binding.String()
		}
		sess.Spec.OperatingMode = mode
		if mode == v1alpha1.OperatingModeSuspended {
			if sess.Annotations == nil {
				sess.Annotations = map[string]string{}
			}
			sess.Annotations[v1alpha1.AnnotationSuspendedBy] = c.String()
		} else {
			delete(sess.Annotations, v1alpha1.AnnotationSuspendedBy)
			if sess.Annotations == nil {
				sess.Annotations = map[string]string{}
			}
			sess.Annotations[v1alpha1.AnnotationResumedAt] = s.now().UTC().Format(time.RFC3339)
			if sess.IsConfinedCoordinator() {
				sess.Annotations[v1alpha1.AnnotationDuetRun] = string(uuid.NewUUID())
			}
		}
		var err error
		if viaDuetLedger {
			err = s.patchDuetResume(ctx, bounded, orig, &sess)
		} else if viaDuetWorker {
			err = s.patchDuetWorkerResume(ctx, bounded.session, orig, &sess)
		} else {
			err = s.Client.Patch(ctx, &sess, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		}
		if locked {
			s.createMu.Unlock()
		}
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return 0, nil, fromKubeError(err, "session "+key.Name)
		}
		s.Log.Info("session operating mode set", "session", sess.Name, "mode", mode, "caller", c.String())
		return http.StatusAccepted, view(&sess, false), nil
	}
	return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "session %s kept changing; try again", key.Name)
}
