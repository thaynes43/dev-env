package apiserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/commonrules"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/taskbudget"
)

// nameAttempts bounds the suffixes a generated name tries (-2 to -9) when
// another create took the name in the same second.
const nameAttempts = 9

// createSession serves POST /v1/sessions.
func (s *Server) createSession(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	return s.createSessionMode(ctx, w, r, c, false)
}
func (s *Server) preflightPrivatePilot(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	return s.createSessionMode(ctx, w, r, c, true)
}
func (s *Server) createSessionMode(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller, dryRun bool) (int, any, error) {
	ctx = withCodexHostAdmission(ctx)
	if err := refuseRetainedExecutor(c); err != nil {
		return 0, nil, err
	}
	if err := s.refuseSummonedChild(ctx, c); err != nil {
		return 0, nil, err
	}
	if c.kind == kindSummon {
		if dryRun {
			return 0, nil, summonRouteDenied()
		}
		return s.createSummonSession(ctx, w, r, c)
	}
	var raw json.RawMessage
	if err := decodeJSON(w, r, maxCreateBody, &raw, true); err != nil {
		return 0, nil, err
	}
	var req apiv1.CreateSessionRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return 0, nil, bodyError(err, maxCreateBody)
	}
	if err := refuseConfinedSessionName(req.Name); err != nil {
		return 0, nil, err
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &keys)
	for key := range keys {
		if !strings.EqualFold(key, "resources") {
			continue
		}
		strict, err := kjson.UnmarshalStrict(raw, &req)
		if err != nil || len(strict) != 0 {
			return 0, nil, invalid(fieldError("resources", "use one resources object with unique field names"))
		}
		if err := v1alpha1.ValidateResourceChoiceJSON(keys[key]); err != nil {
			return 0, nil, invalid(fieldError("resources", "%v", err))
		}
		break
	}
	if c.kind == kindConfined {
		if err := s.prepareConfinedChild(ctx, c, &req); err != nil {
			return 0, nil, err
		}
	}
	if c.kind == kindPolicy {
		// Presence matters: an explicit empty/null effort is still a caller
		// setting. Match encoding/json's case-insensitive field handling too.
		for key := range keys {
			if strings.EqualFold(key, "effort") {
				return 0, nil, invalid(fieldError("effort", "CallerPolicy accepts no effort setting; omit the key"))
			}
		}
		if req.CanaryID != "" || dryRun {
			return 0, nil, policyCallerDenied(c)
		}
	}
	canaryRequest := req.CanaryID != ""
	for key := range keys {
		canaryRequest = canaryRequest || strings.EqualFold(key, "canaryID")
	}
	if dryRun && (canaryRequest || req.Project == "" || s.PrivatePilot == nil) {
		return 0, nil, forbidden("dry-run requires a configured exact sealed pilot request")
	}
	if canaryRequest {
		strict, err := kjson.UnmarshalStrict(raw, &req)
		if err != nil || len(strict) != 0 || len(keys) != 1 || keys["canaryID"] == nil || req.CanaryID == "" {
			return 0, nil, invalid(fieldError("canaryID", "a canary create contains only its fixed canaryID"))
		}
		return s.createProjectCanary(ctx, w, c, req.CanaryID)
	}
	if req.Project != "" && s.PrivatePilot != nil {
		if req.Resources != nil {
			return 0, nil, invalid(fieldError("resources", "sealed pilot creates use their fixed resource preset"))
		}
		if c.kind == kindPolicy || c.kind == kindConfined {
			return 0, nil, forbidden("CallerPolicy does not admit private pilot sessions")
		}
		strict, err := kjson.UnmarshalStrict(raw, &req)
		if err != nil || len(strict) != 0 {
			return 0, nil, badRequest("expected one exact sealed pilot request")
		}
		return s.createPrivatePilot(ctx, w, c, req, dryRun)
	}
	sess, err := s.newSession(ctx, req, c)
	if err != nil {
		return 0, nil, err
	}
	// A restore is checked against the shelf before the lock: it execs.
	if req.Restore != "" {
		if sess.Spec.Resources != nil {
			// Replays need neither a new ceiling check nor another shelf hold.
			if replay, err := s.createRetry(ctx, req.IdempotencyKey, sess); replay != nil || err != nil {
				return createRetryResponse(w, replay, err)
			}
			if err := s.admitCreateResources(ctx, sess); err != nil {
				return 0, nil, err
			}
		}
		if err := s.checkRestore(ctx, req, sess); err != nil {
			return 0, nil, err
		}
	}

	s.createMu.Lock()
	defer s.createMu.Unlock()

	if c.isDuetPolicy() {
		return s.createDuetSession(ctx, w, c, sess, req)
	}
	if c.kind == kindConfined {
		return s.createConfinedChild(ctx, w, c, sess, req)
	}

	// A repeat of a key comes first: a retry of a create that succeeded must get
	// its session back, even when that session is the one that reached a limit.
	if replay, err := s.createRetry(ctx, req.IdempotencyKey, sess); replay != nil || err != nil {
		return createRetryResponse(w, replay, err)
	}
	if err := s.admitCreateDirect(ctx, c, sess); err != nil {
		return 0, nil, err
	}
	if req.Restore == "" {
		if err := s.admitCreateResources(ctx, sess); err != nil {
			return 0, nil, err
		}
	}

	base := generatedName(sess.Spec.Repo, s.now())
	// One dispatch reservation spans name collisions. An idempotency key binds
	// the same stable dispatch on an explicit client retry; unknown creates
	// remain charged rather than being mistaken for a proved non-launch.
	dispatchAttemptID := string(uuid.NewUUID())
	dispatchID := dispatchAttemptID
	if req.IdempotencyKey != "" {
		h := sha256.Sum256([]byte(c.parent + "\x00" + req.IdempotencyKey))
		dispatchID = hex.EncodeToString(h[:16])
	}
	reserved := false
	for i := 1; i <= nameAttempts; i++ {
		sess.Name = base
		if i > 1 {
			sess.Name = fmt.Sprintf("%s-%d", base, i)
		}
		if err := s.admitCodexHost(ctx, sess, nil, true); err != nil {
			return 0, nil, err
		}
		if err := refuseReservedSessionName(sess.Name); err != nil {
			return 0, nil, err
		}
		if err := checkAgentd(sess); err != nil {
			return 0, nil, err
		}
		if s.callerHasTaskBudget(c) {
			b, err := s.budgetForDispatch(ctx, c)
			if err != nil {
				return 0, nil, err
			}
			l, err := s.TaskBudgets.Observe(ctx, b)
			if err != nil {
				return 0, nil, budgetError(err)
			}
			if l.Latched {
				return 0, nil, budgetError(taskbudget.ErrDenied)
			}
			// Reserve effort before dispatch. An uncertain create preserves the
			// reservation; absence of a Pod cannot erase its ownership/history.
			worker := "child:" + dispatchID
			if !reserved {
				// A retained reservation without a found Session is an unknown
				// prior create, not permission to launch the same request again.
				for _, known := range l.Workers {
					if known.ID == worker {
						return 0, nil, budgetError(taskbudget.ErrUnavailable)
					}
				}
				if sess.Spec.Workspace == nil {
					// Only the complete finite private adapter may dispatch. Canary/pilot
					// routes retain their separate refusals; nested dispatch remains denied.
					if !s.PrivateHistoryRetention || !s.RetainedCommonRules || sess.Spec.Mode != v1alpha1.ModeTask || sess.Spec.Profile != "dev" || sess.Annotations[v1alpha1.AnnotationProjectSnapshot] == "" {
						return 0, nil, invalid(fieldError("project", "private budget dispatch requires retained HOME/common inputs and the finite dev task profile"))
					}
					if sess.Spec.Limits == nil {
						sess.Spec.Limits = &v1alpha1.SessionLimits{}
					}
					if sess.Spec.Limits.Timeout == nil {
						sess.Spec.Limits.Timeout = &metav1.Duration{Duration: 45 * time.Minute}
					}
					if sess.Spec.Limits.Timeout.Duration <= 0 || sess.Spec.Limits.Timeout.Duration > 45*time.Minute {
						return 0, nil, invalid(fieldError("limits.timeout", "private budget tasks require a timeout at most 45m"))
					}
					if b.HostID == taskbudget.NativeFixtureHostID {
						return 0, nil, budgetError(taskbudget.ErrDenied)
					}
					native, err := s.TaskBudgets.ObserveNative(ctx, b)
					if err != nil || native == nil || native.Latched || !native.NativeAdmitted() {
						return 0, nil, budgetError(taskbudget.ErrUnavailable)
					}
					retained, err := commonrules.Resolve(ctx, s.Live, commonrules.Digest([]byte(sess.Annotations[v1alpha1.AnnotationProjectSnapshot])))
					if err != nil {
						return 0, nil, invalid(fieldError("project", "private budget common inputs are unavailable"))
					}
					sess.Spec.CommonRules, err = retained.Binding()
					if err != nil || retained.Confirm(ctx, s.Live) != nil {
						return 0, nil, invalid(fieldError("project", "private budget common inputs changed"))
					}
					// Validate the complete document before charging a child. Use the
					// longest collision candidate so later name retries cannot add a
					// deterministic transport refusal after the reservation.
					preview := sess.DeepCopy()
					preview.Name = fmt.Sprintf("%s-%d", base, nameAttempts)
					annotateTaskBudget(preview, b)
					preview.Annotations[TaskBudgetWorkerAnnotation] = worker
					if err := checkAgentd(preview); err != nil {
						return 0, nil, err
					}
				}
				// The server-owned attempt nonce makes a concurrent request for
				// the same key conflict in CAS rather than share one reservation.
				_, err = s.TaskBudgets.Record(ctx, apiv1.TaskBudgetEvent{Binding: b, ID: "dispatch:" + dispatchID, Kind: "worker-start", WorkerID: worker, AttemptID: dispatchAttemptID})
				if err != nil {
					return 0, nil, budgetError(err)
				}
				reserved = true
			}
			annotateTaskBudget(sess, b)
			sess.Annotations[TaskBudgetWorkerAnnotation] = worker
		}
		if sess.Spec.Workspace == nil && sess.Spec.CommonRules != nil {
			retained, err := commonrules.BoundSession(sess)
			if err != nil || retained.Confirm(ctx, s.Live) != nil {
				return 0, nil, invalid(fieldError("project", "private budget common inputs changed before dispatch; reservation retained"))
			}
		}
		err := s.createOrdinaryCodexHost(ctx, sess, c, req)
		if apierrors.IsAlreadyExists(err) {
			if sess.Spec.Resources != nil {
				if replay, err := s.createRetry(ctx, req.IdempotencyKey, sess); replay != nil || err != nil {
					return createRetryResponse(w, replay, err)
				}
			}
			sess.ResourceVersion = ""
			continue
		}
		if err != nil {
			return 0, nil, fromKubeError(err, "create session")
		}
		s.Log.Info("session created", "session", sess.Name, "caller", c.String(), "repo", sess.Spec.Repo,
			"agent", sess.Spec.Agent, "mode", sess.Spec.Mode, "model", sess.Spec.Model, "depth", c.depth)
		w.Header().Set("Location", apiv1.SessionPath(sess.Name))
		return http.StatusCreated, view(sess, false), nil
	}
	return 0, nil, internal("no free session name after %s-%d", base, nameAttempts)
}

