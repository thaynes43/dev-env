// Package asks stores agent asks for the operator API (OpenProject Epic #254).
// The routes exist only when the operator is started with --enable-asks.
// v1 does not deliver an answer through the inbox: the requester reads the ask.
package asks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	// Namespace is the only namespace asks are stored in.
	Namespace = "dev-agents"
	// RequesterLabel is the digest of the creating session.
	RequesterLabel = "coordination.dev-env.haynesops.com/ask-requester"
	// StateLabel is the stored lifecycle, used to count open asks.
	StateLabel = "coordination.dev-env.haynesops.com/ask-state"
	// TypeLabel is the ask kind. Grant opens are counted with it, apart from
	// the 16 info and approval slots.
	TypeLabel = "coordination.dev-env.haynesops.com/ask-type"
	// OriginLabel marks a broker-created grant ask. Session create drops it.
	OriginLabel = "coordination.dev-env.haynesops.com/ask-origin"
	// BrokerOrigin is the only value stored on OriginLabel. The store writes
	// it only when Requester.Origin is exactly this, in the create call.
	// A session caller leaves Requester.Origin empty, and body labels are ignored.
	BrokerOrigin = "broker"

	// DefaultOpenPerRequester is the cap on stored-open info and approval asks
	// for one session. An open ask that has lapsed still counts until its
	// state label changes. Grant asks do not use this cap.
	DefaultOpenPerRequester int64 = 16
	// DefaultOpenGrantsPerRequester is the cap on open grant asks for one session.
	DefaultOpenGrantsPerRequester int64 = 3
	// DefaultOpenGrantsPerNamespace is the cap on open grant asks in the namespace.
	DefaultOpenGrantsPerNamespace int64 = 48
	// DefaultTotalPerRequester is the lifetime cap for one session.
	DefaultTotalPerRequester int64 = 512
	// DefaultPerNamespace is the cap on asks in the namespace.
	DefaultPerNamespace int64 = 4096
	// openRecountLimit is the most open-labelled asks one create recount reads.
	openRecountLimit = 512
)

var (
	// ErrNotFound means the id is unknown, or it is not the requester's ask.
	ErrNotFound = errors.New("ask not found")
	// ErrConflict means this request id already created a different body, or
	// the ask kept changing across retries.
	ErrConflict = errors.New("ask requestId was already used for a different body")
	// ErrLimit means a create would pass a count bound. A retry of an existing
	// ask is not a create and is not refused.
	ErrLimit = errors.New("ask limit reached")
	// ErrUnavailable means the store could not confirm a read or a write.
	ErrUnavailable = errors.New("asks are unavailable")
	// ErrCreateUnconfirmed means the create request left the client and this
	// call cannot prove the Ask was not stored. That includes a status
	// initialisation or final read that failed after the object was created.
	// The caller must not create again. A missing Ask denies the grant.
	ErrCreateUnconfirmed = errors.New("ask create was not confirmed")
	// ErrCreateNotAfter means CreateNotAfter was already reached. The create
	// request was not sent and nothing was stored.
	ErrCreateNotAfter = errors.New("ask create is past its deadline")
)

// LimitError is a refused create. Scope is LimitOpen, LimitOpenGrant,
// LimitOpenGrantNamespace, LimitRequester or LimitNamespace.
type LimitError struct{ Scope string }

func (e *LimitError) Error() string { return "ask limit reached: " + e.Scope }
func (e *LimitError) Unwrap() error { return ErrLimit }

// Limits are the count bounds. A zero field takes the default.
type Limits struct {
	OpenPerRequester       int64
	OpenGrantsPerRequester int64
	OpenGrantsPerNamespace int64
	TotalPerRequester      int64
	PerNamespace           int64
}

func (l Limits) effective() Limits {
	if l.OpenPerRequester <= 0 {
		l.OpenPerRequester = DefaultOpenPerRequester
	}
	if l.OpenGrantsPerRequester <= 0 {
		l.OpenGrantsPerRequester = DefaultOpenGrantsPerRequester
	}
	if l.OpenGrantsPerNamespace <= 0 {
		l.OpenGrantsPerNamespace = DefaultOpenGrantsPerNamespace
	}
	if l.TotalPerRequester <= 0 {
		l.TotalPerRequester = DefaultTotalPerRequester
	}
	if l.PerNamespace <= 0 {
		l.PerNamespace = DefaultPerNamespace
	}
	return l
}

