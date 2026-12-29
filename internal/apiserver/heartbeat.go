package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexauth"
	"github.com/thaynes43/dev-env/internal/codexhostpool"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
)

// Length caps on what a heartbeat may write into status. agentd's values are
// far shorter; the caps keep a confused pod from bloating its object.
const (
	maxShort    = 128
	maxMessage  = 1024
	maxProblems = 16
	maxProblem  = 256
)

// heartbeat serves POST /v1/sessions/{name}/heartbeat (D-41): agentd's status,
// from the session's own pod only. It copies the status into status.agent and
// status.usage and answers 200 with the recorded role title (DESIGN-065 rule
// 8.3). An older agentd treats any 2xx as success and discards the body.
func (s *Server) heartbeat(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	key, err := s.sessionKey(r)
	if err != nil {
		return 0, nil, err
	}
	if !c.isSession() || c.session.Name != key.Name {
		return 0, nil, forbidden("only session %s's own pod may post its heartbeat", key.Name)
	}
	// Optional evidence is decoded separately so a malformed claim cannot
	// block the rest of the heartbeat. All other fields keep
	// the normal heartbeat decoding rules.
	var body struct {
		protocol.Status
		Start             json.RawMessage `json:"start"`
		Brief             json.RawMessage `json:"brief"`
		ClaudeAuthHistory json.RawMessage `json:"claudeAuthHistory"`
		ClaudeLoginState  json.RawMessage `json:"claudeLoginState"`
		SessionMemory     json.RawMessage `json:"sessionMemory"`
		HomeHeadroom      json.RawMessage `json:"homeHeadroom"`
	}
	if err := decodeJSON(w, r, maxHeartbeatBody, &body, false); err != nil {
		return 0, nil, err
	}
	st := body.Status
	var start *protocol.StartRecord
	if err := json.Unmarshal(body.Start, &start); err == nil {
		st.Start = start
	}
	var brief string
	if err := json.Unmarshal(body.Brief, &brief); err == nil {
		st.Brief = brief
	}
	if st.Session != key.Name {
		return 0, nil, invalid(fieldError("session", "%q is not %s, the session in the path", st.Session, key.Name))
	}

	// The base is read from the API server, so the patch clears exactly what
	// the last heartbeat set and this one does not.
	var sess v1alpha1.AgentSession
	if err := s.Live.Get(ctx, key, &sess); err != nil {
		return 0, nil, fromKubeError(err, "session "+key.Name)
	}
	if sess.UID != c.session.UID {
		return 0, nil, forbidden("session %s was replaced; the pod belongs to the earlier one", key.Name)
	}
	if c.kind == kindConfined {
		if wantsConfinedPodStopped(&sess) {
			return 0, nil, confinedDenied()
		}
		agent := sess.Status.Agent
		if agent != nil && agent.PodUID == string(c.pod.UID) && agent.LastHeartbeat != nil &&
			s.now().Before(agent.LastHeartbeat.Add(protocol.ConfinedHeartbeatInterval)) {
			return 0, nil, tooManyRequests("confined heartbeat arrived before the next interval")
		}
	}
	base := sess.DeepCopy()
	now := s.now()
	receivedAt := metav1.NewTime(now.Truncate(time.Second))
	if c.kind == kindConfined && now.After(receivedAt.Time) {
		// AgentStatus stores whole seconds. Round up so another API replica
		// never admits the next beat early due to timestamp truncation.
		receivedAt = metav1.NewTime(receivedAt.Add(time.Second))
	}
	// Old agentd and unreadable snapshots leave the last usable evidence in
	// place. The pod's claim has no role in refresh or recovery decisions.
	if sess.Spec.Agent == v1alpha1.AgentClaude && len(body.ClaudeAuthHistory) > 0 && len(body.ClaudeAuthHistory) <= protocol.ClaudeAuthHistoryMaxBytes {
		var history protocol.ClaudeAuthHistory
		if codexauth.DecodeStrict(body.ClaudeAuthHistory, &history) == nil && history.Valid() {
			sess.Status.ClaudeAuthHistory = &history
			sess.Status.ClaudeAuthHistoryReportedAt = &receivedAt
		}
	}
	if sess.Spec.Caller == "" && s.ManagedChildDecisions && sess.Spec.Agent == v1alpha1.AgentCodex && sess.Spec.Mode == v1alpha1.ModeTask && sess.Spec.Workspace != nil {
		if outcome := st.Decision; outcome != nil {
			if c.pod == nil || outcome.SessionUID != string(sess.UID) || outcome.PodUID != string(c.pod.UID) || outcome.WriterGeneration == 0 ||
				!protocol.ValidDecisionID(outcome.ID) || outcome.At.IsZero() {
				return 0, nil, invalid(fieldError("decision", "decision outcome must bind this exact session and pod"))
			}
			observedAt := outcome.At
			if observedAt.After(s.now()) {
				observedAt = s.now()
			}
			note := "decision/" + outcome.ID
			prior, authority := sess.Status.Outcome, sess.Status.DecisionAnswer
			// A new question from this same writer may supersede its earlier
			// escalation even if the earlier Delivered heartbeat was not observed.
			// Only the operator's confirmed authority permits that transition.
			supersedesConfirmed := prior != nil && prior.State == v1alpha1.OutcomeEscalated && authority != nil && authority.Phase == "Confirmed" &&
				prior.Note == "decision/"+authority.DecisionID && authority.DecisionID != outcome.ID &&
				authority.Session == sess.Name && authority.SessionUID == outcome.SessionUID && authority.PodUID == outcome.PodUID &&
				authority.ThreadID == outcome.ThreadID && outcome.WriterGeneration <= math.MaxInt64 && authority.WriterGeneration == int64(outcome.WriterGeneration)
			if prior == nil || prior.Note == note || supersedesConfirmed {
				// Keep the first escalation observation and its age stable across
				// repeated heartbeats, including future-clock clamps. metav1.Time
				// serializes at whole-second precision.
				if prior == nil || prior.State != v1alpha1.OutcomeEscalated || prior.Note != note {
					at := metav1.NewTime(observedAt.Truncate(time.Second))
					sess.Status.Outcome = &v1alpha1.OutcomeStatus{State: v1alpha1.OutcomeEscalated, Note: note, At: &at}
				}
				if answer := sess.Status.DecisionAnswer; answer != nil && answer.Phase == "Confirmed" &&
					answer.Session == sess.Name && answer.SessionUID == outcome.SessionUID && answer.PodUID == outcome.PodUID &&
					answer.DecisionID == outcome.ID && answer.ThreadID == outcome.ThreadID && outcome.WriterGeneration <= math.MaxInt64 && answer.WriterGeneration == int64(outcome.WriterGeneration) &&
					answer.Digest == outcome.AnswerDigest && outcome.State == "Delivered" {
					sess.Status.Outcome = nil
				}
			}

		} // Omission cannot erase a pending or locally fabricated decision.

	}
	sess.Status.Agent = agentStatus(st, receivedAt)
	if codexRemoteSession(&sess) && st.CodexHostMemory != nil && st.CodexHostMemory.Valid() &&
		!st.CodexHostMemory.ObservedAt.After(s.now()) && s.now().Sub(st.CodexHostMemory.ObservedAt) <= codexhostpool.MemoryMaxAge {
		m := st.CodexHostMemory
		sess.Status.Agent.CodexHostMemory = &v1alpha1.CodexHostMemoryStatus{CurrentBytes: m.CurrentBytes, LimitBytes: m.LimitBytes, ObservedAt: metav1.NewTime(m.ObservedAt)}
	}
	// A summoned task's start record is written once and kept on every later
	// heartbeat (DESIGN-064 6.9, OP791).
	sess.Status.Agent.Start = agentStartStatus(&sess, base.Status.Agent, st.Start)
	sess.Status.Agent.Brief = agentBriefStatus(&sess, st.Brief)
	// The reporting pod is the caller resolveSession authenticated, never a
	// field of the body. A caller with no pod leaves it empty.
	if c.pod != nil {
		sess.Status.Agent.PodUID = string(c.pod.UID)
		if c.pod.UID != "" {
			now := s.now()
			sess.Status.Agent.SessionMemory = heartbeatSessionMemory(body.SessionMemory, now)
			sess.Status.Agent.HomeHeadroom = heartbeatHomeHeadroom(body.HomeHeadroom, now)
		}
	}
	if task := sess.Status.Agent.Task; task != nil && st.Agent.Task.ExitSource != nil {
		source := st.Agent.Task.ExitSource
		if source.Valid() && c.pod != nil && source.SessionUID == string(sess.UID) && source.PodUID == string(c.pod.UID) &&
			source.Provider == string(sess.Spec.Agent) && source.RequestedModel == sess.Spec.Model &&
			sess.Spec.Mode == v1alpha1.ModeTask && st.Agent.State == protocol.AgentExited && st.Agent.Attached == 0 &&
			!st.Agent.Task.FinishedAt.IsZero() && !st.Agent.Task.FinishedAt.After(s.now()) {
			bound := v1alpha1.UsageSourceStatus(*source)
			task.ExitSource = &bound
		}
	}
	sess.Status.RemoteControl = remoteControlStatus(st.RemoteControl)
	// The conversation's usage is its own field. An absent or unusable one leaves
	// the stored value; usageObservation is never touched here.
	if cu := conversationUsageStatus(st.ConversationUsage, &sess, s.now()); cu != nil {
		sess.Status.ConversationUsage = cu
	}
	if st.Usage != nil && st.UsageObservation == nil && sess.Status.UsageObservation == nil {
		sess.Status.Usage = usageStatus(*st.Usage)
	}
	// An outcome acquired by another writer after this read must not be replaced
	// or cleared by a stale decision heartbeat. A stored pod UID that is not
	// this caller's is the same kind of stale read: the merge patch would
	// leave the other pod's later fields in place and stamp this caller's UID
	// on them. An empty stored UID takes no lock. Until the CRD has the field
	// it reads back empty on every heartbeat, and a lock on an empty UID would
	// then put every heartbeat under the resource version: any other write
	// between the read and the patch would refuse it. Ordinary fields keep
	// their merge behavior otherwise.
	callerPod := ""
	if c.pod != nil {
		callerPod = string(c.pod.UID)
	}
	storedPod := ""
	if base.Status.Agent != nil {
		storedPod = base.Status.Agent.PodUID
	}
	if sess.Spec.Agent == v1alpha1.AgentClaude {
		previous := base.Status.ClaudeLoginState
		if previous != nil && storedPod != "" && callerPod != "" && storedPod != callerPod {
			// The hold outcome is historical. The other observations describe
			// the launch from the previous pod.
			previous = &protocol.ClaudeLoginState{LastHold: previous.LastHold}
		}
		var launchedAt time.Time
		if st.Agent.StartedAt != nil {
			launchedAt = *st.Agent.StartedAt
		}
		sess.Status.ClaudeLoginState = mergeClaudeLoginState(previous, decodeClaudeLoginState(body.ClaudeLoginState), s.now(), launchedAt)
	}
	// Ruling S. A merge patch omits a field equal to this read. Clear the UID
	// on the base copy after the lock has read the stored value, so a caller
	// with a pod sends status.agent.podUID on every heartbeat. A caller with
	// no pod is unchanged: nothing is forced into its patch.
	if c.pod != nil && base.Status.Agent != nil {
		base.Status.Agent.PodUID = ""
	}
	patch := client.MergeFrom(base)
	// Fence each diagnostic snapshot with its timestamp. A heartbeat repeating the
	// snapshot may patch only its receipt time, and a changed generations list
	// may omit launch. Applying either patch after a concurrent write could
	// pair data from different reports. The lock can return 409 on a concurrent
	// status write, delaying liveness and the rest of this beat until agentd's
	// next heartbeat.
	if c.kind == kindConfined || !apiequality.Semantic.DeepEqual(base.Status.ClaudeAuthHistory, sess.Status.ClaudeAuthHistory) ||
		!apiequality.Semantic.DeepEqual(base.Status.ClaudeAuthHistoryReportedAt, sess.Status.ClaudeAuthHistoryReportedAt) ||
		!apiequality.Semantic.DeepEqual(base.Status.ClaudeLoginState, sess.Status.ClaudeLoginState) ||
		!apiequality.Semantic.DeepEqual(base.Status.Outcome, sess.Status.Outcome) || (storedPod != "" && storedPod != callerPod) {
		patch = client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	}
	patch, err = withHeartbeatReadings(&sess, patch)
	if err != nil {
		return 0, nil, err
	}
	if err := s.Client.Status().Patch(ctx, &sess, patch); err != nil {
		return 0, nil, fromKubeError(err, "session "+key.Name+" status")
	}
	if err := s.recordUsageObservation(ctx, &sess, c.pod, st.UsageObservation); err != nil {
		return 0, nil, fromKubeError(err, "session "+key.Name+" usage observation")
	}
	// Capture is best-effort and must not change the heartbeat result.
	if err := s.captureChildUsage(ctx, &sess, c.pod, st.UsageObservation); err != nil {
		s.Log.Error(err, "capture child usage", "session", key.Name)
	}
	// The task outcome comes last and is best-effort too: liveness and child
	// usage never wait on it, and agentd offers the same snapshot next beat.
	if err := s.recordTaskOutcome(ctx, &sess, c.pod, st); err != nil {
		s.Log.Error(err, "record task outcome", "session", key.Name)
	}
	// A passive allowance reading is best-effort as well (DESIGN-059), and
	// ignored unless the store is on. Only a fixed code is logged.
	if c.kind != kindConfined && s.SessionAllowances != nil && st.Allowance != nil {
		if err := s.SessionAllowances.Record(ctx, &sess, c.pod, *st.Allowance, s.now()); err != nil && !errors.Is(err, errSessionAllowanceRate) && !errors.Is(err, errSessionAllowanceHeld) {
			s.Log.V(1).Info("allowance reading not stored", "session", key.Name, "reason", err.Error())
		}
	}
	// A session the operator's flag does not name gets the answer main gives
	// today: 204 and no body. agentd then types nothing.
	if !s.TitleRename.Allows(key.Name) {
		return http.StatusNoContent, nil, nil
	}
	text, _ := sessionEffectiveTitle(&sess)
	return http.StatusOK, heartbeatTitleBody{Title: heartbeatTitleText{Text: text}}, nil
}