// runningChildren counts a session's unfinished children, read from the API
// server so a create a moment ago counts. Unknown legacy agents count in every
// bucket, so malformed stored records cannot bypass the finite cap.
func (s *Server) runningChildren(ctx context.Context, parent string, agent v1alpha1.AgentKind) (int, error) {
	var list v1alpha1.AgentSessionList
	if err := s.Live.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return 0, fromKubeError(err, "list sessions")
	}
	n := 0
	for i := range list.Items {
		child := &list.Items[i]
		if child.Spec.Parent == parent && unfinished(child) && (child.Spec.Agent == agent || (child.Spec.Agent != v1alpha1.AgentClaude && child.Spec.Agent != v1alpha1.AgentCodex && child.Spec.Agent != v1alpha1.AgentCursor && child.Spec.Agent != v1alpha1.AgentOpencode)) {
			n++
		}
	}
	return n, nil
}

// byIdempotencyKey finds the caller's unfinished session created with key, the
// newest if there are several. Budget-bound requests retain their identity after
// completion too: a finished task cannot silently dispatch that request again.
// A key that accepted exact resource choices stays bound to that Session.
func (s *Server) byIdempotencyKey(ctx context.Context, parent, key string) (*v1alpha1.AgentSession, error) {
	var list v1alpha1.AgentSessionList
	if err := s.Live.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace),
		client.MatchingLabels{v1alpha1.LabelIdempotencyKey: key}); err != nil {
		return nil, fromKubeError(err, "list sessions")
	}
	var found *v1alpha1.AgentSession
	for i := range list.Items {
		it := &list.Items[i]
		if it.Spec.Parent != parent || (!unfinished(it) && it.Annotations[TaskBudgetUIDAnnotation] == "" && it.Spec.Resources == nil) {
			continue
		}
		if found == nil || it.CreationTimestamp.After(found.CreationTimestamp.Time) {
			found = it
		}
	}
	return found, nil
}