// KubeStore reads asks from the API server (Live) and writes them through Client.
// Counts follow the taskclaim.CheckRoom pattern: an uncached metadata list,
// then create. When the open-label count is already at its bound, one uncached
// list of that requester's open-labelled asks (at most openRecountLimit)
// recounts those that are still effectively open and repairs the other labels.
// Racing creates can pass the same count.
type KubeStore struct {
	Client    client.Client
	Live      client.Reader
	Namespace string
	Limits    Limits
	Log       logr.Logger
	// CreateNotAfter, with Now, is checked immediately before the create
	// request is sent, after the store's own count list. Zero means the
	// caller has no deadline. The session path leaves both unset.
	CreateNotAfter time.Time
	// Now is the caller's clock for CreateNotAfter. Nil skips that check.
	Now func() time.Time
}

func (s KubeStore) ready() error {
	if s.Client == nil || s.Live == nil || s.Namespace != Namespace {
		return ErrUnavailable
	}
	return nil
}

func (s KubeStore) log() logr.Logger {
	if s.Log.GetSink() == nil {
		return logr.Discard()
	}
	return s.Log
}

func (s KubeStore) logWrite(err error, id string) {
	s.log().Error(nil, "ask write failed", "id", id, "reason", string(apierrors.ReasonForError(err)))
}

// Create stores an ask, or returns the one this requester and request id already
// stored. created is false when the returned ask already existed. now is
// truncated to whole seconds and used as createdAt.
func (s KubeStore) Create(ctx context.Context, req Requester, in apiv1.AskCreateRequest, now time.Time) (apiv1.Ask, bool, error) {
	if err := s.ready(); err != nil {
		return apiv1.Ask{}, false, err
	}
	if req.Namespace != Namespace || req.Name == "" || req.UID == "" {
		return apiv1.Ask{}, false, ErrUnavailable
	}
	// Resolve an identical retry before ValidateAt. An approval retried near
	// scope.expiresAt is still the same request; the clock must not turn it into
	// a 400.
	in, err := normalizeCreate(in)
	if err != nil {
		return apiv1.Ask{}, false, err
	}
	if !apiv1.ValidAskRequestID(in.RequestID) {
		return apiv1.Ask{}, false, fmt.Errorf("%w: requestId: must match ^[A-Za-z0-9-]{8,64}$", apiv1.ErrAskInvalid)
	}
	name := Name(req, in.RequestID)
	digest, err := requestDigest(in)
	if err != nil {
		return apiv1.Ask{}, false, err
	}
	existing, err := s.load(ctx, name)
	if err == nil {
		return s.finishExisting(ctx, existing, req, digest)
	}
	if !errors.Is(err, ErrNotFound) {
		return apiv1.Ask{}, false, err
	}
	made, err := prepare(req, in, now)
	if err != nil {
		return apiv1.Ask{}, false, err
	}
	if err := s.checkRoom(ctx, req, now, in.Type); err != nil {
		return apiv1.Ask{}, false, err
	}
	// The count list above can move the caller's clock. This is the last
	// check before the request is sent. Nothing has been stored.
	if s.Now != nil && !s.CreateNotAfter.IsZero() && !s.Now().Before(s.CreateNotAfter) {
		return apiv1.Ask{}, false, ErrCreateNotAfter
	}
	obj := &coord.Ask{
		TypeMeta:   metav1.TypeMeta{APIVersion: coord.GroupVersion.String(), Kind: "Ask"},
		ObjectMeta: metav1.ObjectMeta{Name: made.Name, Namespace: s.Namespace, Labels: made.Labels},
		Spec:       made.Spec,
	}
	if err := s.Client.Create(ctx, obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			existing, rerr := s.load(ctx, made.Name)
			if rerr != nil {
				return apiv1.Ask{}, false, createUnconfirmed(rerr)
			}
			wire, _, ferr := s.finishExisting(ctx, existing, req, digest)
			if ferr != nil && !errors.Is(ferr, ErrConflict) {
				return apiv1.Ask{}, false, createUnconfirmed(ferr)
			}
			return wire, false, ferr
		}
		s.logWrite(err, made.Name)
		stored := fmt.Errorf("%w: ask was not stored", ErrUnavailable)
		// A definitive apiserver refusal did not persist the object.
		// Anything else left the client and may have committed.
		if createRefusedBeforeCommit(err) {
			return apiv1.Ask{}, false, stored
		}
		return apiv1.Ask{}, false, createUnconfirmed(stored)
	}
	if err := s.ensureOpen(ctx, obj); err != nil {
		return apiv1.Ask{}, false, createUnconfirmed(err)
	}
	fresh, err := s.load(ctx, obj.Name)
	if err != nil {
		return apiv1.Ask{}, false, createUnconfirmed(err)
	}
	wire, err := toWire(fresh)
	if err != nil {
		// The object is already stored. A validation failure on the read-back
		// is not proof the create was refused.
		return apiv1.Ask{}, false, createUnconfirmed(err)
	}
	return wire, true, nil
}

