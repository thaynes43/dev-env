package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/inbox"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
)

func inboxHidden() error { return notFound("inbox record not found") }
func inboxUnknown() error {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "inbox outcome Unknown; retry the same intent and key")
}

const inboxQuestionsOff = "inbox questions and replies are not enabled"

// inboxQueryGated reads the optional thread view and sent box. Both belong to
// questions and replies, so --enable-inbox-questions gates them as it gates
// publishing: with it off they are refused, not ignored.
func (s *Server) inboxQueryGated(q url.Values) (thread, sent bool, err error) {
	if thread, sent, err = inboxQuery(q); err != nil {
		return false, false, err
	}
	if (thread || sent) && !s.InboxQuestions {
		return false, false, badRequest("%s; nothing was listed", inboxQuestionsOff)
	}
	return thread, sent, nil
}
func (s *Server) inboxAvailable() error {
	if s.Inbox == nil || s.Live == nil || s.Projects == nil || len(s.InboxProjects) == 0 {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "durable inbox is not enabled")
	}
	return nil
}
func sessionIdentity(s *v1alpha1.AgentSession) coord.SessionIdentity {
	return coord.SessionIdentity{Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
}
func inboxActor(c *caller) coord.ClaimActor {
	kind := c.kind
	if c.isSession() {
		kind = kindSession // The stored actor is the same pod-bound session identity.
	}
	return coord.ClaimActor{Kind: string(kind), ServiceAccount: c.identity.serviceAccountRef(), PodName: c.identity.PodName, PodUID: c.identity.PodUID}
}

// Unlike claimCaller, the recipient proof permits a deleting original Session.
// Its currently controlled executor Pod must still exist and not be deleting.
func (s *Server) inboxRecipientCaller(ctx context.Context, c *caller) (*v1alpha1.AgentSession, error) {
	if !c.isSession() || c.session == nil || c.pod == nil || s.Live == nil {
		return nil, inboxHidden()
	}
	var pod corev1.Pod
	var sess v1alpha1.AgentSession
	if s.Live.Get(ctx, types.NamespacedName{Namespace: s.Policy.SessionNamespace, Name: c.identity.PodName}, &pod) != nil ||
		string(pod.UID) != c.identity.PodUID || !pod.DeletionTimestamp.IsZero() || !s.sessionPodAccount(pod.Spec.ServiceAccountName, c) ||
		s.Live.Get(ctx, types.NamespacedName{Namespace: s.Policy.SessionNamespace, Name: c.session.Name}, &sess) != nil ||
		sess.UID == "" || sess.UID != c.session.UID || !metav1.IsControlledBy(&pod, &sess) {
		return nil, inboxHidden()
	}
	owner := metav1.GetControllerOf(&pod)
	if owner == nil || owner.APIVersion != v1alpha1.GroupVersion.String() || owner.Kind != "AgentSession" || owner.Name != sess.Name {
		return nil, inboxHidden()
	}
	return &sess, nil
}

func (s *Server) inboxSenderCaller(ctx context.Context, c *caller) (*v1alpha1.AgentSession, error) {
	sess, err := s.inboxRecipientCaller(ctx, c)
	if err != nil {
		return nil, err
	}
	if !sess.DeletionTimestamp.IsZero() {
		return nil, inboxHidden()
	}
	return sess, nil
}

func (s *Server) inboxReadFence(ctx context.Context, c *caller, project string, original *coord.SessionIdentity) error {
	fresh, err := s.inboxReadScope(ctx, c, project)
	if err != nil || ((original == nil) != (fresh == nil)) || (original != nil && *original != *fresh) {
		return inboxHidden()
	}
	return nil
}

func (s *Server) inboxReadScope(ctx context.Context, c *caller, project string) (*coord.SessionIdentity, error) {
	if !projectcatalog.ValidName(project) || !slices.Contains(s.InboxProjects, project) {
		return nil, inboxHidden()
	}
	if c.kind == kindCoordinator {
		if !slices.Contains(s.InboxCoordinatorReadProjects, project) {
			return nil, inboxHidden()
		}
		if _, err := s.claimCaller(ctx, c); err != nil {
			return nil, inboxHidden()
		}
		return nil, nil
	}
	sess, err := s.inboxRecipientCaller(ctx, c)
	if err != nil {
		return nil, err
	}
	// Existing inbox scope comes from the stored original recipient/project,
	// not a replacement catalog or a later change to its Session annotation.
	id := sessionIdentity(sess)
	return &id, nil
}

func boundedInboxJSON(r *http.Request, limit int64, out any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(data)) > limit || !utf8.Valid(data) {
		return badRequest("expected bounded UTF-8 inbox JSON")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil || !errors.Is(d.Decode(new(any)), io.EOF) {
		return badRequest("expected one inbox JSON object with intent fields only")
	}
	return nil
}

func inboxProvenance(snapshot projectcatalog.Snapshot) coord.ClaimProvenance {
	return coord.ClaimProvenance{CatalogRevision: snapshot.CatalogRevision(), RulesRevision: snapshot.RulesRevision(), GitHub: strings.ToLower(snapshot.Selected().GitHub), DefaultBranch: snapshot.Selected().DefaultBranch, InitialPinState: "Unknown"}
}

func (s *Server) newInboxRecipient(ctx context.Context, id coord.SessionIdentity, project string) (*v1alpha1.AgentSession, error) {
	if id.Namespace != s.Policy.SessionNamespace || !inbox.ValidSession(id) {
		return nil, inboxHidden()
	}
	var sess v1alpha1.AgentSession
	if s.Live.Get(ctx, types.NamespacedName{Namespace: id.Namespace, Name: id.Name}, &sess) != nil || sessionIdentity(&sess) != id {
		return nil, inboxHidden()
	}
	snapshot, err := claimSnapshot(&sess)
	if err != nil || snapshot.Project() != project {
		return nil, inboxHidden()
	}
	return &sess, nil
}

func (s *Server) publishInbox(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if err := s.inboxAvailable(); err != nil {
		return 0, nil, err
	}
	var req apiv1.PublishInboxRequest
	if err := boundedInboxJSON(r, inbox.MaxRequestBytes, &req); err != nil {
		return 0, nil, err
	}
	if !projectcatalog.ValidName(req.Project) || !inbox.ValidKey(req.Key) || !inbox.ValidText(req.Text) {
		return 0, nil, badRequest("inbox intent requires explicit project, bounded key and 1 to 16384 UTF-8 bytes")
	}
	if !validInboxAddressing(req) {
		return 0, nil, badRequest("a plain message names its recipient exactly, a question names a recipient Session or its parent, and a reply names its question only")
	}
	if req.Kind != "" && !s.InboxQuestions {
		return 0, nil, badRequest("%s; nothing was sent", inboxQuestionsOff)
	}
	if !c.isSession() || !slices.Contains(s.InboxProjects, req.Project) || (c.kind == kindConfined && req.ToParent) {
		return 0, nil, inboxHidden()
	}
	sender, err := s.inboxSenderCaller(ctx, c)
	if err != nil {
		return 0, nil, inboxHidden()
	}
	snapshot, err := claimSnapshot(sender)
	if err != nil || snapshot.Project() != req.Project {
		return 0, nil, inboxHidden()
	}
	spec := coord.InboxMessageSpec{Project: req.Project, Key: req.Key, Sender: sessionIdentity(sender), Recipient: coord.SessionIdentity{Namespace: req.Recipient.Namespace, Name: req.Recipient.Name, UID: req.Recipient.UID}, Actor: inboxActor(c), Provenance: inboxProvenance(snapshot), Repository: snapshot.Selected().Name, Provider: string(sender.Spec.Agent), RequestedModel: sender.Spec.Model, Text: req.Text, Kind: req.Kind}
	if req.Kind != "" {
		// The recipient and the question are derived below, or bound from a stored retry.
		spec.Recipient = coord.SessionIdentity{}
	}
	if req.Kind == "" && !inbox.ValidMessage(spec) {
		return 0, nil, badRequest("inbox intent or saved sender attribution is invalid")
	}
	// An accepted retry must survive recipient deletion and catalog updates.
	existing, err := s.Inbox.Get(ctx, inbox.MessageName(spec.Sender, spec.Key))
	if err == nil {
		if inbox.IsParentNote(existing) {
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "the key already identifies a parent note; nothing was replaced")
		}
		fresh, fenceErr := s.inboxSenderCaller(ctx, c)
		if fenceErr != nil || !sameSessionBinding(fresh, sender) {
			return 0, nil, inboxHidden()
		}
		if err := s.bindInboxRetry(ctx, &spec, existing.Spec, req, newCoordSender(sender)); err != nil {
			return 0, nil, err
		}
		if c.kind == kindConfined && !s.confinedInboxPeer(ctx, sender, spec.Recipient, false) {
			return 0, nil, inboxHidden()
		}
		return inboxPublishResult(existing, false, spec)
	}
	if !errors.Is(err, inbox.ErrNotFound) {
		return 0, nil, inboxUnknown()
	}
	switch req.Kind {
	case inbox.KindQuestion:
		if spec.Recipient, err = s.resolveInboxQuestionRecipient(ctx, req, newCoordSender(sender)); err != nil {
			return 0, nil, err
		}
	case inbox.KindReply:
		q, err := s.inboxQuestionFor(ctx, req, spec.Sender, c)
		if err != nil {
			return 0, nil, err
		}
		ref := inbox.Ref(q)
		spec.Recipient, spec.InReplyTo = q.Spec.Sender, &ref
	}
	if !inbox.ValidMessage(spec) {
		return 0, nil, badRequest("inbox intent or saved sender attribution is invalid")
	}
	recipient, err := s.newInboxRecipient(ctx, spec.Recipient, spec.Project)
	if err != nil {
		return 0, nil, err
	}
	_, selected, err := s.Projects.snapshot(ctx, s.Live, spec.Project, spec.Repository)
	if err != nil || !strings.EqualFold(selected.GitHub, snapshot.Selected().GitHub) {
		return 0, nil, inboxHidden()
	}
	// Fence both original identities after catalog I/O, before the only mutation.
	fresh, err := s.inboxSenderCaller(ctx, c)
	if err != nil || !sameSessionBinding(fresh, sender) {
		return 0, nil, inboxHidden()
	}
	freshRecipient, err := s.newInboxRecipient(ctx, spec.Recipient, spec.Project)
	if err != nil || !sameSessionBinding(freshRecipient, recipient) ||
		(c.kind == kindConfined && !confinedChild(fresh, freshRecipient)) {
		return 0, nil, inboxHidden()
	}
	m, created, err := s.Inbox.Create(ctx, spec)
	if errors.Is(err, inbox.ErrLimit) {
		return 0, nil, newError(http.StatusTooManyRequests, apiv1.CodeLimitExceeded, "inbox message limit reached for this sender Session or project; nothing was sent")
	}
	if errors.Is(err, inbox.ErrSchemaNotUpgraded) {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "inbox schema not upgraded; nothing was sent")
	}
	if err != nil {
		return 0, nil, inboxUnknown()
	}
	if inbox.IsParentNote(m) {
		return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "the key already identifies a parent note; nothing was replaced")
	}
	return inboxPublishResult(m, created, spec)
}