// heartbeatTitleBody is the heartbeat answer (DESIGN-065 rule 8.3). text is
// the role text, empty when the session has no title. agentd composes it.
type heartbeatTitleBody struct {
	Title heartbeatTitleText `json:"title"`
}

type heartbeatTitleText struct {
	Text string `json:"text"`
}

// remoteControlStatus is status.remoteControl from a heartbeat: the entry's
// name, id, link and state, each clipped (Story110 T03).
func remoteControlStatus(rc *protocol.RemoteControl) *v1alpha1.RemoteControlStatus {
	if rc == nil {
		return nil
	}
	return &v1alpha1.RemoteControlStatus{
		Name:          clip(rc.Name, maxShort),
		SessionID:     clip(rc.SessionID, maxShort),
		URL:           clip(rc.URL, maxMessage),
		State:         clip(rc.State, maxShort),
		Title:         clipRemoteTitle(rc.Title),
		ProviderTitle: clipRemoteTitle(rc.ProviderTitle),
		Rename:        remoteRenameStatus(rc.Rename),
	}
}

// remoteRenameStatus copies a rename the CRD will accept. An unknown state
// or reason, or an attempt count outside 0 to 2, is dropped so the heartbeat
// is not refused.
func remoteRenameStatus(in *protocol.RemoteRename) *v1alpha1.RemoteRenameStatus {
	if in == nil || !renameStateOK(in.State) || in.Attempts < 0 || in.Attempts > 2 {
		return nil
	}
	if in.Reason != "" && !renameReasonOK(in.Reason) {
		return nil
	}
	out := &v1alpha1.RemoteRenameStatus{State: in.State, Reason: in.Reason, Attempts: int32(in.Attempts)}
	if !in.Since.IsZero() {
		at := metav1.NewTime(in.Since.UTC())
		out.Since = &at
	}
	return out
}