// unfinished is a session still at work: not reaped, suspended, archived or
// failed, and its agent not ended. A child counts against its parent's agent cap
// until then, and an idempotency key returns it until then (V-03).
func unfinished(s *v1alpha1.AgentSession) bool {
	if !s.DeletionTimestamp.IsZero() || s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended {
		return false
	}
	switch s.Status.Phase {
	case v1alpha1.PhaseSuspended, v1alpha1.PhaseArchived, v1alpha1.PhaseFailed:
		return false
	}
	if a := s.Status.Agent; a != nil {
		switch a.Status {
		case protocol.AgentExited, protocol.AgentFailed, protocol.AgentInterrupted:
			return false
		}
	}
	return true
}

// nameUnsafe is what a repository name may hold that a DNS label may not.
var nameUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// maxRepoInName leaves room in 63 characters for -mmdd-HHMMSS and a -N suffix.
const maxRepoInName = 63 - len("-1006-172226") - len("-9")

// generatedName is v1's session id, <repo>-<mmdd>-<HHMMSS>, in UTC, as a DNS
// label: the repository name lowercased, each run of other characters one '-',
// cut so a -N suffix still fits in 63 characters.
func generatedName(repo string, now time.Time) string {
	r := strings.Trim(nameUnsafe.ReplaceAllString(strings.ToLower(repo), "-"), "-")
	if len(r) > maxRepoInName {
		r = strings.TrimRight(r[:maxRepoInName], "-")
	}
	if r == "" {
		r = "session"
	}
	return r + "-" + now.UTC().Format("0102-150405")
}

