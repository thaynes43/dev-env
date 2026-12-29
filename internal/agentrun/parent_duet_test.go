package agentrun

import (
	"net/http"
	"strings"
	"testing"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// Kept for the existing Meatball metadata fixture.
const parentCallerAccount = coord.MeatballServiceAccount

func TestParentClientAcceptsDuetMessageAndCorrelatedAnswer(t *testing.T) {
	h := newHarness(t)
	duet := &apiv1.InboxCaller{ServiceAccount: coord.DuetServiceAccount, PolicyUID: "duet-policy-uid"}
	message := parentTestMetadata()
	message.Kind = apiv1.InboxKindPlain
	message.Recipient = message.Sender
	message.Sender = apiv1.TaskClaimOwner{}
	message.CallerSender = duet
	reply := parentTestMetadata()
	reply.Name = "message." + strings.Repeat("c", 32) + "." + strings.Repeat("d", 32)
	reply.UID = "reply-uid"
	reply.Kind = apiv1.InboxKindReply
	reply.Recipient = apiv1.TaskClaimOwner{}
	reply.CallerRecipient = duet
	reply.InReplyTo = &apiv1.InboxMessageRef{Name: message.Name, UID: message.UID}
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == apiv1.ParentNotesPath:
			writeTestJSON(w, http.StatusOK, apiv1.InboxList{Items: []apiv1.InboxMetadata{message}, Box: "inbox"})
		case r.Method == http.MethodPost && r.URL.Path == apiv1.ParentNotesPath+"/"+message.Name+"/answer":
			writeTestJSON(w, http.StatusCreated, apiv1.InboxResult{Outcome: "Created", Message: reply})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	h.mustRun(ExitOK, "parent", "list")
	if !strings.Contains(h.stdout.String(), message.Name) {
		t.Fatal("list omitted the Duet message")
	}
	h.env.Stdin = strings.NewReader("completed")
	h.mustRun(ExitOK, "parent", "answer", message.Name, "--key", reply.Key)
	if !strings.Contains(h.stdout.String(), reply.UID) {
		t.Fatal("CLI omitted the correlated answer receipt")
	}
}
