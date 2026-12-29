package apiserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

const (
	meatballAccount       = apiv1.MeatballServiceAccount
	duetAccount           = apiv1.DuetServiceAccount
	callerPolicyNamespace = "dev-env-system"
	callerPolicyName      = "meatball"
	callerParentUID       = v1alpha1.AnnotationCapacityParentUID
)

var frontDoorCallers = map[string]struct {
	name, label, profile string
	maxTimeout           time.Duration
	maxWorkers           int32
}{
	meatballAccount: {name: callerPolicyName, label: "Meatball", profile: "dev", maxTimeout: 4 * time.Hour, maxWorkers: 4},
	duetAccount:     {name: "claude-duet", label: "Claude Duet", profile: "duet", maxTimeout: 3 * time.Hour, maxWorkers: 2},
}

func (s *Server) resolveFrontDoorCaller(ctx context.Context, id Identity) (*caller, error) {
	account := id.serviceAccountRef()
	p, err := s.readCallerPolicy(ctx, account)
	if err != nil || p == nil {
		return nil, err
	}
	return &caller{kind: kindPolicy, identity: id, parent: account, policy: p}, nil
}

// readCallerPolicy never consults the manager's cache: removal revokes the
// caller immediately. A missing CRD or object enrolls nobody.
func (s *Server) readCallerPolicy(ctx context.Context, account string) (*v1alpha1.CallerPolicy, error) {
	frontDoor, ok := frontDoorCallers[account]
	if !ok {
		return nil, nil
	}
	if s.Live == nil {
		return nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "CallerPolicy cannot be read")
	}
	var p v1alpha1.CallerPolicy
	err := s.Live.Get(ctx, types.NamespacedName{Namespace: callerPolicyNamespace, Name: frontDoor.name}, &p)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fromKubeError(err, "CallerPolicy")
	}
	// Fail closed on a stale installed schema as well as on invalid fake data.
	timeout, err := time.ParseDuration(p.Spec.MaxTimeout)
	if p.Name != frontDoor.name || p.Namespace != callerPolicyNamespace || !p.DeletionTimestamp.IsZero() || p.UID == "" ||
		p.Spec.Summon != nil || p.Spec.ServiceAccount != account || p.Spec.Mode != "task" || p.Spec.Profile != frontDoor.profile ||
		p.Spec.MaxConcurrent < 1 || p.Spec.MaxConcurrent > 2 || p.Spec.MaxWorkers < 1 || p.Spec.MaxWorkers > frontDoor.maxWorkers ||
		err != nil || timeout <= 0 || timeout > frontDoor.maxTimeout || len(p.Spec.MaxTimeout) > 32 ||
		len(p.Spec.Models) < 1 || len(p.Spec.Models) > 3 || !validStartLimits(p.Spec) {
		return nil, forbidden("CallerPolicy is not a valid %s policy", frontDoor.label)
	}
	seen := make(map[string]bool)
	for _, model := range p.Spec.Models {
		if _, _, ok := policyModelPreset(account, model); !ok || seen[model] {
			return nil, forbidden("CallerPolicy must list distinct allowed driver models")
		}
		seen[model] = true
	}
	return &p, nil
}

func policyModelPreset(account, model string) (agent, effort string, ok bool) {
	if account != duetAccount {
		return callerModelPreset(model)
	}
	switch model {
	case "claude-opus-5-6":
		return "claude", "xhigh", true
	case "claude-sonnet-5-6":
		return "claude", "high", true
	case "gpt-6.3-astra", "gpt-6.2-sol":
		return "codex", "max", true
	default:
		return "", "", false
	}
}

func callerModelPreset(model string) (agent, effort string, ok bool) {
	switch model {
	case "claude-opus-5-5", "claude-fable-5-2":
		return "claude", "xhigh", true
	case protocol.CodexDriverModel:
		return "codex", protocol.CodexDriverEffort, true
	default:
		return "", "", false
	}
}