// listSessions serves GET /v1/sessions.
func (s *Server) listSessions(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if c.kind == kindPortalReader {
		return s.listPortalSessions(ctx, r)
	}
	f, err := parseFilters(r.URL.Query())
	if err != nil {
		return 0, nil, err
	}
	var list v1alpha1.AgentSessionList
	reader := client.Reader(s.Client)
	if c.kind == kindCoordinator || c.kind == kindPolicy || c.kind == kindSummon || c.kind == kindConfined {
		reader = s.Live
	}
	if err := reader.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return 0, nil, fromKubeError(err, "list sessions")
	}
	items := list.Items
	slices.SortFunc(items, func(a, b v1alpha1.AgentSession) int {
		if c := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	out := apiv1.SessionList{Sessions: []apiv1.Session{}}
	for i := range items {
		if c.kind == kindConfined && !confinedChild(c.session, &items[i]) {
			continue
		}
		if c.kind == kindPolicy && !policyOwns(c, &items[i]) {
			continue
		}
		if c.kind == kindSummon && !summonOwns(c, &items[i]) {
			continue
		}
		if (c.kind != kindCoordinator || items[i].Spec.Parent == c.parent) && f.match(&items[i], c) {
			v := view(&items[i], false)
			if c.kind != kindConfined {
				s.attachRaise(ctx, &items[i], &v, false)
			}
			out.Sessions = append(out.Sessions, v)
		}
	}
	return http.StatusOK, out, nil
}

// filters are a list's query parameters.
type filters struct {
	repo, state, caller, lane, outcome string
	mine                               bool
}

func parseFilters(q url.Values) (filters, error) {
	var f filters
	for k, v := range q {
		if len(v) != 1 {
			return f, badRequest("query parameter %s is given %d times", k, len(v))
		}
		switch k {
		case apiv1.FilterRepo:
			f.repo = v[0]
		case apiv1.FilterState:
			f.state = v[0]
		case apiv1.FilterCaller:
			f.caller = v[0]
		case apiv1.FilterLane:
			f.lane = v[0]
		case apiv1.FilterOutcome:
			f.outcome = v[0]
		case apiv1.FilterMine:
			switch v[0] {
			case "true":
				f.mine = true
			case "false":
			default:
				return f, badRequest("mine is true or false, not %q", v[0])
			}
		default:
			return f, badRequest("unknown query parameter %q: the filters are repo, state, mine, caller, lane and outcome", k)
		}
	}
	return f, nil
}

func (f filters) match(s *v1alpha1.AgentSession, c *caller) bool {
	outcome := ""
	if s.Status.Outcome != nil {
		outcome = string(s.Status.Outcome.State)
	}
	switch {
	case f.repo != "" && s.Spec.Repo != f.repo,
		f.state != "" && !strings.EqualFold(phaseOf(s), f.state),
		f.caller != "" && s.Spec.Caller != f.caller,
		f.lane != "" && string(s.Spec.Lane) != f.lane,
		f.outcome != "" && outcome != f.outcome,
		f.mine && s.Spec.Parent != c.parent:
		return false
	}
	return true
}

// phaseOf is the session's phase; one the reconciler has not seen yet is
// Pending.
func phaseOf(s *v1alpha1.AgentSession) string {
	if s.Status.Phase == "" {
		return string(v1alpha1.PhasePending)
	}
	return string(s.Status.Phase)
}

// sessionKey reads and checks the {name} path value.
func (s *Server) sessionKey(r *http.Request) (types.NamespacedName, error) {
	name := r.PathValue("name")
	if len(validation.IsDNS1123Label(name)) > 0 {
		return types.NamespacedName{}, notFound("no session %q: a session name is a DNS label", name)
	}
	return types.NamespacedName{Namespace: s.Policy.SessionNamespace, Name: name}, nil
}

// getSession serves GET /v1/sessions/{name}.
func (s *Server) getSession(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	key, err := s.sessionKey(r)
	if err != nil {
		if c.kind == kindConfined {
			return 0, nil, confinedDenied()
		}
		return 0, nil, err
	}
	includeClaudeAuthHistory := r.URL.Query().Get(apiv1.ClaudeAuthHistoryQuery) == apiv1.ClaudeAuthHistoryV1
	includeClaudeLoginState := r.URL.Query().Get(apiv1.ClaudeLoginStateQuery) == apiv1.ClaudeLoginStateV1
	includeDispatch := r.URL.Query().Get(apiv1.SessionDispatchQuery) == apiv1.SessionDispatchV1
	includeResize := r.URL.Query().Get(apiv1.SessionResizeQuery) == apiv1.SessionResizeV1
	readDiagnostics := mayReadSessionDiagnostics(c.kind)
	show := func(sess *v1alpha1.AgentSession, v apiv1.Session) (int, any, error) {
		if includeResize {
			s.attachResizeDetails(ctx, sess, &v, readDiagnostics)
		}
		if includeDispatch {
			level := sessionDepth(sess)
			v.Dispatch = &apiv1.SessionDispatch{Level: level}
			if sess.Spec.Confined {
				v.Dispatch.MayStartSessions = isConfinedCoordinator(sess)
			} else if sess.Spec.Caller == "" {
				v.Dispatch.MayStartSessions = level < maxSessionDepth ||
					s.depthExempt(ctx, &caller{session: sess, depth: level + 1})
			}
		}
		if includeClaudeAuthHistory {
			w.Header().Set(apiv1.ClaudeAuthHistoryHeader, apiv1.ClaudeAuthHistoryV1)
			if sess.Spec.Agent == v1alpha1.AgentClaude && sess.Status.ClaudeAuthHistory.Valid() {
				v.ClaudeAuthHistory = sess.Status.ClaudeAuthHistory
				if at := sess.Status.ClaudeAuthHistoryReportedAt; at != nil {
					v.ClaudeAuthHistoryReportedAt = &at.Time
				}
			}
		}
		if includeClaudeLoginState && readDiagnostics && sess.Spec.Agent == v1alpha1.AgentClaude && sess.Status.ClaudeLoginState.Valid() {
			v.ClaudeLoginState = sess.Status.ClaudeLoginState
		}
		return http.StatusOK, v, nil
	}
	if c.kind == kindConfined {
		sess, err := s.confinedSession(ctx, key, c, true)
		if err != nil {
			return 0, nil, err
		}
		return show(sess, view(sess, true))
	}
	if c.kind == kindPolicy {
		sess, err := s.policySession(ctx, key, c)
		if err != nil {
			return 0, nil, err
		}
		v := view(sess, true)
		s.noteTitleRename(sess, &v)
		s.attachRaise(ctx, sess, &v, true)
		return show(sess, v)
	}
	if c.kind == kindSummon {
		if s.Live == nil {
			return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "sessions cannot be read")
		}
		var own v1alpha1.AgentSession
		if s.Live.Get(ctx, key, &own) != nil || !summonOwns(c, &own) {
			return 0, nil, summonReadDenied()
		}
		v := view(&own, true)
		s.noteTitleRename(&own, &v)
		s.attachRaise(ctx, &own, &v, true)
		return show(&own, v)
	}
	opted := r.Header.Get(apiv1.UsageCaptureHeader) == apiv1.UsageCaptureDirectV1
	if c.kind == kindCoordinator {
		sess, err := s.childForCoordinator(ctx, key, c, "")
		if err != nil {
			return 0, nil, err
		}
		return show(sess, s.sessionDetail(ctx, sess, c, r, opted))
	}
	var sess v1alpha1.AgentSession
	if includeResize && s.Live != nil {
		err = s.Live.Get(ctx, key, &sess)
	} else {
		err = s.get(ctx, key, &sess)
	}
	if err != nil {
		return 0, nil, fromKubeError(err, "session "+key.Name)
	}
	return show(&sess, s.sessionDetail(ctx, &sess, c, r, opted))
}

