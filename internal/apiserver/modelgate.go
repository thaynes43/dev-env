package apiserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/modelgate"
	"github.com/thaynes43/dev-env/internal/tokenfile"
)

func (s *Server) registerModelGate(mux routeMux) {
	if s.ModelGate.URL == "" {
		return
	}
	mux.Handle(modelgate.OperatorPath, s.serve(route{
		quiet:   true,
		methods: map[string]handler{http.MethodPost: s.modelGateRequest},
		identityGuard: func(id Identity, _ *http.Request) error {
			if id.serviceAccountRef() != modelgate.ServiceAccount || id.ServiceAccountUID == "" || id.PodName == "" || id.PodUID == "" {
				return forbidden("the model gate ServiceAccount is required")
			}
			return nil
		},
	}))
}

func (s *Server) modelGateRequest(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if c.kind != kindModelGate {
		return 0, nil, forbidden("the model gate requires its live pod token")
	}
	pod, err := s.liveModelPod(ctx, c.identity)
	if err != nil {
		return 0, nil, err
	}
	if pod == nil {
		return 0, nil, forbidden("the model gate requires its live pod token")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, tokenfile.MaxBytes+2048))
	var req modelgate.OperatorRequest
	strict, decodeErr := kjson.UnmarshalStrict(raw, &req)
	if err != nil || decodeErr != nil || len(strict) != 0 {
		return 0, nil, forbidden("invalid model gate request")
	}
	switch req.Operation {
	case modelgate.OpAuthorize, modelgate.OpReserve:
		return s.modelGateAuthorize(ctx, req)
	case modelgate.OpSettle:
		if !modelgate.ValidReservation(req.Reservation) {
			return 0, nil, forbidden("invalid model reservation")
		}
		return http.StatusNoContent, nil, s.settleModelCall(ctx, req)
	case modelgate.OpTrip:
		return http.StatusNoContent, nil, s.updateModelLedger(ctx, func(l *modelLedger) (bool, error) {
			if l.Tripped {
				return false, nil
			}
			l.Tripped = true
			return true, nil
		})
	default:
		return 0, nil, forbidden("unknown model gate operation")
	}
}

func (s *Server) liveModelPod(ctx context.Context, id Identity) (*corev1.Pod, error) {
	if s.Live == nil {
		return nil, modelLedgerUnavailable()
	}
	if id.PodName == "" || id.PodUID == "" {
		return nil, nil
	}
	var pod corev1.Pod
	err := s.Live.Get(ctx, client.ObjectKey{Namespace: id.Namespace, Name: id.PodName}, &pod)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, modelLedgerUnavailable()
	}
	if err != nil || string(pod.UID) != id.PodUID || pod.Spec.ServiceAccountName != id.ServiceAccount ||
		pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return &pod, nil
}

func (s *Server) modelGateAuthorize(ctx context.Context, req modelgate.OperatorRequest) (int, any, error) {
	if !s.ModelGate.enabled() {
		return 0, nil, modelGateDisabled()
	}
	auth, err := s.modelGateIdentity(ctx, req.PodToken)
	if err != nil {
		return 0, nil, err
	}
	if (req.Operation == modelgate.OpReserve || req.Model != "") && !slices.Contains(auth.Models, req.Model) {
		return 0, nil, forbidden("the model is not allowed by CallerPolicy")
	}
	if req.Operation == modelgate.OpReserve {
		if err := s.reserveModelCall(ctx, auth, req); err != nil {
			return 0, nil, err
		}
		auth.Reservation = req.Reservation
	} else {
		_, l, err := s.readModelLedger(ctx)
		if err != nil {
			return 0, nil, err
		}
		if l.Tripped {
			return 0, nil, modelGateDisabled()
		}
	}
	return http.StatusOK, auth, nil
}

func (s *Server) modelGateIdentity(ctx context.Context, raw string) (modelgate.Authorization, error) {
	deny := func() (modelgate.Authorization, error) {
		return modelgate.Authorization{}, forbidden("the token is not a live confined Claude executor")
	}
	if raw == "" || int64(len(raw)) > tokenfile.MaxBytes || strings.TrimSpace(raw) != raw {
		return deny()
	}
	if s.Client == nil {
		return modelgate.Authorization{}, modelLedgerUnavailable()
	}
	id, err := (TokenReviewer{Client: s.Client}).authenticate(ctx, raw, modelgate.PodAudience, []string{modelgate.PodAudience, apiv1.TokenAudience})
	if err != nil {
		var failure *apiError
		if errors.As(err, &failure) && failure.status >= http.StatusInternalServerError {
			return modelgate.Authorization{}, modelLedgerUnavailable()
		}
		return deny()
	}
	if id.ServiceAccountUID == "" || id.Namespace != s.Policy.SessionNamespace || id.ServiceAccount != s.Policy.SessionServiceAccount {
		return deny()
	}
	pod, err := s.liveModelPod(ctx, id)
	if err != nil {
		return modelgate.Authorization{}, err
	}
	if pod == nil || pod.Labels[v1alpha1.LabelHold] == "true" || !legacyDuetExecutor(pod) ||
		!slices.ContainsFunc(pod.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool {
			return c.Name == controller.ContainerName && c.State.Running != nil
		}) {
		return deny()
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "AgentSession" || owner.APIVersion != v1alpha1.GroupVersion.String() || owner.UID == "" || owner.Name != pod.Name {
		return deny()
	}
	var sess v1alpha1.AgentSession
	err = s.Live.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, &sess)
	if err != nil && !apierrors.IsNotFound(err) {
		return modelgate.Authorization{}, modelLedgerUnavailable()
	}
	if err != nil || sess.UID != owner.UID || sess.Spec.Agent != v1alpha1.AgentClaude || sess.Spec.Mode != v1alpha1.ModeTask ||
		sess.Status.Phase == v1alpha1.PhaseFailed || sess.Status.Phase == v1alpha1.PhaseArchived ||
		sess.Status.Phase == v1alpha1.PhaseSuspended || sess.Status.Phase == v1alpha1.PhaseDraining {
		return deny()
	}
	c := &caller{kind: kindConfined, session: &sess}
	policy, err := s.confinedExecutionPolicy(ctx, c)
	if err != nil {
		var failure *apiError
		if errors.As(err, &failure) && failure.status >= http.StatusInternalServerError {
			return modelgate.Authorization{}, modelLedgerUnavailable()
		}
		return deny()
	}
	auth := modelgate.Authorization{Session: sess.Name, SessionUID: string(sess.UID), Deadline: sess.ConfinedDeadline()}
	for _, name := range policy.Spec.Models {
		if _, ok := modelgate.ModelPrice(name); ok {
			auth.Models = append(auth.Models, name)
		}
	}
	if !slices.Contains(auth.Models, sess.Spec.Model) {
		return deny()
	}
	return auth, nil
}