// preparePolicySession enforces caller input before the ordinary create path
// can apply defaults or select another route. It never chooses a model.
func (s *Server) preparePolicySession(ctx context.Context, req apiv1.CreateSessionRequest, c *caller) (apiv1.CreateSessionRequest, error) {
	deny := func(field, message string) (apiv1.CreateSessionRequest, error) {
		return req, invalid(fieldError(field, "%s", message))
	}
	if c.policy == nil {
		return req, forbidden("CallerPolicy is unavailable")
	}
	p := c.policy.Spec
	if req.Mode != p.Mode {
		return deny("mode", "CallerPolicy permits task sessions only")
	}
	if req.Profile != p.Profile {
		return deny("profile", fmt.Sprintf("CallerPolicy requires profile %s", p.Profile))
	}
	if req.Model == "" {
		return deny("model", "a driver model is required; CallerPolicy has no default")
	}
	agent, effort, ok := policyModelPreset(c.parent, req.Model)
	if !ok || !slices.Contains(p.Models, req.Model) {
		return deny("model", "the driver model is not allowed by CallerPolicy")
	}
	if req.Agent != agent {
		return deny("agent", "the agent must match the named driver model")
	}
	if req.Effort != "" {
		return deny("effort", "CallerPolicy accepts no effort setting; the model uses its preset")
	}
	if req.Limits == nil || req.Limits.Timeout == "" {
		return deny("limits.timeout", "CallerPolicy requires a positive task timeout")
	}
	limit, _ := time.ParseDuration(p.MaxTimeout) // checked by readCallerPolicy
	timeout, err := time.ParseDuration(req.Limits.Timeout)
	if err != nil || timeout <= 0 || timeout > limit {
		return deny("limits.timeout", fmt.Sprintf("CallerPolicy requires a positive task timeout at most %s", p.MaxTimeout))
	}
	if req.Limits.MaxWorkers == nil || *req.Limits.MaxWorkers < 1 || *req.Limits.MaxWorkers > p.MaxWorkers {
		return deny("limits.maxWorkers", fmt.Sprintf("CallerPolicy requires a worker cap from 1 to %d", p.MaxWorkers))
	}
	if req.Restore != "" || req.CanaryID != "" || req.CoordinatorInstructions || req.CoordinatorInstructionPublisher {
		return req, forbidden("CallerPolicy permits fresh ordinary tasks only, without restore, canary or coordinator instruction enrollment")
	}
	if s.Templates == nil {
		return req, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "CallerPolicy requires the %s profile templates", p.Profile)
	}
	t, err := s.Templates(ctx)
	if err != nil || t == nil {
		return req, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "CallerPolicy %s profile cannot be verified", p.Profile)
	}
	_, profile, err := t.Profile(p.Profile)
	if err != nil || profile.ServiceAccount != "" {
		return req, forbidden("CallerPolicy requires %s to run as the ordinary session ServiceAccount", p.Profile)
	}
	if c.isDuetPolicy() {
		if profile.KubernetesAccess != templates.KubernetesAccessNone {
			return req, forbidden("confined sessions require the duet profile with no Kubernetes access")
		}
		if err := controller.CheckConfinedCredentials(profile); err != nil {
			return req, forbidden("%v", err)
		}
		if err := s.checkConfinedModel(ctx, v1alpha1.AgentKind(agent), req.Model); err != nil {
			return req, err
		}
	}
	req.Effort = effort
	return req, nil
}

func policyCallerDenied(c *caller) error {
	if c.parent == duetAccount {
		return forbidden("CallerPolicy permits creating tasks, reading or suspending only sessions this caller started, and parent notes for those sessions")
	}
	return forbidden("CallerPolicy permits creating tasks, reading or reaping only sessions this caller started, and parent notes for those sessions")
}

// policyCallerAllowed is a positive route and method list. New routes grant
// nothing implicitly. In particular the log route execs and is not a read here.
// Parent-note wait stays off this list: only the note's sender session waits.
func policyCallerAllowed(c *caller, r *http.Request) error {
	if c.kind != kindPolicy {
		return nil
	}
	if r.URL.Path == apiv1.SessionsPath && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
		return nil
	}
	if name := r.PathValue("name"); name != "" {
		switch r.URL.Path {
		case apiv1.SessionPath(name):
			if r.Method == http.MethodGet || (c.parent == meatballAccount && r.Method == http.MethodDelete) {
				return nil
			}
		case apiv1.SessionSuspendPath(name):
			if c.parent == duetAccount && r.Method == http.MethodPost {
				return nil
			}
		case apiv1.SessionRaisePath(name):
			if c.parent == meatballAccount {
				// Preserve Meatball's refusal from the raise handler.
				return nil
			}
		}
	}
	if policyParentNoteRoute(r) {
		return nil
	}
	return policyCallerDenied(c)
}