// withUsageRollup is a single Session's view with its retained descendants'
// usage rollup (DESIGN-018). A failed list leaves the rollup out: absent,
// never zero. A coordinator may read only its direct children, so on a
// child's view it gets the totals of the work it delegated but not the
// invocation keys, which name grandchildren it may not read.
func (s *Server) withUsageRollup(ctx context.Context, sess *v1alpha1.AgentSession, c *caller, capture bool) apiv1.Session {
	v := view(sess, true)
	var list v1alpha1.AgentSessionList
	if err := s.Client.List(ctx, &list, client.InNamespace(sess.Namespace)); err == nil {
		v.UsageRollup = usageRollup(sess, list.Items)
	}
	if v.UsageRollup != nil && c.kind == kindCoordinator {
		v.UsageRollup.Invocations = nil
	}
	if capture {
		v.CapturedUsage = capturedUsageView(sess, c, s.ChildUsageCapture)
	}
	s.noteTitleRename(sess, &v)
	s.attachRaise(ctx, sess, &v, true)
	return v
}

// noteTitleRename tells show that typing is off for this session. It is set
// only on a session that has a recorded title change (the title annotation).
// A session nobody renamed keeps the view it had before this field existed:
// an older agent-run's strict readers (show --json --once, usage export)
// refuse a key they do not know (DESIGN-065 section 9.7). A session the flag
// names, and the value *, leave the field out.
func (s *Server) noteTitleRename(sess *v1alpha1.AgentSession, v *apiv1.Session) {
	if s == nil || sess == nil || v == nil || s.TitleRename.Allows(sess.Name) {
		return
	}
	if _, present := titleAnnotation(sess); !present {
		return
	}
	v.TitleRename = "off"
}

