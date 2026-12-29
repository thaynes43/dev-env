package v1alpha1_test

import (
	"context"
	"testing"
	"time"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/internal/inbox"
)

func TestInboxDuetParentParties(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	duet := &coord.InboxCaller{ServiceAccount: coord.DuetServiceAccount, PolicyUID: "duet-policy-uid"}
	message := parentMessage("duet-schema-plain", "please send a result")
	message.Spec.Sender = coord.SessionIdentity{}
	message.Spec.CallerSender = duet
	message.Spec.Actor = policyActor(message.Spec.Actor)
	message.Spec.Actor.ServiceAccount = duet.ServiceAccount
	message.Name = inbox.MessageNameFor(message.Spec)
	mustCreate(t, ctx, message)

	reply := parentMessage("duet-schema-reply", "result")
	reply.Spec.Recipient = coord.SessionIdentity{}
	reply.Spec.CallerRecipient = duet
	reply.Spec.Kind = inbox.KindReply
	ref := inbox.Ref(message)
	reply.Spec.InReplyTo = &ref
	mustCreate(t, ctx, reply)

	reply = parentMessage("unrecognized-parent-schema", "result")
	reply.Spec.Recipient = coord.SessionIdentity{}
	reply.Spec.CallerRecipient = &coord.InboxCaller{ServiceAccount: "dev-env-system/other", PolicyUID: "other-uid"}
	reply.Spec.Kind = inbox.KindReply
	reply.Spec.InReplyTo = &ref
	mustRefuse(t, ctx, reply, "callerRecipient.serviceAccount")
}