func policyParentNoteRoute(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodPost:
	default:
		return false
	}
	message := r.PathValue("message")
	switch r.URL.Path {
	case apiv1.ParentNotesPath:
		return true
	case apiv1.ParentNotesPath + "/" + message:
		return message != "" && r.Method == http.MethodGet
	case apiv1.ParentNotesPath + "/" + message + "/answer":
		return message != "" && r.Method == http.MethodPost
	default:
		return false
	}
}

func policyOwns(c *caller, sess *v1alpha1.AgentSession) bool {
	return sess.UID != "" && sess.Spec.Parent == c.parent
}

// Keep existing strict clients able to read a new policy-created session.
func withoutCallerWorkerCap(body any) any {
	strip := func(session apiv1.Session) apiv1.Session {
		if session.Limits != nil {
			limits := *session.Limits
			limits.MaxWorkers = nil
			session.Limits = &limits
		}
		return session
	}
	switch b := body.(type) {
	case apiv1.Session:
		return strip(b)
	case *apiv1.Session:
		out := strip(*b)
		return &out
	case apiv1.SessionList:
		b.Sessions = append([]apiv1.Session{}, b.Sessions...)
		for i := range b.Sessions {
			b.Sessions[i] = strip(b.Sessions[i])
		}
		return b
	case apiv1.PilotPreflight:
		b.Session = strip(b.Session)
		return b
	}
	return body
}

func (s *Server) policySession(ctx context.Context, key types.NamespacedName, c *caller) (*v1alpha1.AgentSession, error) {
	var sess v1alpha1.AgentSession
	if s.Live == nil || s.Live.Get(ctx, key, &sess) != nil || !policyOwns(c, &sess) {
		return nil, policyCallerDenied(c)
	}
	return &sess, nil
}

// callerWorkerCap is absent on existing sessions. It changes no legacy caller's
// child or depth rule, and is an additional aggregate cap on bounded roots.
func callerWorkerCap(c *caller) *int32 {
	if c.isSession() && c.session != nil && c.session.Spec.Limits != nil {
		return c.session.Spec.Limits.MaxWorkers
	}
	return nil
}

// currentCallerPolicy verifies the policy used to prepare the request. A
// replacement or edit must be applied by a fresh request.
func (s *Server) currentCallerPolicy(ctx context.Context, c *caller) (*v1alpha1.CallerPolicy, error) {
	p, err := s.readCallerPolicy(ctx, c.parent)
	if err != nil {
		return nil, err
	}
	if p == nil || c.policy == nil || p.UID != c.policy.UID || p.ResourceVersion != c.policy.ResourceVersion {
		return nil, forbidden("CallerPolicy changed during admission; retry with its current bounds")
	}
	return p, nil
}

func (c *caller) isDuetPolicy() bool {
	return c.kind == kindPolicy && c.parent == duetAccount
}

// The ordinary caps run under createMu. Duet also reserves a slot in its
// ledger at the create or resume write boundary, across replicas.
func (s *Server) admitCallerCapacity(ctx context.Context, c *caller) error {
	return s.admitCallerCapacityExcept(ctx, c, "")
}

func (s *Server) admitCallerCapacityExcept(ctx context.Context, c *caller, except types.UID) error {
	var cap int32
	switch {
	case c.kind == kindPolicy:
		p, err := s.currentCallerPolicy(ctx, c)
		if err != nil {
			return err
		}
		cap = p.Spec.MaxConcurrent
	case callerWorkerCap(c) != nil:
		var parent v1alpha1.AgentSession
		if s.Live == nil || s.Live.Get(ctx, client.ObjectKeyFromObject(c.session), &parent) != nil ||
			parent.UID != c.session.UID || parent.Spec.Limits == nil || parent.Spec.Limits.MaxWorkers == nil ||
			*parent.Spec.Limits.MaxWorkers != *callerWorkerCap(c) {
			return forbidden("the bounded worker parent cannot be verified")
		}
		cap = *parent.Spec.Limits.MaxWorkers
		if cap < 1 || cap > 4 {
			return forbidden("the parent has an invalid worker cap")
		}
	default:
		return nil
	}
	var list v1alpha1.AgentSessionList
	if err := s.Live.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return fromKubeError(err, "count CallerPolicy sessions")
	}
	n := 0
	for i := range list.Items {
		it := &list.Items[i]
		if it.Spec.Parent != c.parent {
			continue
		}
		if (except == "" || it.UID != except) && unfinished(it) {
			n++
		}
	}
	if n >= int(cap) {
		if c.kind == kindPolicy {
			return tooManyRequests("CallerPolicy permits at most %d unfinished sessions; one must finish first", cap)
		}
		return tooManyRequests("the parent worker cap is %d unfinished direct workers across all agent kinds; one must finish first", cap)
	}
	return nil
}