// reapSession serves DELETE /v1/sessions/{name}: it deletes an ordinary
// AgentSession, or records a summoned reap for the leader to close and delete
// (DESIGN-064 6.6, OP779 fix round 1). The rescue finalizer holds the session, its
// pod and its volume until the rescue; there is no way to skip it here
// (DESIGN-001 3.4). Any caller the API serves may reap any session, as in v1:
// nothing is lost, because the rescue comes first.
func (s *Server) reapSession(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	key, err := s.sessionKey(r)
	if err != nil {
		return 0, nil, err
	}
	// Read from the API server: the finalizer check below must not trust a
	// cache that lags.
	var sess v1alpha1.AgentSession
	if err := s.Live.Get(ctx, key, &sess); err != nil {
		if c.kind == kindPolicy {
			return 0, nil, policyCallerDenied(c)
		}
		if c.kind == kindCoordinator {
			return 0, nil, coordinatorDenied()
		}
		return 0, nil, fromKubeError(err, "session "+key.Name)
	}
	if c.kind == kindCoordinator && (sess.Spec.Parent != c.parent || sess.UID == "") {
		return 0, nil, coordinatorDenied()
	}
	if c.kind == kindPolicy && !policyOwns(c, &sess) {
		return 0, nil, policyCallerDenied(c)
	}
	if err := s.authorizeChildMutation(ctx, &sess, c); err != nil {
		return 0, nil, err
	}
	if !sess.DeletionTimestamp.IsZero() {
		return http.StatusAccepted, view(&sess, false), nil
	}
	// Without the finalizer, deleting the session would let the garbage
	// collector take a pod or volume it already has, unrescued. The operator
	// adds the finalizer before it creates either (D-45); a session that has
	// neither yet has nothing to lose.
	if !controllerutil.ContainsFinalizer(&sess, controller.Finalizer) && (sess.Status.PodName != "" || sess.Status.Phase != "") {
		return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict,
			"session %s lacks the %s finalizer, so a delete could lose its pod and volume unrescued; the operator adds it on its next reconcile", sess.Name, controller.Finalizer)
	}
	if sess.Spec.Caller != "" {
		// The recorded reap is the stop. Only the leader may delete after
		// retaining the outcome, even before the first reconcile/finalizer.
		if err := s.recordReapedBy(ctx, &sess, c); err != nil {
			return 0, nil, err
		}
		s.Log.Info("summoned session reap accepted", "session", sess.Name, "caller", c.String())
		return http.StatusAccepted, view(&sess, false), nil
	}
	uid := sess.UID
	err = s.Client.Delete(ctx, &sess,
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &uid})
	if err != nil {
		return 0, nil, fromKubeError(err, "session "+key.Name)
	}
	s.Log.Info("session reap requested", "session", sess.Name, "caller", c.String())
	var after v1alpha1.AgentSession
	if err := s.Live.Get(ctx, key, &after); err == nil &&
		(c.kind != kindCoordinator || (after.UID == sess.UID && after.Spec.Parent == c.parent)) &&
		(c.kind != kindPolicy || (after.UID == sess.UID && policyOwns(c, &after))) {
		return http.StatusAccepted, view(&after, false), nil
	}
	v := view(&sess, false)
	v.Reaping = true
	return http.StatusAccepted, v, nil
}