// A question or reply receipt carries its kind and correlation; a plain
// receipt keeps the older shape.
func inboxPublishResult(m *coord.InboxMessage, created bool, spec coord.InboxMessageSpec) (int, any, error) {
	status, outcome := http.StatusOK, "Confirmed"
	if !inbox.SameIntent(m.Spec, spec) {
		status, outcome = http.StatusConflict, "Conflict"
	} else if created {
		status, outcome = http.StatusCreated, "Created"
	}
	view := inboxMetadata(m)
	if spec.Kind != "" {
		view = withInboxCorrelation(view, m)
	}
	return status, apiv1.InboxResult{Outcome: outcome, Message: view}, nil
}

// authorizedInbox permits archive fallback for reads and read-only ack retries,
// only after the live-store message lookup returns NotFound. Creating an ack
// requires a live message; an archived retry only confirms verified stored data.
func (s *Server) authorizedInbox(ctx context.Context, r *http.Request, c *caller, archiveFallback bool) (*coord.InboxMessage, *time.Time, error) {
	if err := s.inboxAvailable(); err != nil {
		return nil, nil, err
	}
	project := r.URL.Query().Get("project")
	recipient, err := s.inboxReadScope(ctx, c, project)
	if err != nil {
		return nil, nil, err
	}
	if !inbox.ValidMessageName(r.PathValue("message")) {
		return nil, nil, inboxHidden()
	}
	m, err := s.Inbox.Get(ctx, r.PathValue("message"))
	if errors.Is(err, inbox.ErrNotFound) {
		if c.kind == kindConfined || !archiveFallback || !s.CoordinationArchiveReads {
			return nil, nil, inboxHidden()
		}
		var archivedAt time.Time
		m, archivedAt, err = s.archivedInboxMessage(ctx, r.PathValue("message"))
		if err != nil {
			return nil, nil, err
		}
		if inbox.IsParentNote(m) || m.Spec.Project != project || (recipient != nil && m.Spec.Recipient != *recipient) {
			return nil, nil, inboxHidden()
		}
		if err := s.inboxReadFence(ctx, c, project, recipient); err != nil {
			return nil, nil, err
		}
		return m, &archivedAt, nil
	}
	if err != nil {
		return nil, nil, inboxUnknown()
	}
	if inbox.IsParentNote(m) || m.Spec.Project != project || (recipient != nil && m.Spec.Recipient != *recipient) ||
		!s.confinedInboxMessage(ctx, c, m, false) {
		return nil, nil, inboxHidden()
	}
	if err := s.inboxReadFence(ctx, c, project, recipient); err != nil {
		return nil, nil, err
	}
	return m, nil, nil
}
func (s *Server) readInbox(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	thread, sent, err := s.inboxQueryGated(r.URL.Query())
	if err != nil {
		return 0, nil, err
	}
	if sent {
		return 0, nil, badRequest("box=sent is a list view only")
	}
	if c.kind == kindConfined {
		ctx = withConfinedPeerReads(ctx)
	}
	m, archivedAt, err := s.authorizedInbox(ctx, r, c, true)
	if err != nil {
		return 0, nil, err
	}
	view := inboxMetadata(m)
	if archivedAt != nil {
		view.Archived, view.ArchivedAt = true, archivedAt
	}
	if thread {
		view = withInboxCorrelation(view, m)
		view.Thread = s.inboxThread(ctx, m, archivedAt != nil, s.Inbox.Replies, map[coord.SessionIdentity]inboxEnded{})
		// Fence the caller again after the thread's reads, as every route does.
		var original *coord.SessionIdentity
		if c.isSession() {
			original = &m.Spec.Recipient
		}
		if err := s.inboxReadFence(ctx, c, m.Spec.Project, original); err != nil {
			return 0, nil, err
		}
	}
	return http.StatusOK, apiv1.InboxMessage{InboxMetadata: view, Text: m.Spec.Text}, nil
}
func (s *Server) listInbox(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if err := s.inboxAvailable(); err != nil {
		return 0, nil, err
	}
	thread, sent, err := s.inboxQueryGated(r.URL.Query())
	if err != nil {
		return 0, nil, err
	}
	project := r.URL.Query().Get("project")
	recipient, err := s.inboxReadScope(ctx, c, project)
	if err != nil {
		return 0, nil, err
	}
	if sent && recipient == nil {
		return 0, nil, badRequest("box=sent lists a Session's own sent messages; a coordinator host sends none")
	}
	archivedValues := r.URL.Query()["archived"]
	if len(archivedValues) > 1 {
		return 0, nil, badRequest("archived must be only")
	}
	archived := r.URL.Query().Get("archived")
	if archived != "" && archived != "only" {
		return 0, nil, badRequest("archived must be only")
	}
	limit := int64(100)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || limit < 1 || limit > 100 {
			return 0, nil, badRequest("limit must be between 1 and 100")
		}
	}
	if archived == "only" {
		parsed, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil {
			return 0, nil, badRequest("invalid archived inbox query")
		}
		for key, values := range parsed {
			if len(values) != 1 || (key != "project" && key != "limit" && key != "continue" && key != "archived") {
				return 0, nil, badRequest("invalid archived inbox query")
			}
		}
		if c.kind == kindConfined || !s.CoordinationArchiveReads {
			return 0, nil, inboxHidden()
		}
		return s.listArchivedInbox(ctx, c, project, recipient, limit, r.URL.Query().Get("continue"))
	}
	page := func(ctx context.Context, limit int64, cursor string) ([]coord.InboxMessage, string, error) {
		if sent {
			return s.Inbox.ListSent(ctx, project, *recipient, limit, cursor)
		}
		return s.Inbox.List(ctx, project, recipient, limit, cursor)
	}
	cursor := r.URL.Query().Get("continue")
	var items []coord.InboxMessage
	var next string
	if c.kind == kindConfined {
		ctx = withConfinedPeerReads(ctx)
		scope := "inbox\x00" + string(c.session.UID) + "\x00" + project + "\x00" + strconv.FormatBool(sent)
		items, next, err = s.confinedInboxPage(ctx, scope, cursor, limit, page, func(m *coord.InboxMessage) bool {
			return s.confinedInboxMessage(ctx, c, m, sent)
		})
		if err != nil {
			return 0, nil, err
		}
	} else {
		items, next, err = page(ctx, limit, cursor)
		if err != nil {
			return 0, nil, inboxUnknown()
		}
	}
	views := make([]apiv1.InboxMetadata, 0, len(items))
	memo := map[coord.SessionIdentity]inboxEnded{}
	replies := s.pageReplies(project, recipient, sent)
	for i := range items {
		view := inboxMetadata(&items[i])
		if thread {
			view = withInboxCorrelation(view, &items[i])
			view.Thread = s.inboxThread(ctx, &items[i], false, replies, memo)
		}
		views = append(views, view)
	}
	if err := s.inboxReadFence(ctx, c, project, recipient); err != nil {
		return 0, nil, err
	}
	list := apiv1.InboxList{Items: views, Continue: next}
	if thread {
		list.View = apiv1.InboxViewThread
	}
	if sent {
		list.Box = apiv1.InboxBoxSent
	}
	return http.StatusOK, list, nil
}
func (s *Server) ackInbox(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if !c.isSession() {
		return 0, nil, inboxHidden()
	}
	var empty map[string]json.RawMessage
	if err := boundedInboxJSON(r, 128, &empty); err != nil {
		return 0, nil, err
	}
	if empty == nil || len(empty) != 0 {
		return 0, nil, badRequest("expected one empty inbox acknowledgement object")
	}
	if c.kind == kindConfined {
		ctx = withConfinedPeerReads(ctx)
	}
	m, archivedAt, err := s.authorizedInbox(ctx, r, c, true)
	if err != nil {
		return 0, nil, err
	}
	fresh, err := s.inboxReadScope(ctx, c, m.Spec.Project)
	if err != nil || fresh == nil || *fresh != m.Spec.Recipient {
		return 0, nil, inboxHidden()
	}
	if archivedAt != nil {
		return s.archivedInboxAckRetry(ctx, c, m)
	}
	a, created, err := s.Inbox.Ack(ctx, m, inboxActor(c))
	if err != nil {
		return 0, nil, inboxUnknown()
	}
	status, outcome := http.StatusOK, "Confirmed"
	if created {
		status, outcome = http.StatusCreated, "Created"
	}
	return status, apiv1.InboxAckResult{Outcome: outcome, Ack: inboxAckView(a)}, nil
}
func (s *Server) readInboxAck(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	m, _, err := s.authorizedInbox(ctx, r, c, true)
	if err != nil {
		return 0, nil, err
	}
	a, err := s.Inbox.ReadAck(ctx, m)
	var archivedAt *time.Time
	if errors.Is(err, inbox.ErrNotFound) {
		if c.kind == kindConfined || !s.CoordinationArchiveReads {
			return 0, nil, inboxHidden()
		}
		var at time.Time
		a, at, err = s.archivedInboxReadAck(ctx, m)
		if err != nil {
			return 0, nil, err
		}
		archivedAt = &at
	}
	if err != nil {
		return 0, nil, inboxUnknown()
	}
	var recipient *coord.SessionIdentity
	if c.isSession() {
		recipient = &m.Spec.Recipient
	}
	if err := s.inboxReadFence(ctx, c, m.Spec.Project, recipient); err != nil {
		return 0, nil, err
	}
	view := inboxAckView(a)
	if archivedAt != nil {
		view.Archived, view.ArchivedAt = true, archivedAt
	}
	return http.StatusOK, view, nil
}
func inboxOwner(s coord.SessionIdentity) apiv1.TaskClaimOwner {
	return apiv1.TaskClaimOwner{Namespace: s.Namespace, Name: s.Name, UID: s.UID}
}
func inboxActorView(a coord.ClaimActor) apiv1.TaskClaimActor {
	return apiv1.TaskClaimActor{Kind: a.Kind, ServiceAccount: a.ServiceAccount, PodName: a.PodName, PodUID: a.PodUID}
}
func inboxCallerView(c *coord.InboxCaller) *apiv1.InboxCaller {
	if c == nil {
		return nil
	}
	return &apiv1.InboxCaller{ServiceAccount: c.ServiceAccount, PolicyUID: c.PolicyUID}
}

