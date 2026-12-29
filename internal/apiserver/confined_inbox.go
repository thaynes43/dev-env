package apiserver

import (
	"context"

	"k8s.io/apimachinery/pkg/types"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func (s *Server) confinedInboxPeer(ctx context.Context, sess *v1alpha1.AgentSession, id coord.SessionIdentity, allowParent bool) bool {
	if id.Namespace != sess.Namespace || id.Name == "" || id.UID == "" {
		return false
	}
	var peer v1alpha1.AgentSession
	if s.Live.Get(ctx, types.NamespacedName{Namespace: id.Namespace, Name: id.Name}, &peer) != nil || sessionIdentity(&peer) != id {
		return false
	}
	return confinedChild(sess, &peer) || (allowParent && confinedChild(&peer, sess))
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