// recordReapedBy writes the reap's caller on a summoned session, under the
// optimistic lock (OP779 fix round 1). The marker is the stop: the leader
// closes the outcome before deleting. Among API routes only this authorized
// route writes the annotation, using the API's own name for the caller.
// A conflict reads again; an existing marker or deletion is never changed.
// On return sess is the session as stored.
func (s *Server) recordReapedBy(ctx context.Context, sess *v1alpha1.AgentSession, c *caller) error {
	for range 5 {
		_, recorded := sess.Annotations[v1alpha1.AnnotationReapedBy]
		if !sess.DeletionTimestamp.IsZero() || recorded {
			return nil
		}
		orig := sess.DeepCopy()
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[v1alpha1.AnnotationReapedBy] = c.String()
		err := s.Client.Patch(ctx, sess, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return fromKubeError(err, "session "+sess.Name)
		}
		uid := orig.UID
		*sess = v1alpha1.AgentSession{}
		if err := s.Live.Get(ctx, client.ObjectKeyFromObject(orig), sess); err != nil {
			return fromKubeError(err, "session "+orig.Name)
		}
		if sess.UID != uid {
			return newError(http.StatusConflict, apiv1.CodeConflict, "session %s was replaced; try again", orig.Name)
		}
	}
	return newError(http.StatusConflict, apiv1.CodeConflict, "session %s kept changing; try again", sess.Name)
}

// refuseRetainedExecutor refuses a caller that is a retained executor: a
// managed canary or a private pilot session creates no other session through
// any create path (createSessionMode, CreateScheduledSession).
func refuseRetainedExecutor(c *caller) error {
	// A canary is one retained executor. Its projected session token keeps
	// heartbeats/observation but cannot dispatch a second task through the
	// legacy create route either.
	if c.kind == kindSession && c.session != nil && (c.session.Spec.ProjectCanary != nil || projectcanary.IsPilot(c.session)) {
		return forbidden("a retained private pilot or managed canary cannot create another executor")
	}
	return nil
}

// admitCreate is the part of a create's admission that reads the session it
// would make and the sessions already there. It does not apply the ADR-028
// depth exemption. Scheduled work and summoned creates call it.
func (s *Server) admitCreate(ctx context.Context, c *caller, sess *v1alpha1.AgentSession) error {
	return s.admitCreatePath(ctx, c, sess, false)
}