func renameStateOK(state string) bool {
	switch state {
	case "Applied", "Held", "Typed", "Failed", "Unknown":
		return true
	default:
		return false
	}
}

func renameReasonOK(reason string) bool {
	switch reason {
	case "launch", "confirmed", "already", "process", "not-registered", "busy", "waiting",
		"status-unknown", "quiet", "clock", "attached", "pane", "cli-version", "input",
		"screen-unknown", "paced", "delivering", "left-in-input", "not-confirmed",
		"invalid-title", "record-shape", "state", "command-shadowed", "interrupted":
		return true
	default:
		return false
	}
}

// agentStatus is status.agent from a heartbeat, received at now.
func agentStatus(st protocol.Status, now metav1.Time) *v1alpha1.AgentStatus {
	a := &v1alpha1.AgentStatus{
		Status:         clip(st.Agent.State, maxShort),
		LastHeartbeat:  &now,
		Attached:       st.Agent.Attached,
		Agentd:         clip(st.Agentd, maxShort),
		Boot:           clip(st.Boot, maxShort),
		ConversationID: clip(st.Agent.ConversationID, maxShort),
		Message:        clip(st.Agent.Error, maxMessage),
	}
	if t := st.Agent.LastActivity; t != nil && !t.IsZero() {
		lt := metav1.NewTime(*t)
		a.LastActivity = &lt
	}
	if ws := st.Workspace; ws != nil {
		a.Branch = clip(ws.Branch, maxShort*2)
		a.Head = clip(ws.Head, maxShort)
	}
	for _, p := range st.Problems {
		if len(a.Problems) == maxProblems {
			break
		}
		line := p.Name + ": " + p.State
		if len(p.Notes) > 0 {
			line += ": " + p.Notes[0]
		}
		a.Problems = append(a.Problems, clip(line, maxProblem))
	}
	a.ProjectBootstrap = projectBootstrapStatus(st.ProjectBootstrap)
	if t := st.Agent.Task; t != nil {
		a.Task = &v1alpha1.TaskStatus{
			ExitCode:   clampInt32(int64(t.ExitCode)),
			FinishedAt: metav1.NewTime(t.FinishedAt),
			TimedOut:   t.TimedOut,
			Subtype:    clip(t.Subtype, maxShort),
			IsError:    t.IsError,
			NumTurns:   clampInt32(int64(t.NumTurns)),
		}
	}
	return a
}