func inboxMetadata(m *coord.InboxMessage) apiv1.InboxMetadata {
	p := m.Spec.Provenance
	provenance := apiv1.TaskClaimProvenance{CatalogRevision: p.CatalogRevision, RulesRevision: p.RulesRevision, GitHub: p.GitHub, DefaultBranch: p.DefaultBranch, InitialPinState: p.InitialPinState, ReportedHead: p.ReportedHead}
	if p.ReportedAt != nil {
		at := p.ReportedAt.Time
		provenance.ReportedAt = &at
	}
	return apiv1.InboxMetadata{Name: m.Name, UID: string(m.UID), Project: m.Spec.Project, Key: m.Spec.Key, Sender: inboxOwner(m.Spec.Sender), Recipient: inboxOwner(m.Spec.Recipient), CallerSender: inboxCallerView(m.Spec.CallerSender), CallerRecipient: inboxCallerView(m.Spec.CallerRecipient), Actor: inboxActorView(m.Spec.Actor), Provenance: provenance, Repository: m.Spec.Repository, Provider: m.Spec.Provider, RequestedModel: m.Spec.RequestedModel, CreatedAt: m.CreationTimestamp.Time}
}
func inboxAckView(a *coord.InboxReadAck) apiv1.InboxReadAck {
	return apiv1.InboxReadAck{Name: a.Name, UID: string(a.UID), Project: a.Spec.Project, MessageName: a.Spec.MessageName, MessageUID: a.Spec.MessageUID, Recipient: inboxOwner(a.Spec.Recipient), Actor: inboxActorView(a.Spec.Actor), CreatedAt: a.CreationTimestamp.Time}
}
