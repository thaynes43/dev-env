package apiserver

import (
	"context"

	"k8s.io/apimachinery/pkg/types"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
)

type confinedPeerRead struct {
	session *v1alpha1.AgentSession
	err     error
}

type confinedPeerReads map[types.NamespacedName]confinedPeerRead
type confinedPeerReadsKey struct{}

func withConfinedPeerReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, confinedPeerReadsKey{}, make(confinedPeerReads))
}

func (s *Server) confinedInboxPeer(ctx context.Context, sess *v1alpha1.AgentSession, id coord.SessionIdentity, allowParent bool) bool {
	if id.Namespace != sess.Namespace || id.Name == "" || id.UID == "" {
		return false
	}
	peer, err := s.readInboxPeer(ctx, id)
	if err != nil || sessionIdentity(peer) != id {
		return false
	}
	return confinedChild(sess, peer) || (allowParent && confinedChild(peer, sess))
}

func (s *Server) readInboxPeer(ctx context.Context, id coord.SessionIdentity) (*v1alpha1.AgentSession, error) {
	key := types.NamespacedName{Namespace: id.Namespace, Name: id.Name}
	memo, _ := ctx.Value(confinedPeerReadsKey{}).(confinedPeerReads)
	if read, ok := memo[key]; ok {
		return read.session, read.err
	}
	var live v1alpha1.AgentSession
	err := s.Live.Get(ctx, key, &live)
	if memo != nil {
		memo[key] = confinedPeerRead{session: &live, err: err}
	}
	return &live, err
}

func (s *Server) confinedInboxMessage(ctx context.Context, c *caller, m *coord.InboxMessage, sent bool) bool {
	if c.kind != kindConfined {
		return true
	}
	if sent {
		return s.confinedInboxPeer(ctx, c.session, m.Spec.Recipient, false)
	}
	// A child can receive its parent's inbox messages. Its own messages
	// to its parent must use parent notes.
	return s.confinedInboxPeer(ctx, c.session, m.Spec.Sender, true)
}

func (s *Server) confinedParentNote(ctx context.Context, c *caller, m *coord.InboxMessage) bool {
	if c.kind != kindConfined {
		return true
	}
	sender, recipient := m.Spec.Sender, m.Spec.Recipient
	if m.Spec.CallerSender != nil || m.Spec.CallerRecipient != nil {
		// The front-door read, send and answer paths check the policy UID.
		// Already delivered notes stay readable if the policy is removed.
		account := m.Spec.CallerSender
		if account == nil {
			account = m.Spec.CallerRecipient
		}
		return isConfinedCoordinator(c.session) && account.ServiceAccount == duetAccount
	}
	if sender == sessionIdentity(c.session) {
		return s.confinedInboxPeer(ctx, c.session, recipient, true)
	}
	return s.confinedInboxPeer(ctx, c.session, sender, true)
}