// createRefusedBeforeCommit reports an apiserver rejection that does not
// persist the object. The create request was sent, and the refusal is the
// proof it did not commit.
func createRefusedBeforeCommit(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsMethodNotSupported(err) || apierrors.IsUnsupportedMediaType(err)
}

func createUnconfirmed(err error) error {
	return fmt.Errorf("%w: %w", ErrCreateUnconfirmed, err)
}

func (s KubeStore) finishExisting(ctx context.Context, obj *coord.Ask, req Requester, digest string) (apiv1.Ask, bool, error) {
	if !owns(obj, req) {
		return apiv1.Ask{}, false, ErrConflict
	}
	if obj.Spec.RequestDigest != digest {
		return apiv1.Ask{}, false, ErrConflict
	}
	if err := s.ensureOpen(ctx, obj); err != nil {
		return apiv1.Ask{}, false, err
	}
	wire, err := toWire(obj)
	return wire, false, err
}

// Get returns one ask by id. It does not apply the caller: the route does.
func (s KubeStore) Get(ctx context.Context, id string) (apiv1.Ask, error) {
	if err := s.ready(); err != nil {
		return apiv1.Ask{}, err
	}
	obj, err := s.load(ctx, id)
	if err != nil {
		return apiv1.Ask{}, err
	}
	return toWire(obj)
}

// ListByRequester returns the requester's asks, unsorted. The requester label
// selects candidates; each kept item must also name this session in
// spec.context. The bool is true when one stored record was skipped.
func (s KubeStore) ListByRequester(ctx context.Context, req Requester) ([]apiv1.Ask, bool, error) {
	if err := s.ready(); err != nil {
		return nil, false, err
	}
	if req.Namespace != Namespace || req.Name == "" || req.UID == "" {
		return nil, false, ErrUnavailable
	}
	items, incomplete, err := s.list(ctx, client.MatchingLabels{RequesterLabel: requesterValue(req)})
	if err != nil {
		return nil, false, err
	}
	kept := make([]apiv1.Ask, 0, len(items))
	for _, item := range items {
		if item.Context.SessionName == req.Name && item.Context.SessionUID == req.UID {
			kept = append(kept, item)
		}
	}
	return kept, incomplete, nil
}

// ListOpen returns asks whose stored state label is open. A lapsed ask stays
// in this set until a recount or another label write changes it. Callers apply
// EffectiveState. The bool is true when one stored record was skipped.
func (s KubeStore) ListOpen(ctx context.Context) ([]apiv1.Ask, bool, error) {
	if err := s.ready(); err != nil {
		return nil, false, err
	}
	return s.list(ctx, client.MatchingLabels{StateLabel: string(apiv1.AskStateOpen)})
}

// ListNamespace returns every ask in the namespace, unsorted. The bool is true
// when one stored record was skipped.
func (s KubeStore) ListNamespace(ctx context.Context) ([]apiv1.Ask, bool, error) {
	if err := s.ready(); err != nil {
		return nil, false, err
	}
	return s.list(ctx, nil)
}

// WithdrawIdentity is the Ask the caller already accepted. Withdraw checks
// it against the object it has just read, on every attempt, including each
// conflict retry. The zero value withdraws an ask that is not a grant ask.
// A grant ask is withdrawn only when every field matches that object.
type WithdrawIdentity struct {
	AskUID      types.UID
	Origin      string
	RequestID   string
	SessionName string
	SessionUID  string
	GrantUID    string
}

