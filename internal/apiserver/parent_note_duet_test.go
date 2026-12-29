package apiserver

import (
	"context"
	"net/http"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/inbox"
)

func TestDuetParentNoteIsolationAndReplies(t *testing.T) {
	ctx := context.Background()
	f, meatballChild := meatballChildFixture(t)
	policy := duetPolicy()
	if err := f.c.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	bindDuetFixture(t, f)
	duetChild := f.sessionPod("duet-child", "duet", 0)
	child := f.session("duet-child")
	meatball := f.session("child")
	child.Spec.Parent, child.Spec.Repo, child.Annotations = duetAccount, meatball.Spec.Repo, meatball.Annotations
	if err := f.c.Update(ctx, child); err != nil {
		t.Fatal(err)
	}

	ask := apiv1.TellParentRequest{Key: "ask-parent", Kind: inbox.KindQuestion, Text: "which fixture"}
	mNote := tellParentNote(t, f, meatballChild, ask, http.StatusCreated)
	dNote := tellParentNote(t, f, duetChild, ask, http.StatusCreated)
	if dNote.CallerRecipient == nil || dNote.CallerRecipient.ServiceAccount != duetAccount || dNote.CallerRecipient.PolicyUID != string(policy.UID) {
		t.Fatalf("wrong recipient: %+v", dNote.CallerRecipient)
	}
	answer := apiv1.AnswerParentRequest{Key: "answer-ask", Text: "the first fixture"}
	dReply := answerParentTest(t, f, tokDuet, dNote.Name, answer.Key, answer.Text, http.StatusCreated)
	if dReply.CallerSender == nil || dReply.CallerSender.ServiceAccount != duetAccount || dReply.CallerSender.PolicyUID != string(policy.UID) ||
		dReply.InReplyTo == nil || dReply.InReplyTo.Name != dNote.Name || dReply.InReplyTo.UID != dNote.UID {
		t.Fatalf("bad caller answer binding: %+v", dReply)
	}

	for _, tc := range []struct {
		token, own string
		foreign    []string
	}{
		{tokMeatball, mNote.Name, []string{dNote.Name, dReply.Name}},
		{tokDuet, dNote.Name, []string{mNote.Name}},
	} {
		got := parentNoteList(t, f, tc.token, "?box=inbox")
		if len(got.Items) != 1 || got.Items[0].Name != tc.own {
			t.Fatalf("foreign notes in inbox: %+v", got.Items)
		}
		for _, verb := range []struct {
			method, suffix string
			body           any
		}{
			{http.MethodGet, "", nil},
			{http.MethodPost, "/answer", answer},
		} {
			missing := f.do(verb.method, apiv1.ParentNotesPath+"/"+missingParentNoteName+verb.suffix, tc.token, verb.body)
			wantError(t, missing, http.StatusNotFound, apiv1.CodeNotFound)
			for _, name := range tc.foreign {
				hidden := f.do(verb.method, apiv1.ParentNotesPath+"/"+name+verb.suffix, tc.token, verb.body)
				if hidden.Code != missing.Code || hidden.Body.String() != missing.Body.String() {
					t.Fatalf("foreign note was inferable: %d %s", hidden.Code, hidden.Body.String())
				}
			}
		}
	}
	if got := parentNoteList(t, f, tokMeatball, "?box=sent"); len(got.Items) != 0 {
		t.Fatalf("other caller's reply appeared in sent: %+v", got.Items)
	}

	send := apiv1.TellParentRequest{Session: "child", Key: "send-to-child", Text: "send the result"}
	foreign := f.do(http.MethodPost, apiv1.ParentNotesPath, tokDuet, send)
	wantError(t, foreign, http.StatusNotFound, apiv1.CodeNotFound)
	send.Session = "missing-child"
	missing := f.do(http.MethodPost, apiv1.ParentNotesPath, tokDuet, send)
	if foreign.Code != missing.Code || foreign.Body.String() != missing.Body.String() {
		t.Fatal("sending to a foreign session was inferable")
	}
	send.Session = "duet-child"
	plain := tellParentNote(t, f, tokDuet, send, http.StatusCreated)
	if r := f.do(http.MethodGet, apiv1.ParentNotesPath+"/"+plain.Name, duetChild, nil); r.Code != http.StatusOK {
		t.Fatalf("own child could not read the new message: %d %s", r.Code, r.Body.String())
	}
	wantError(t, f.do(http.MethodPost, apiv1.ParentNotesPath+"/"+plain.Name+"/answer", meatballChild, answer), http.StatusNotFound, apiv1.CodeNotFound)
	reply := answerParentTest(t, f, duetChild, plain.Name, "child-answer", "result ready", http.StatusCreated)
	if reply.CallerRecipient == nil || *reply.CallerRecipient != *plain.CallerSender ||
		reply.InReplyTo == nil || reply.InReplyTo.Name != plain.Name || reply.InReplyTo.UID != plain.UID {
		t.Fatalf("child answer lost the exact caller or note binding: %+v", reply)
	}
	replay := answerParentTest(t, f, duetChild, plain.Name, "child-answer", "result ready", http.StatusOK)
	if replay.Name != reply.Name || replay.UID != reply.UID {
		t.Fatal("child's repeat did not confirm original reply")
	}
	accepted := parentNoteList(t, f, tokDuet, "?box=inbox")
	if len(accepted.Items) != 2 || accepted.Items[1].Name != reply.Name {
		t.Fatalf("Duet did not receive the child's correlated answer: %+v", accepted.Items)
	}
	if got := parentNoteList(t, f, tokDuet, "?waiting=true"); len(got.Items) != 0 {
		t.Fatalf("answered notes or replies appeared as unanswered: %+v", got.Items)
	}
	for _, token := range []string{tokDuet, tokMeatball} {
		wantError(t, f.do(http.MethodGet, apiv1.ParentNotesWaitAnyPath+"?seconds=1", token, nil), http.StatusForbidden, apiv1.CodeForbidden)
	}

	if err := f.c.Delete(ctx, policy); err != nil {
		t.Fatal(err)
	}
	newPolicy := duetPolicy()
	newPolicy.UID = "duet-replacement-uid"
	if err := f.c.Create(ctx, newPolicy); err != nil {
		t.Fatal(err)
	}
	for _, note := range []apiv1.InboxMetadata{dNote, dReply, plain, reply} {
		wantError(t, f.do(http.MethodGet, apiv1.ParentNotesPath+"/"+note.Name, tokDuet, nil), http.StatusNotFound, apiv1.CodeNotFound)
	}
	for _, box := range []string{"inbox", "sent"} {
		if got := parentNoteList(t, f, tokDuet, "?box="+box); len(got.Items) != 0 {
			t.Fatalf("replacement policy inherited notes in %s", box)
		}
	}
	wantError(t, f.do(http.MethodPost, apiv1.ParentNotesPath+"/"+plain.Name+"/answer", duetChild, answer), http.StatusNotFound, apiv1.CodeNotFound)
}