// olderTitleCRD is the refusal when a create carried a title and the
// installed AgentSession CRD does not know the field. Strict validation
// makes that a refusal instead of a silent drop.
const olderTitleCRD = "the cluster's AgentSession CRD is older than the operator"

// createWithCallerCap writes a session admitted by admitCallerCapacity. A
// bounded create asks for strict field validation: an older installed CRD
// must refuse it, never silently prune limits.maxWorkers and launch an
// unbounded coordinator. A create that carries a title asks for the same
// check, so an older CRD refuses spec.title instead of dropping it. A
// create without a title keeps the options it sent before that field
// existed. A bounded parent's worker records the parent's UID.
func (s *Server) createWithCallerCap(ctx context.Context, sess *v1alpha1.AgentSession, c *caller) error {
	unbounded := !sess.Spec.Confined && c.kind != kindPolicy && callerWorkerCap(c) == nil && (sess.Spec.Limits == nil || sess.Spec.Limits.MaxWorkers == nil)
	if unbounded && sess.Spec.Title == "" && sess.Spec.Resources == nil {
		return s.createAdmittedSession(ctx, sess)
	}
	if !unbounded && c.isSession() {
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[callerParentUID] = string(c.session.UID)
	}
	err := s.createAdmittedSession(ctx, sess, client.FieldValidation(metav1.FieldValidationStrict))
	if sess.Spec.Resources != nil && staleResourcesCRD(err) {
		return conflictReason(apiv1.ReasonResourceSchemaUnsupported, "%s", apiv1.ResourceSchemaUnsupportedMessage)
	}
	if err != nil && sess.Spec.Title != "" && staleTitleCRD(err) {
		return badRequest("%s", olderTitleCRD)
	}
	return err
}

func staleResourcesCRD(err error) bool {
	return apierrors.IsBadRequest(err) && strings.Contains(err.Error(), `unknown field "spec.resources"`)
}

// staleTitleCRD is an API-server refusal that the stored schema has no spec.title.
func staleTitleCRD(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unknown field") && strings.Contains(msg, "spec.title")
}

// Only newly bounded targets enter this path, whoever requested their resume.
// A worker's durable parent UID prevents orphaning or name reuse from turning
// its next resume into an unbounded legacy operation.
func (s *Server) callerForBoundedResume(ctx context.Context, sess *v1alpha1.AgentSession) (*caller, error) {
	if _, ok := frontDoorCallers[sess.Spec.Parent]; ok && sess.Spec.Limits != nil && sess.Spec.Limits.MaxWorkers != nil {
		p, err := s.readCallerPolicy(ctx, sess.Spec.Parent)
		if err != nil {
			return nil, err
		}
		if p == nil {
			return nil, forbidden("CallerPolicy is unavailable; cannot resume its bounded session")
		}
		return &caller{kind: kindPolicy, parent: sess.Spec.Parent, policy: p}, nil
	}
	uid := sess.Annotations[callerParentUID]
	if uid == "" {
		return nil, nil
	}
	var parent v1alpha1.AgentSession
	if s.Live == nil || s.Live.Get(ctx, types.NamespacedName{Namespace: sess.Namespace, Name: sess.Spec.Parent}, &parent) != nil ||
		string(parent.UID) != uid || parent.Spec.Limits == nil || parent.Spec.Limits.MaxWorkers == nil {
		return nil, forbidden("the bounded worker parent cannot be verified for resume")
	}
	kind := kindSession
	if sess.Spec.Confined {
		if !confinedChild(&parent, sess) || !isConfinedCoordinator(&parent) {
			return nil, confinedDenied()
		}
		kind = kindConfined
	}
	return &caller{kind: kind, parent: parent.Name, session: &parent}, nil
}
