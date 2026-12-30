package frontdoor

import (
	"context"
	"errors"
	"fmt"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func isDuetNoteParty(c *apiv1.InboxCaller) bool {
	return c != nil && c.ServiceAccount == duetAccount && c.PolicyUID != ""
}

func isPlainParentNote(note apiv1.InboxMetadata) bool {
	return note.InReplyTo == nil && (note.Kind == "" || note.Kind == apiv1.InboxKindPlain)
}

// duetReplyMatches checks the original through the same caller-scoped API.
// The reply must name the saved note and its UID, and come from its recipient.
func (h *handler) duetReplyMatches(ctx context.Context, reply apiv1.InboxMetadata) bool {
	ref := reply.InReplyTo
	if reply.Kind != apiv1.InboxKindReply || !parentNoteNameOK(reply.Name) || !isDuetNoteParty(reply.CallerRecipient) ||
		ref == nil || !parentNoteNameOK(ref.Name) || ref.UID == "" {
		return false
	}
	sent, err := h.op.ReadParentNote(ctx, ref.Name)
	return err == nil && sent.Name == ref.Name && sent.UID == ref.UID &&
		isDuetNoteParty(sent.CallerSender) && *sent.CallerSender == *reply.CallerRecipient &&
		isPlainParentNote(sent.InboxMetadata) && sent.Recipient == reply.Sender &&
		sent.Project == reply.Project && sent.Recipient.UID != ""
}

func (h *handler) duetParentWaiting(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args, "limit", "continue", "reply_continue"); err != nil {
		return "", err
	}
	limit, has, err := intArg(args, "limit")
	if err != nil {
		return "", err
	}
	if !has {
		limit = 100
	}
	if limit > duetNotesMaximum {
		return "", fmt.Errorf("limit must be between %d and %d", positiveMinimum, duetNotesMaximum)
	}
	cursor, has, err := strArg(args, "continue")
	if err != nil || has && !parentCursorOK(cursor) {
		return "", errors.New("the continuation is not valid")
	}
	replyCursor, has, err := strArg(args, "reply_continue")
	if err != nil || has && !parentCursorOK(replyCursor) {
		return "", errors.New("the reply continuation is not valid")
	}

	waiting, waitingErr := h.op.ListParentNotes(ctx, apiv1.ParentNotesInbox, limit, cursor, true)
	inbox, inboxErr := h.op.ListParentNotes(ctx, apiv1.ParentNotesInbox, limit, replyCursor, false)
	replies := apiv1.InboxList{Continue: inbox.Continue}
	for i, note := range inbox.Items {
		if int64(i) == limit {
			break
		}
		if h.duetReplyMatches(ctx, note) {
			replies.Items = append(replies.Items, note)
		}
	}
	waitingText := "unavailable\n"
	if waitingErr == nil {
		waitingText = formatParentWaiting(waiting, false)
	}
	replyText := "unavailable\n"
	if inboxErr == nil {
		replyText = formatParentWaiting(replies, true)
	}
	return "unanswered notes:\n" + waitingText + "\nreplies to your messages:\n" + replyText,
		errors.Join(waitingErr, inboxErr)
}