// Withdraw sets an open ask to withdrawn. The requester must own it. An ask
// that is not effectively open, including one that has lapsed, is refused
// with ErrAskNotOpen (409). now is truncated to whole seconds. ident is
// checked on every read before any write.
func (s KubeStore) Withdraw(ctx context.Context, id string, req Requester, now time.Time, ident WithdrawIdentity) (apiv1.Ask, error) {
	if err := s.ready(); err != nil {
		return apiv1.Ask{}, err
	}
	if req.Namespace != Namespace || req.Name == "" || req.UID == "" {
		return apiv1.Ask{}, ErrUnavailable
	}
	now = whole(now)
	for attempt := 0; attempt < 4; attempt++ {
		obj, err := s.load(ctx, id)
		if err != nil {
			return apiv1.Ask{}, err
		}
		if !owns(obj, req) {
			return apiv1.Ask{}, ErrNotFound
		}
		if obj.Spec.Type == string(apiv1.AskTypeGrant) || ident.AskUID != "" {
			if !withdrawIdentityOK(obj, ident) {
				return apiv1.Ask{}, ErrNotFound
			}
		}
		wire, err := toWire(obj)
		if err != nil {
			return apiv1.Ask{}, err
		}
		if wire.EffectiveState(now) != apiv1.AskStateOpen {
			return apiv1.Ask{}, apiv1.ErrAskNotOpen
		}
		obj.Status.State = string(apiv1.AskStateWithdrawn)
		if err := s.Client.Status().Update(ctx, obj); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			s.logWrite(err, id)
			return apiv1.Ask{}, fmt.Errorf("%w: ask was not withdrawn", ErrUnavailable)
		}
		s.syncLabel(ctx, id, string(apiv1.AskStateWithdrawn), &ident)
		fresh, err := s.load(ctx, id)
		if err != nil {
			return apiv1.Ask{}, err
		}
		return toWire(fresh)
	}
	return apiv1.Ask{}, fmt.Errorf("%w: the ask kept changing", ErrConflict)
}

// Answer records the portal's answer once. now is truncated to whole seconds
// and stored as answeredAt. The same issuer, subject and answer retry returns
// the stored ask. A different answer, or a withdrawn ask, returns ErrAskNotOpen.
// A lapsed ask returns ErrAskExpired.
func (s KubeStore) Answer(ctx context.Context, id string, in apiv1.AskAnswerRequest, now time.Time) (apiv1.Ask, error) {
	if err := s.ready(); err != nil {
		return apiv1.Ask{}, err
	}
	now = whole(now)
	in.Text = apiv1.NormalizeAskText(in.Text)
	if err := in.Validate(); err != nil {
		return apiv1.Ask{}, err
	}
	for attempt := 0; attempt < 4; attempt++ {
		obj, err := s.load(ctx, id)
		if err != nil {
			return apiv1.Ask{}, err
		}
		wire, err := toWire(obj)
		if err != nil {
			return apiv1.Ask{}, err
		}
		if err := in.ValidateForAt(wire, now); err != nil {
			if errors.Is(err, apiv1.ErrAskNotOpen) && sameAnswer(obj, in) {
				s.syncLabel(ctx, id, string(apiv1.AskStateAnswered), nil)
				return wire, nil
			}
			return apiv1.Ask{}, err
		}
		applyAnswer(obj, in, now)
		if _, nerr := toWire(obj); nerr != nil {
			return apiv1.Ask{}, nerr
		}
		if err := s.Client.Status().Update(ctx, obj); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			s.logWrite(err, id)
			return apiv1.Ask{}, fmt.Errorf("%w: ask answer was not stored", ErrUnavailable)
		}
		s.syncLabel(ctx, id, string(apiv1.AskStateAnswered), nil)
		fresh, err := s.load(ctx, id)
		if err != nil {
			return apiv1.Ask{}, err
		}
		return toWire(fresh)
	}
	return apiv1.Ask{}, fmt.Errorf("%w: the ask kept changing", ErrConflict)
}

