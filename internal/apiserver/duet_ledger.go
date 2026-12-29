package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/summonledger"
)

const (
	duetLedgerName    = "dev-env-duet-starts"
	duetLedgerKey     = "claude-duet"
	duetLedgerSchema  = "dev-env.duet-starts.v1"
	duetLedgerWindow  = 24 * time.Hour
	duetLedgerBytes   = 64 << 10
	duetLedgerRetries = 8
	duetCreateAttempt = v1alpha1.LabelPrefix + "duet-create-attempt"

	duetPending = "pending"
	duetCreated = "created"
	duetFailed  = "failed"
)

type duetCharge struct {
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
	Hash    string    `json:"hash"`
	Name    string    `json:"name"`
	Attempt string    `json:"attempt"`
	State   string    `json:"state"`
}

// A resume takes capacity but does not charge the daily budget. The exact
// resourceVersion fences its patch, including after an uncertain response.
type duetResume struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
	RV   string    `json:"resourceVersion"`
}

type duetLedger struct {
	Schema  string       `json:"schema"`
	Clock   time.Time    `json:"clock"`
	Charges []duetCharge `json:"charges"`
	Resumes []duetResume `json:"resumes"`
}

var duetRequestHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func decodeDuetLedger(raw string) (duetLedger, error) {
	var entry duetLedger
	malformed := errors.New("malformed Claude Duet start ledger")
	strict, err := kjson.UnmarshalStrict([]byte(raw), &entry)
	if err != nil || len(strict) != 0 || entry.Schema != duetLedgerSchema ||
		entry.Clock.IsZero() || entry.Charges == nil || entry.Resumes == nil {
		return entry, malformed
	}
	ids, pendingNames := map[string]bool{}, map[string]bool{}
	for _, ch := range entry.Charges {
		if !summonledger.DispatchIDPattern.MatchString(ch.ID) || ids[ch.ID] ||
			ch.At.IsZero() || ch.At.After(entry.Clock) || !duetRequestHash.MatchString(ch.Hash) ||
			len(validation.IsDNS1123Label(ch.Name)) != 0 ||
			!summonledger.DispatchIDPattern.MatchString(ch.Attempt) {
			return entry, malformed
		}
		ids[ch.ID] = true
		switch ch.State {
		case duetPending:
			if pendingNames[ch.Name] {
				return entry, malformed
			}
			pendingNames[ch.Name] = true
		case duetCreated, duetFailed:
		default:
			return entry, malformed
		}
	}
	for _, hold := range entry.Resumes {
		if len(validation.IsDNS1123Label(hold.Name)) != 0 || hold.UID == "" || hold.RV == "" || pendingNames[hold.Name] {
			return entry, malformed
		}
		pendingNames[hold.Name] = true
	}
	return entry, nil
}

func duetLedgerUnavailable(state string) *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet start ledger %s/%s %s",
		callerPolicyNamespace, duetLedgerName, state)
}

func (s *Server) readDuetLedger(ctx context.Context) (*corev1.ConfigMap, duetLedger, error) {
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: callerPolicyNamespace, Name: duetLedgerName}
	if s.Live == nil || s.Client == nil {
		return nil, duetLedger{}, duetLedgerUnavailable("is unreadable")
	}
	if err := s.Live.Get(ctx, key, &cm); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return nil, duetLedger{}, duetLedgerUnavailable("is missing")
		default:
			return nil, duetLedger{}, duetLedgerUnavailable("is unreadable")
		}
	}
	if !cm.DeletionTimestamp.IsZero() || cm.ResourceVersion == "" || (cm.Immutable != nil && *cm.Immutable) {
		return nil, duetLedger{}, duetLedgerUnavailable("is unwritable")
	}
	raw, present := cm.Data[duetLedgerKey]
	if !present {
		return nil, duetLedger{}, duetLedgerUnavailable("is missing its claude-duet entry")
	}
	if len(raw) > duetLedgerBytes {
		return nil, duetLedger{}, duetLedgerUnavailable("is full")
	}
	entry, err := decodeDuetLedger(raw)
	if err != nil {
		return nil, duetLedger{}, duetLedgerUnavailable("is malformed")
	}
	return &cm, entry, nil
}