// agentBriefStatus copies only a summoned remote session's closed delivery
// word. This is the pod's claim; the operator never acts on it (OP795, O12).
// Missing or malformed evidence is omitted, including on an older heartbeat.
func agentBriefStatus(sess *v1alpha1.AgentSession, brief string) string {
	if sess.Spec.Caller == "" || sess.Spec.Mode != v1alpha1.ModeRemote || sess.Spec.Prompt == "" {
		return ""
	}
	switch brief {
	case protocol.BriefPending, protocol.BriefLaunched, protocol.BriefUnconfirmed, protocol.BriefNotLaunched:
		return brief
	}
	return ""
}

// agentStartStatus is status.agent.start (DESIGN-064 6.9, OP791): how a
// summoned task's start went after its model pre-flight. The record comes
// from the session's own pod, so only the fixed set is copied, for a
// summoned task only: spec.model alone; spec.summon.fallbackModel beside the
// cause spec.model gave (a refused model, a quota refusal or no answer); or
// a failure from protocol.StartFailures alone. Anything else is dropped,
// never refused, as projectBootstrapStatus drops unknown values, so the
// heartbeat that carries it still counts. Once a record is stored it is
// kept, whatever a later heartbeat says or omits.
func agentStartStatus(sess *v1alpha1.AgentSession, stored *v1alpha1.AgentStatus, rec *protocol.StartRecord) *v1alpha1.AgentStartStatus {
	if stored != nil && stored.Start != nil {
		kept := *stored.Start
		return &kept
	}
	if rec == nil || sess.Spec.Caller == "" || sess.Spec.Summon == nil || sess.Spec.Mode != v1alpha1.ModeTask {
		return nil
	}
	switch {
	case rec.Model != "" && rec.Failure == "" && rec.FallbackCause == "":
		if rec.Model != sess.Spec.Model {
			return nil
		}
		return &v1alpha1.AgentStartStatus{Model: rec.Model}
	case rec.Model != "" && rec.Failure == "":
		if rec.Model != sess.Spec.Summon.FallbackModel || rec.FallbackCause == protocol.StartFailureLoginRejected || !protocol.InSet(protocol.StartFailures, rec.FallbackCause) {
			return nil
		}
		return &v1alpha1.AgentStartStatus{Model: rec.Model, FallbackCause: rec.FallbackCause}
	case rec.Model == "" && rec.FallbackCause == "" && protocol.InSet(protocol.StartFailures, rec.Failure):
		return &v1alpha1.AgentStartStatus{Failure: rec.Failure}
	}
	return nil
}