func applyAnswer(obj *coord.Ask, in apiv1.AskAnswerRequest, now time.Time) {
	obj.Status.State = string(apiv1.AskStateAnswered)
	obj.Status.Answer = &coord.AskAnswer{
		OptionID: in.OptionID, Text: in.Text, AnsweredAt: metav1.NewTime(now),
		AnsweredBy: coord.AskActor{Issuer: in.Actor.Issuer, Subject: in.Actor.Subject, DisplayName: in.Actor.DisplayName, Username: in.Actor.Username},
	}
	if in.Approved != nil {
		v := *in.Approved
		obj.Status.Answer.Approved = &v
	}
}

// withdrawIdentityOK reports whether this read is still the Ask the caller
// named. The origin has to be the broker's, and the grant, the request id,
// the session and the object UID all have to match.
func withdrawIdentityOK(obj *coord.Ask, ident WithdrawIdentity) bool {
	if obj == nil || ident.AskUID == "" || obj.UID != ident.AskUID {
		return false
	}
	if ident.Origin != BrokerOrigin || obj.Labels[OriginLabel] != ident.Origin {
		return false
	}
	if obj.Spec.Type != string(apiv1.AskTypeGrant) || obj.Spec.Grant == nil {
		return false
	}
	if obj.Spec.RequestID != ident.RequestID || obj.Spec.Grant.UID != ident.GrantUID {
		return false
	}
	return obj.Spec.Context.SessionName == ident.SessionName && obj.Spec.Context.SessionUID == ident.SessionUID
}

func owns(obj *coord.Ask, req Requester) bool {
	return obj.Namespace == req.Namespace && obj.Labels[RequesterLabel] == requesterValue(req) &&
		obj.Spec.Context.SessionName == req.Name && obj.Spec.Context.SessionUID == req.UID
}

func sameAnswer(obj *coord.Ask, in apiv1.AskAnswerRequest) bool {
	if obj.Status.State != string(apiv1.AskStateAnswered) || obj.Status.Answer == nil {
		return false
	}
	got := obj.Status.Answer
	return got.OptionID == in.OptionID && got.Text == in.Text && sameBool(got.Approved, in.Approved) &&
		got.AnsweredBy.Issuer == in.Actor.Issuer && got.AnsweredBy.Subject == in.Actor.Subject
}

func sameBool(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s KubeStore) ensureOpen(ctx context.Context, obj *coord.Ask) error {
	if obj.Status.State != "" {
		return nil
	}
	obj.Status.State = string(apiv1.AskStateOpen)
	if err := s.Client.Status().Update(ctx, obj); err != nil {
		if apierrors.IsConflict(err) {
			fresh, gerr := s.load(ctx, obj.Name)
			if gerr != nil {
				return gerr
			}
			*obj = *fresh
			if obj.Status.State == "" {
				return fmt.Errorf("%w: ask status was not stored", ErrUnavailable)
			}
			return nil
		}
		s.logWrite(err, obj.Name)
		return fmt.Errorf("%w: ask status was not stored", ErrUnavailable)
	}
	return nil
}

func (s KubeStore) syncLabel(ctx context.Context, name, state string, ident *WithdrawIdentity) {
	if err := s.setStateLabel(ctx, name, state, ident); err != nil {
		s.log().Error(nil, "ask state label was not updated", "id", name, "state", state, "reason", string(apierrors.ReasonForError(err)))
	}
}

// setStateLabel writes the state label. ident, when it names an Ask, is
// checked on every read, including each retry. The patch tests that Ask's
// UID and resourceVersion, so a replacement between the read and the patch
// is refused. A label-only patch leaves the immutable spec out of the write.
func (s KubeStore) setStateLabel(ctx context.Context, name, state string, ident *WithdrawIdentity) error {
	for attempt := 0; attempt < 4; attempt++ {
		obj, err := s.load(ctx, name)
		if err != nil {
			return err
		}
		if ident != nil && ident.AskUID != "" && !withdrawIdentityOK(obj, *ident) {
			return ErrNotFound
		}
		if obj.Labels != nil && obj.Labels[StateLabel] == state {
			return nil
		}
		if obj.GetUID() == "" || obj.GetResourceVersion() == "" {
			return fmt.Errorf("%w: ask has no uid or resourceVersion", ErrUnavailable)
		}
		raw, err := stateLabelPatch(obj, state)
		if err != nil {
			return err
		}
		if err := s.Client.Patch(ctx, obj.DeepCopy(), client.RawPatch(types.JSONPatchType, raw)); err != nil {
			if apierrors.IsNotFound(err) {
				return err
			}
			continue
		}
		return nil
	}
	return ErrConflict
}