func TestDuetAnswerCorrelatesToTheCurrentNoteUID(t *testing.T) {
	ctx := context.Background()
	f, child := meatballChildFixture(t)
	if err := f.c.Create(ctx, duetPolicy()); err != nil {
		t.Fatal(err)
	}
	bindDuetFixture(t, f)
	s := f.session("child")
	s.Spec.Parent = duetAccount
	if err := f.c.Update(ctx, s); err != nil {
		t.Fatal(err)
	}
	note := tellParentNote(t, f, child, apiv1.TellParentRequest{Key: "need-uid", Kind: inbox.KindQuestion, Text: "first"}, http.StatusCreated)
	stored, err := f.srv.Inbox.Get(ctx, note.Name)
	if err != nil {
		t.Fatal(err)
	}
	reply := answerParentTest(t, f, tokDuet, note.Name, "first-answer", "old answer", http.StatusCreated)
	if reply.InReplyTo == nil || reply.InReplyTo.UID != note.UID {
		t.Fatal("reply lacks original UID")
	}
	if err := f.c.Delete(ctx, stored); err != nil {
		t.Fatal(err)
	}
	stored.ResourceVersion = ""
	stored.UID = "replacement-note-uid"
	if err := f.c.Create(ctx, stored); err != nil {
		t.Fatal(err)
	}
	waiting := parentNoteList(t, f, tokDuet, "?waiting=true")
	if len(waiting.Items) != 1 || waiting.Items[0].UID != string(stored.UID) {
		t.Fatalf("previous reply was attributed to same-name replacement: %+v", waiting.Items)
	}
	newReply := answerParentTest(t, f, tokDuet, note.Name, "second-answer", "new answer", http.StatusCreated)
	if newReply.InReplyTo == nil || newReply.InReplyTo.UID != string(stored.UID) {
		t.Fatal("new reply lacks replacement UID")
	}
}