// admitCreateDirect is admitCreate for the direct create route. It is the
// only path that can admit a depth-2 session whose raise grants startSessions.
func (s *Server) admitCreateDirect(ctx context.Context, c *caller, sess *v1alpha1.AgentSession) error {
	return s.admitCreatePath(ctx, c, sess, true)
}

// admitCreatePath is the shared admission. direct is true only for
// createSessionMode, which already holds createMu.
func (s *Server) admitCreatePath(ctx context.Context, c *caller, sess *v1alpha1.AgentSession, direct bool) error {
	// DESIGN-067: every admitted create, direct or not, passes the Codex host
	// guard first, on the session it would make.
	if err := s.admitCodexHost(ctx, sess, nil, true); err != nil {
		return err
	}
	if err := s.refuseSummonedParent(ctx, c, sess); err != nil {
		return err
	}
	if !c.isDuetPolicy() && c.kind != kindConfined {
		if err := s.admitCallerCapacity(ctx, c); err != nil {
			return err
		}
	}
	// Image rollback blocks only new enrollment. An accepted create whose
	// response was lost must still be recoverable through its same stable key.
	// Authentication, project and parent binding were checked by newSession.
	if (sess.Spec.CoordinatorInstructions || sess.Spec.CoordinatorInstructionPublisher) && controller.ValidateInstructionAgentImage(s.CoordinatorInstructionAgentImage) != nil {
		if sess.Spec.CoordinatorInstructionPublisher {
			return invalid(fieldError("coordinatorInstructionPublisher", "a qualified instruction publisher image is not configured"))
		}
		return invalid(fieldError("coordinatorInstructions", "a qualified coordinator instruction receiver image is not configured"))
	}
	if sess.Spec.CoordinatorInstructionPublisher && controller.ValidateInstructionPublisherImage(s.CoordinatorInstructionAgentImage) != nil {
		return invalid(fieldError("coordinatorInstructionPublisher", "a qualified instruction publisher image with the per-launch receiver client is not configured"))
	}
	if !s.PrivateProjectTasks && sess.Spec.Workspace == nil && sess.Annotations[v1alpha1.AnnotationProjectSnapshot] != "" {
		return invalid(fieldError("project", "private project tasks are not enabled"))
	}

	if c.kind == kindPortalLaunch {
		// Inside the create lock, after the repeat of a key above, so a repeat
		// returns its session at the cap. The lock is per replica: launches that
		// race on two replicas can exceed the cap by one each, like the child
		// limit and the idempotency dedupe.
		n, err := s.unfinishedPortalLaunches(ctx)
		if err != nil {
			return err
		}
		if n >= s.portalLaunchCap() {
			return tooManyRequests("%d portal launches are still unfinished, the most at a time; one must finish first", n)
		}
	}

	// The depth exemption is decided once. That one boolean both admits the
	// create past the depth check and subjects it to the raised-child
	// refusal. A second read could see a different annotation or a ledger
	// that the first read could not, and the two answers would let a
	// workbench child through at depth 3. A caller that is not exempt still
	// meets the named-coordinator rule before the depth refusal.
	exempt := direct && c.kind == kindSession && c.depth > maxSessionDepth && s.depthExempt(ctx, c)
	if exempt {
		// The profile checked here is the one stored. A later read of the
		// templates must not choose a different name.
		profile, err := s.refuseRaisedChild(ctx, sess)
		if err != nil {
			return err
		}
		if sess != nil && profile != "" {
			sess.Spec.Profile = profile
		}
	}
	if c.kind == kindConfined && (!direct || !isConfinedCoordinator(c.session)) {
		return confinedDenied()
	}
	if err := s.admitNamedCoordinator(ctx, sess); err != nil {
		return err
	}

	if c.kind == kindSession {
		if c.depth > maxSessionDepth && !exempt {
			return s.depthRefusal(c)
		}
		n, err := s.runningChildren(ctx, c.parent, sess.Spec.Agent)
		if err != nil {
			return err
		}
		if n >= maxRunningChildrenPerAgent {
			return newError(http.StatusTooManyRequests, apiv1.CodeLimitExceeded,
				"session %s already has %d unfinished %s children, the limit per agent (DESIGN-001 3.4); one must finish first", c.parent, n, sess.Spec.Agent)
		}
	}
	return nil
}