func stateLabelPatch(obj *coord.Ask, state string) ([]byte, error) {
	ops := []any{
		map[string]any{"op": "test", "path": "/metadata/uid", "value": string(obj.GetUID())},
		map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": obj.GetResourceVersion()},
	}
	if len(obj.GetLabels()) == 0 {
		ops = append(ops, map[string]any{
			"op": "add", "path": "/metadata/labels",
			"value": map[string]string{StateLabel: state},
		})
	} else {
		op := "add"
		if _, ok := obj.GetLabels()[StateLabel]; ok {
			op = "replace"
		}
		ops = append(ops, map[string]any{
			"op": op, "path": "/metadata/labels/" + jsonPointerToken(StateLabel), "value": state,
		})
	}
	return json.Marshal(ops)
}

func jsonPointerToken(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}

func (s KubeStore) load(ctx context.Context, name string) (*coord.Ask, error) {
	if !apiv1.ValidAskID(name) {
		return nil, ErrNotFound
	}
	var obj coord.Ask
	if err := s.Live.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrNotFound
		}
		s.logWrite(err, name)
		return nil, fmt.Errorf("%w: ask was not read", ErrUnavailable)
	}
	if obj.DeletionTimestamp != nil || obj.Name != obj.Spec.ID || obj.Namespace != s.Namespace {
		return nil, ErrNotFound
	}
	return &obj, nil
}

func (s KubeStore) list(ctx context.Context, sel client.ListOption) ([]apiv1.Ask, bool, error) {
	var out []apiv1.Ask
	incomplete := false
	cursor := ""
	for page := 0; page < 20; page++ {
		list := &coord.AskList{}
		opts := []client.ListOption{client.InNamespace(s.Namespace), client.Limit(500)}
		if sel != nil {
			opts = append(opts, sel)
		}
		if cursor != "" {
			opts = append(opts, client.Continue(cursor))
		}
		if err := s.Live.List(ctx, list, opts...); err != nil {
			s.log().Error(nil, "ask list failed", "reason", string(apierrors.ReasonForError(err)))
			return nil, false, fmt.Errorf("%w: ask list failed", ErrUnavailable)
		}
		for i := range list.Items {
			wire, err := toWire(&list.Items[i])
			if err != nil {
				s.log().Error(nil, "ask record skipped", "id", list.Items[i].Name, "reason", "unreadable")
				incomplete = true
				continue
			}
			out = append(out, wire)
		}
		cursor = list.Continue
		if cursor == "" {
			return out, incomplete, nil
		}
	}
	return nil, false, fmt.Errorf("%w: ask list did not finish", ErrUnavailable)
}

// nonGrantOpenSelector matches this requester's open asks that are not grants.
// A missing type label still matches, so an ask stored before the type label
// counts toward the 16 info and approval slots.
func nonGrantOpenSelector(who string) (labels.Selector, error) {
	sel := labels.SelectorFromSet(labels.Set{
		RequesterLabel: who,
		StateLabel:     string(apiv1.AskStateOpen),
	})
	req, err := labels.NewRequirement(TypeLabel, selection.NotEquals, []string{string(apiv1.AskTypeGrant)})
	if err != nil {
		return nil, err
	}
	return sel.Add(*req), nil
}

