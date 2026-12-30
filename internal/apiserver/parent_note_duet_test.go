package apiserver

import (
	"context"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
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
	child.Annotations[duetPolicyUID] = string(policy.UID)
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
	wantError(t, f.do(http.MethodGet, apiv1.SessionPath("duet-child"), tokDuet, nil), http.StatusForbidden, apiv1.CodeForbidden)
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
	policy := duetPolicy()
	if err := f.c.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	bindDuetFixture(t, f)
	s := f.session("child")
	s.Spec.Parent = duetAccount
	s.Annotations[duetPolicyUID] = string(policy.UID)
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

func TestDuetStartedSessionExchangesParentNotes(t *testing.T) {
	f, otherSession := meatballChildFixture(t)
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if sess, ok := obj.(*v1alpha1.AgentSession); ok {
				sess.UID = uuid.NewUUID()
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	policy := duetPolicy()
	if err := f.c.Create(context.Background(), policy); err != nil {
		t.Fatal(err)
	}
	bindDuetFixture(t, f)
	req := meatballRequest()
	req.Project = "dev-env"
	started := createDuet(t, f, req)
	session := f.session(started.Name)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: session.Namespace, Name: session.Name, UID: uuid.NewUUID(),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(session, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
		Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName, Containers: []corev1.Container{{Name: "agent", Image: "fixture"}}},
	}
	if err := f.c.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	id := saIdentity(sessionNS + "/" + controller.ServiceAccountName)
	id.PodName, id.PodUID = pod.Name, string(pod.UID)
	const child = "test-duet-child"
	f.auth[child] = id

	read := func(token, name, wantText string) apiv1.InboxMessage {
		t.Helper()
		w := f.do(http.MethodGet, apiv1.ParentNotesPath+"/"+name, token, nil)
		wantStatus(t, w, http.StatusOK)
		msg := decode[apiv1.InboxMessage](t, w)
		if msg.Name != name || msg.Text != wantText {
			t.Fatalf("wrong note: %+v", msg)
		}
		return msg
	}
	refuse := func(token, name string) {
		t.Helper()
		path := apiv1.ParentNotesPath + "/" + name
		wantError(t, f.do(http.MethodGet, path, token, nil), http.StatusNotFound, apiv1.CodeNotFound)
		wantError(t, f.do(http.MethodPost, path+"/answer", token, apiv1.AnswerParentRequest{Key: "other-answer", Text: "wrong sender"}), http.StatusNotFound, apiv1.CodeNotFound)
	}
	expectReply := func(reply apiv1.InboxMetadata, original apiv1.InboxMetadata) {
		t.Helper()
		if reply.InReplyTo == nil || reply.InReplyTo.Name != original.Name || reply.InReplyTo.UID != original.UID {
			t.Fatalf("reply %+v did not bind to %s with UID %s", reply.InReplyTo, original.Name, original.UID)
		}
	}

	plain := tellParentNote(t, f, tokDuet, apiv1.TellParentRequest{
		Session: started.Name, Key: "send-once", Text: "What is the result?",
	}, http.StatusCreated)
	read(child, plain.Name, "What is the result?")
	refuse(otherSession, plain.Name)
	refuse(tokMeatball, plain.Name)
	answer := answerParentTest(t, f, child, plain.Name, "answer-once", "Fixture ready.", http.StatusCreated)
	expectReply(read(tokDuet, answer.Name, "Fixture ready.").InboxMetadata, plain)
	refuse(tokMeatball, answer.Name)
	replay := answerParentTest(t, f, child, plain.Name, "answer-once", "Fixture ready.", http.StatusOK)
	if replay.Name != answer.Name || replay.UID != answer.UID {
		t.Fatal("repeat returned a different answer")
	}
	answerParentTest(t, f, child, plain.Name, "second-answer", "A different answer.", http.StatusConflict)

	notes := make(map[string]apiv1.InboxMetadata)
	for _, kind := range []string{inbox.KindResult, inbox.KindBlocker} {
		text := "Fixture " + kind + "."
		note := tellParentNote(t, f, child, apiv1.TellParentRequest{Key: "report-" + kind, Kind: kind, Text: text}, http.StatusCreated)
		if note.CallerRecipient == nil || note.CallerRecipient.ServiceAccount != duetAccount || note.CallerRecipient.PolicyUID != string(policy.UID) {
			t.Fatalf("note lost its policy parent: %+v", note)
		}
		notes[note.Name] = note
		refuse(otherSession, note.Name)
		refuse(tokMeatball, note.Name)
		read(tokDuet, note.Name, text)
	}
	waiting := parentNoteList(t, f, tokDuet, "?waiting=true")
	if len(waiting.Items) != len(notes) {
		t.Fatalf("Duet waiting list: %+v", waiting.Items)
	}
	for _, item := range waiting.Items {
		note, ok := notes[item.Name]
		if !ok || item.UID != note.UID || item.Kind != note.Kind {
			t.Fatalf("unexpected pending note: %+v", item)
		}
		reply := answerParentTest(t, f, tokDuet, note.Name, "received-"+note.Kind, "Received.", http.StatusCreated)
		expectReply(read(child, reply.Name, "Received.").InboxMetadata, note)
		answerParentTest(t, f, tokDuet, note.Name, "again-"+note.Kind, "A different answer.", http.StatusConflict)
	}
	list := parentNoteList(t, f, tokDuet, "?box=inbox")
	if len(list.Items) != 3 {
		t.Fatalf("Duet inbox: %+v", list.Items)
	}
	var replies int
	for _, item := range list.Items {
		if item.InReplyTo != nil {
			expectReply(item, plain)
			replies++
		}
	}
	if replies != 1 || len(parentNoteList(t, f, tokDuet, "?waiting=true").Items) != 0 ||
		len(parentNoteList(t, f, tokMeatball, "?box=inbox").Items) != 0 {
		t.Fatal("unexpected reply, waiting note, or visible note for Meatball")
	}
}
