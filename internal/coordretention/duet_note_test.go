package coordretention

import (
	"testing"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/internal/inbox"
)

func TestDuetParentNoteRetentionUsesStoredParties(t *testing.T) {
	note := toCaller("duet-retention-note", inbox.KindQuestion)
	note.CallerRecipient.ServiceAccount = coord.DuetServiceAccount
	outgoing := fromCaller("duet-retention-send", "")
	outgoing.CallerSender.ServiceAccount = coord.DuetServiceAccount
	outgoing.Actor.ServiceAccount = coord.DuetServiceAccount
	plain := noteMessage(t, outgoing, idUID(800), true)
	reply := toCaller("duet-retention-child-reply", inbox.KindReply)
	reply.CallerRecipient.ServiceAccount = coord.DuetServiceAccount
	reply.Sender = plain.Spec.Recipient
	ref := inbox.Ref(plain)
	reply.InReplyTo = &ref
	for i, m := range []*coord.InboxMessage{
		noteMessage(t, note, idUID(801), true),
		plain,
		noteMessage(t, reply, idUID(802), true),
	} {
		child, party := m.Spec.Sender, 1
		if m.Spec.CallerSender != nil {
			child, party = m.Spec.Recipient, 0
		}
		requireDecision(t, decideNotes(t, []*coord.InboxMessage{m}, liveSession(child))[m.Name], Kept)
		gone := decideNotes(t, []*coord.InboxMessage{m})[m.Name]
		requireDecision(t, gone, Released)
		if len(gone.Observations) != 2 || gone.Observations[party].Name != "dev-env-claude-duet" || gone.Observations[party].UID != parentPolicyUID {
			t.Fatalf("record %d lost the Duet account or UID: %+v", i, gone.Observations)
		}
		validateEvent(t, "inboxmessages", "absent", gone.Observations)
	}
}