func (s KubeStore) checkRoom(ctx context.Context, req Requester, now time.Time, kind apiv1.AskType) error {
	now = whole(now)
	lim := s.Limits.effective()
	who := requesterValue(req)
	type roomCheck struct {
		scope   string
		sel     client.ListOption
		max     int64
		recount func() (int64, bool, error)
	}
	var checks []roomCheck
	if kind == apiv1.AskTypeGrant {
		session := client.MatchingLabels{
			RequesterLabel: who,
			StateLabel:     string(apiv1.AskStateOpen),
			TypeLabel:      string(apiv1.AskTypeGrant),
		}
		namespace := client.MatchingLabels{
			StateLabel: string(apiv1.AskStateOpen),
			TypeLabel:  string(apiv1.AskTypeGrant),
		}
		checks = append(checks,
			roomCheck{LimitOpenGrant, session, lim.OpenGrantsPerRequester, func() (int64, bool, error) {
				return s.recountMatching(ctx, session, now)
			}},
			roomCheck{LimitOpenGrantNamespace, namespace, lim.OpenGrantsPerNamespace, func() (int64, bool, error) {
				return s.recountMatching(ctx, namespace, now)
			}},
		)
	} else {
		sel, err := nonGrantOpenSelector(who)
		if err != nil {
			return fmt.Errorf("%w: ask count failed", ErrUnavailable)
		}
		checks = append(checks, roomCheck{LimitOpen, client.MatchingLabelsSelector{Selector: sel}, lim.OpenPerRequester, func() (int64, bool, error) {
			return s.recountMatching(ctx, client.MatchingLabelsSelector{Selector: sel}, now)
		}})
	}
	checks = append(checks,
		roomCheck{LimitRequester, client.MatchingLabels{RequesterLabel: who}, lim.TotalPerRequester, nil},
		roomCheck{LimitNamespace, nil, lim.PerNamespace, nil},
	)
	for _, check := range checks {
		n, err := s.countAtMost(ctx, check.sel, check.max)
		if err != nil {
			s.log().Error(nil, "ask count failed", "scope", check.scope, "reason", string(apierrors.ReasonForError(err)))
			return fmt.Errorf("%w: ask count failed", ErrUnavailable)
		}
		if check.recount != nil && n >= check.max {
			recounted, unconfirmed, rerr := check.recount()
			if rerr != nil {
				s.log().Error(nil, "ask count failed", "scope", check.scope, "reason", string(apierrors.ReasonForError(rerr)))
				return fmt.Errorf("%w: ask count failed", ErrUnavailable)
			}
			if unconfirmed && recounted < check.max {
				s.log().Error(nil, "ask count unconfirmed", "scope", check.scope)
				return fmt.Errorf("%w: ask count unconfirmed", ErrUnavailable)
			}
			n = recounted
		}
		if atEighty(n, check.max) {
			NearLimit.WithLabelValues(check.scope).Inc()
			s.log().Info("ask count is at or above 80 percent of its bound", "scope", check.scope, "count", n, "limit", check.max)
		}
		if n >= check.max {
			return &LimitError{Scope: check.scope}
		}
	}
	return nil
}

// recountMatching reads open-labelled asks selected by sel, at most
// openRecountLimit, and counts those whose stored state is open or absent
// and whose effective state is still open. Any other label in that set is
// repaired. unconfirmed is true when a record could not be read or the scan
// stopped early. Grant asks are selected with the type label; info and
// approval asks are selected by excluding that type, so a missing type label
// still counts toward the 16.
func (s KubeStore) recountMatching(ctx context.Context, sel client.ListOption, now time.Time) (int64, bool, error) {
	var n int64
	seen := 0
	cursor := ""
	unconfirmed := false
	for {
		if seen >= openRecountLimit {
			return n, true, nil
		}
		room := openRecountLimit - seen
		limit := int64(room)
		if limit > 500 {
			limit = 500
		}
		list := &coord.AskList{}
		opts := []client.ListOption{
			client.InNamespace(s.Namespace),
			sel,
			client.Limit(limit),
		}
		if cursor != "" {
			opts = append(opts, client.Continue(cursor))
		}
		if err := s.Live.List(ctx, list, opts...); err != nil {
			return 0, false, err
		}
		for i := range list.Items {
			if seen >= openRecountLimit {
				return n, true, nil
			}
			seen++
			item := &list.Items[i]
			if item.DeletionTimestamp != nil {
				continue
			}
			open, confirmed := countsAsOpenLimit(item, now)
			if !confirmed {
				unconfirmed = true
				continue
			}
			if open {
				n++
				continue
			}
			if label, ok := desiredStateLabel(item, now); ok && label != "" && label != string(apiv1.AskStateOpen) {
				s.syncLabel(ctx, item.Name, label, nil)
			}
		}
		if list.Continue == "" {
			return n, unconfirmed, nil
		}
		cursor = list.Continue
	}
}

func countsAsOpenLimit(obj *coord.Ask, now time.Time) (bool, bool) {
	stored := obj.Status.State
	if stored != "" && stored != string(apiv1.AskStateOpen) {
		return false, true
	}
	wire, err := toWire(obj)
	if err != nil {
		return false, false
	}
	return wire.EffectiveState(now) == apiv1.AskStateOpen, true
}