func (s *Server) writeDuetLedger(ctx context.Context, cm *corev1.ConfigMap, entry duetLedger) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return duetLedgerUnavailable("cannot be encoded")
	}
	if len(raw) > duetLedgerBytes {
		return duetLedgerUnavailable("is full")
	}
	cm.Data[duetLedgerKey] = string(raw)
	// Update carries the resourceVersion of the uncached read. A writer never
	// sets it itself, patches without a precondition, or recreates the object.
	err = s.Client.Update(ctx, cm, client.FieldOwner("dev-env-duet-starts"))
	switch {
	case err == nil, apierrors.IsConflict(err):
		return err
	case apierrors.IsNotFound(err):
		return duetLedgerUnavailable("is missing")
	default:
		return duetLedgerUnavailable("could not be written")
	}
}

type duetSessions map[string]*v1alpha1.AgentSession

func (s *Server) listDuetAdmissionSessions(ctx context.Context) (duetSessions, error) {
	var list v1alpha1.AgentSessionList
	if err := s.Live.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return nil, fromKubeError(err, "count Claude Duet sessions")
	}
	sessions := make(duetSessions, len(list.Items))
	for i := range list.Items {
		sessions[list.Items[i].Name] = &list.Items[i]
	}
	return sessions, nil
}

func (ch duetCharge) matches(sess *v1alpha1.AgentSession) bool {
	return sess != nil && sess.Spec.Parent == duetAccount && sess.Annotations[duetCreateAttempt] == ch.Attempt
}

// Read the ledger before listing sessions. Every in-flight write is then
// visible as either a reservation or a matching Session. If the other writer
// changed the ledger after we read it, our update conflicts.
func (e *duetLedger) observe(sessions duetSessions) {
	for i := range e.Charges {
		ch := &e.Charges[i]
		if ch.State == duetPending && ch.matches(sessions[ch.Name]) {
			ch.State = duetCreated
		}
	}
	e.Resumes = slices.DeleteFunc(e.Resumes, func(hold duetResume) bool {
		sess := sessions[hold.Name]
		return sess == nil || sess.UID != hold.UID || sess.ResourceVersion != hold.RV
	})
}

func (e *duetLedger) prune(now time.Time) {
	e.Clock = now
	e.Charges = slices.DeleteFunc(e.Charges, func(ch duetCharge) bool {
		// A pending create can still land. Age alone cannot release its slot.
		return ch.State != duetPending && now.Sub(ch.At) > duetLedgerWindow
	})
}

func (e duetLedger) checkCapacity(sessions duetSessions, except types.UID, limit int32) error {
	used := len(e.Resumes)
	for _, ch := range e.Charges {
		if ch.State == duetPending {
			used++
		}
	}
	for _, sess := range sessions {
		if sess.Spec.Parent == duetAccount && (except == "" || sess.UID != except) && duetUnfinished(sess) {
			used++
		}
	}
	if used >= int(limit) {
		return tooManyRequests("Claude Duet has reached its %d unfinished session limit (including unconfirmed starts or resumes)", limit)
	}
	return nil
}

func duetUnfinished(sess *v1alpha1.AgentSession) bool {
	if unfinished(sess) {
		return true
	}
	if sess.Spec.OperatingMode != v1alpha1.OperatingModeRunning || !sess.DeletionTimestamp.IsZero() ||
		sess.Annotations[v1alpha1.AnnotationResumedAt] == "" {
		return false
	}
	// Between the optimistic resume patch and reconciliation, status can
	// still describe the previous generation. A stale terminal phase or
	// heartbeat must not open a second slot.
	ready := meta.FindStatusCondition(sess.Status.Conditions, controller.ConditionPodReady)
	if ready == nil || ready.ObservedGeneration != sess.Generation {
		return true
	}
	if sess.Status.Phase == v1alpha1.PhasePending {
		return true
	}
	resumed, _ := time.Parse(time.RFC3339, sess.Annotations[v1alpha1.AnnotationResumedAt])
	return sess.Status.Phase == v1alpha1.PhaseRunning && sess.Status.Agent != nil &&
		(sess.Status.Agent.LastHeartbeat == nil || !sess.Status.Agent.LastHeartbeat.After(resumed))
}