// projectBootstrapStatus is status.agent.projectBootstrap from agentd's
// report (DESIGN-006, reason codes). It copies only values the CRD accepts:
// an unknown state drops the report, an item with an unknown state or an
// invalid name is left out, and an unknown step, reason or cause is cleared,
// so a newer agentd never fails an older operator's heartbeat.
func projectBootstrapStatus(pb *protocol.ProjectBootstrap) *v1alpha1.ProjectBootstrapStatus {
	if pb == nil || !protocol.InSet(protocol.BootstrapStates, pb.State) {
		return nil
	}
	known := func(set []string, v string) string {
		if protocol.InSet(set, v) {
			return v
		}
		return ""
	}
	out := &v1alpha1.ProjectBootstrapStatus{State: pb.State, Reason: known(protocol.CatalogReasons, pb.Reason)}
	if catalogRevision.MatchString(pb.CatalogRevision) {
		out.CatalogRevision = pb.CatalogRevision
	}
	for _, repo := range pb.Repositories {
		if len(out.Repositories) == protocol.MaxBootstrapRepositories {
			break
		}
		if !projectcatalog.ValidName(repo.Name) || !protocol.InSet(protocol.BootstrapRepositoryStates, repo.State) {
			continue
		}
		out.Repositories = append(out.Repositories, v1alpha1.ProjectBootstrapRepositoryStatus{
			Name: repo.Name, State: repo.State,
			Step: known(protocol.BootstrapSteps, repo.Step), Reason: known(protocol.RepositoryReasons, repo.Reason),
		})
	}
	for _, project := range pb.Projects {
		if len(out.Projects) == protocol.MaxBootstrapProjects {
			break
		}
		if !projectcatalog.ValidName(project.Name) || !protocol.InSet(protocol.BootstrapProjectStates, project.State) {
			continue
		}
		p := v1alpha1.ProjectBootstrapProjectStatus{
			Name: project.Name, State: project.State,
			Reason: known(protocol.RootReasons, project.Reason), Cause: known(protocol.RepositoryReasons, project.Cause),
		}
		if projectcatalog.ValidName(project.Repository) {
			p.Repository = project.Repository
		}
		out.Projects = append(out.Projects, p)
	}
	return out
}

var catalogRevision = regexp.MustCompile(`^[a-f0-9]{64}$`)

// usageStatus is status.usage from agentd's cost record (V-16). The cost is a
// decimal string because CRDs avoid floats.
func usageStatus(u protocol.Usage) *v1alpha1.UsageStatus {
	cost := u.CostUSD
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		cost = 0
	}
	return &v1alpha1.UsageStatus{
		CostUSD:      strconv.FormatFloat(cost, 'f', -1, 64),
		InputTokens:  max(u.InputTokens, 0),
		OutputTokens: max(u.OutputTokens, 0),
	}
}

// clipRemoteTitle keeps a launch title inside the 128-byte status field.
// clip adds an ellipsis after the cut, so the cut itself is shorter than 128.
func clipRemoteTitle(s string) string {
	const mark = "…"
	if len(s) <= maxShort {
		return s
	}
	return clip(s, maxShort-len(mark))
}

// clip cuts s to at most n bytes on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.TrimSpace(s) + "…"
}

func clampInt32(v int64) int32 {
	switch {
	case v > math.MaxInt32:
		return math.MaxInt32
	case v < math.MinInt32:
		return math.MinInt32
	}
	return int32(v)
}