func desiredStateLabel(obj *coord.Ask, now time.Time) (string, bool) {
	switch obj.Status.State {
	case string(apiv1.AskStateAnswered), string(apiv1.AskStateWithdrawn), string(apiv1.AskStateExpired):
		return obj.Status.State, true
	case "", string(apiv1.AskStateOpen):
		wire, err := toWire(obj)
		if err != nil {
			return "", false
		}
		return string(wire.EffectiveState(now)), true
	default:
		return "", false
	}
}

// countAtMost is the CheckRoom read: uncached metadata, label selected, and it
// stops once the bound is reached so a full namespace is not pulled past the cap.
// A nil selector counts every ask in the namespace.
func (s KubeStore) countAtMost(ctx context.Context, sel client.ListOption, bound int64) (int64, error) {
	if s.Live == nil || bound < 1 {
		return 0, ErrUnavailable
	}
	var n int64
	cursor := ""
	for n < bound {
		page := &metav1.PartialObjectMetadataList{}
		page.SetGroupVersionKind(coord.GroupVersion.WithKind("AskList"))
		opts := []client.ListOption{client.InNamespace(s.Namespace), client.Limit(min(bound-n, 500)), client.Continue(cursor)}
		if sel != nil {
			opts = append(opts, sel)
		}
		if err := s.Live.List(ctx, page, opts...); err != nil {
			return 0, err
		}
		n += int64(len(page.Items))
		if page.Continue == "" {
			break
		}
		cursor = page.Continue
	}
	return n, nil
}

func toWire(obj *coord.Ask) (apiv1.Ask, error) {
	spec := obj.Spec
	state := apiv1.AskState(obj.Status.State)
	if state == "" {
		state = apiv1.AskStateOpen
	}
	out := apiv1.Ask{
		ID: spec.ID, Type: apiv1.AskType(spec.Type), Question: spec.Question,
		Recommended: spec.Recommended, AllowFreeText: spec.AllowFreeText,
		Context: apiv1.AskContext{
			SessionName: spec.Context.SessionName, SessionUID: spec.Context.SessionUID,
			WorkPackage: spec.Context.WorkPackage, Links: slices.Clone(spec.Context.Links),
		},
		CreatedAt: spec.CreatedAt.UTC(), ExpiresAt: spec.ExpiresAt.UTC(), State: state,
	}
	if spec.Grant != nil {
		out.Grant = &apiv1.AskGrant{
			UID: spec.Grant.UID, ScopeDigest: spec.Grant.ScopeDigest, Type: spec.Grant.Type,
			Target: spec.Grant.Target, TTL: spec.Grant.TTL, Detail: spec.Grant.Detail,
		}
	}
	if len(spec.Options) > 0 {
		out.Options = make([]apiv1.AskOption, len(spec.Options))
		for i, opt := range spec.Options {
			out.Options[i] = apiv1.AskOption{ID: opt.ID, Label: opt.Label, Description: opt.Description}
		}
	}
	if spec.Scope != nil {
		out.Scope = &apiv1.AskScope{Action: spec.Scope.Action, Target: spec.Scope.Target, ExpiresAt: spec.Scope.ExpiresAt.UTC()}
	}
	if obj.Status.Answer != nil {
		src := obj.Status.Answer
		ans := apiv1.AskAnswer{
			OptionID: src.OptionID, Text: src.Text, AnsweredAt: src.AnsweredAt.UTC(),
			AnsweredBy: apiv1.AskActor{
				Issuer: src.AnsweredBy.Issuer, Subject: src.AnsweredBy.Subject,
				DisplayName: src.AnsweredBy.DisplayName, Username: src.AnsweredBy.Username,
			},
		}
		if src.Approved != nil {
			v := *src.Approved
			ans.Approved = &v
		}
		out.Answer = &ans
	}
	if c := obj.Status.Closure; c != nil {
		out.Closure = &apiv1.AskClosure{Reason: c.Reason, At: c.At.UTC()}
	}
	if err := apiv1.ValidateAsk(out); err != nil {
		return apiv1.Ask{}, fmt.Errorf("%w: stored ask failed validation: %s", ErrUnavailable, err.Error())
	}
	return out, nil
}
