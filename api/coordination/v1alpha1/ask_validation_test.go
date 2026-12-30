package v1alpha1_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
)

func schemaAsk(name, state string) *coord.Ask {
	created := time.Date(2026, 10, 29, 20, 0, 0, 0, time.UTC)
	return &coord.Ask{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: coord.AskSpec{
			ID: name, Type: "info", Question: "Which option?",
			Options: []coord.AskOption{{ID: "a", Label: "Alpha"}}, AllowFreeText: true,
			Context:       coord.AskContext{SessionName: "sess", SessionUID: "uid-1"},
			CreatedAt:     metav1.NewTime(created),
			ExpiresAt:     metav1.NewTime(created.Add(time.Hour)),
			RequestID:     "request-01",
			RequestDigest: strings.Repeat("ab", 32),
		},
		Status: coord.AskStatus{State: state},
	}
}

func TestAskSchemaImmutableSpecAndSetOnceAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ask := schemaAsk("ask-0123456789abcdef", "")
	if err := kube.Create(ctx, ask); err != nil {
		t.Fatal(err)
	}
	mismatched := schemaAsk("ask-0123456789abcdef", "")
	mismatched.Name = "ask-fedcba9876543210"
	mismatched.Spec.ID = ask.Spec.ID
	mismatched.Spec.RequestID = "request-99"
	if err := kube.Create(ctx, mismatched); !apierrors.IsInvalid(err) {
		t.Fatal("name and id were allowed to differ", err)
	}
	bad := ask.DeepCopy()
	bad.Spec.Question = "Changed question"
	if err := kube.Update(ctx, bad); !apierrors.IsInvalid(err) {
		t.Fatal("spec was mutated", err)
	}

	if err := kube.Get(ctx, client.ObjectKeyFromObject(ask), ask); err != nil {
		t.Fatal(err)
	}
	ask.Status.State = "open"
	if err := kube.Status().Update(ctx, ask); err != nil {
		t.Fatal("open status", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(ask), ask); err != nil {
		t.Fatal(err)
	}
	ask.Status.State = "answered"
	ask.Status.Answer = &coord.AskAnswer{
		OptionID:   "a",
		AnsweredBy: coord.AskActor{Issuer: "https://issuer.example", Subject: "subject-1", DisplayName: "Board user"},
		AnsweredAt: metav1.NewTime(ask.Spec.CreatedAt.Add(time.Minute)),
	}
	if err := kube.Status().Update(ctx, ask); err != nil {
		t.Fatal("answer", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(ask), ask); err != nil {
		t.Fatal(err)
	}
	changed := ask.DeepCopy()
	changed.Status.Answer.Text = "a different note"
	if err := kube.Status().Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Fatal("answer was replaced", err)
	}
	reopened := ask.DeepCopy()
	reopened.Status.State = "open"
	if err := kube.Status().Update(ctx, reopened); !apierrors.IsInvalid(err) {
		t.Fatal("answered ask reopened", err)
	}

	withdrawn := schemaAsk("ask-abcdef0123456789", "")
	withdrawn.Spec.RequestID = "request-02"
	withdrawn.Spec.RequestDigest = strings.Repeat("cd", 32)
	if err := kube.Create(ctx, withdrawn); err != nil {
		t.Fatal(err)
	}
	withdrawn.Status.State = "withdrawn"
	if err := kube.Status().Update(ctx, withdrawn); err != nil {
		t.Fatal("withdraw", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(withdrawn), withdrawn); err != nil {
		t.Fatal(err)
	}
	withdrawn.Status.State = "open"
	if err := kube.Status().Update(ctx, withdrawn); !apierrors.IsInvalid(err) {
		t.Fatal("withdrawn ask reopened", err)
	}
}

func TestAskSchemaAcceptsAndRefusesStatusRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	missing := newSchemaAsk(t, ctx, "ask-aaaaaaaaaaaaaaaa", "request-aa")
	missing.Status.State = "answered"
	if err := kube.Status().Update(ctx, missing); !apierrors.IsInvalid(err) {
		t.Fatal("answered without an answer", err)
	}

	early := newSchemaAsk(t, ctx, "ask-bbbbbbbbbbbbbbbb", "request-bb")
	early.Status.State = "open"
	early.Status.Answer = schemaAnswer(early)
	if err := kube.Status().Update(ctx, early); !apierrors.IsInvalid(err) {
		t.Fatal("answer on an open ask", err)
	}

	expired := newSchemaAsk(t, ctx, "ask-cccccccccccccccc", "request-cc")
	expired.Status.State = "expired"
	if err := kube.Status().Update(ctx, expired); err != nil {
		t.Fatal("expired", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(expired), expired); err != nil {
		t.Fatal(err)
	}
	expired.Status.State = "open"
	if err := kube.Status().Update(ctx, expired); !apierrors.IsInvalid(err) {
		t.Fatal("expired ask reopened", err)
	}

	open := newSchemaAsk(t, ctx, "ask-dddddddddddddddd", "request-dd")
	open.Status.State = "open"
	if err := kube.Status().Update(ctx, open); err != nil {
		t.Fatal("open", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(open), open); err != nil {
		t.Fatal(err)
	}
	if err := kube.Status().Patch(ctx, open.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"status":null}`))); err != nil {
		t.Fatal("answer-free status removal", err)
	}

	kept := newSchemaAsk(t, ctx, "ask-eeeeeeeeeeeeeeee", "request-ee")
	kept.Status.State = "open"
	if err := kube.Status().Update(ctx, kept); err != nil {
		t.Fatal("open before answer", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(kept), kept); err != nil {
		t.Fatal(err)
	}
	kept.Status.State = "answered"
	kept.Status.Answer = schemaAnswer(kept)
	if err := kube.Status().Update(ctx, kept); err != nil {
		t.Fatal("answer", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(kept), kept); err != nil {
		t.Fatal(err)
	}
	if err := kube.Status().Update(ctx, kept.DeepCopy()); err != nil {
		t.Fatal("identical answer", err)
	}
	cleared := kept.DeepCopy()
	cleared.Status.Answer = nil
	if err := kube.Status().Update(ctx, cleared); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "an ask answer is set once") {
		t.Fatal("answer removed", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(kept), kept); err != nil {
		t.Fatal(err)
	}
	before := kept.DeepCopy()
	for _, patch := range []struct {
		name string
		kind types.PatchType
		body string
	}{
		{"status-null", types.MergePatchType, `{"status":null}`},
		{"status-remove", types.JSONPatchType, `[{"op":"remove","path":"/status"}]`},
	} {
		t.Run(patch.name, func(t *testing.T) {
			if err := kube.Status().Patch(ctx, kept.DeepCopy(), client.RawPatch(patch.kind, []byte(patch.body))); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "an ask answer cannot be dropped with status") {
				t.Fatal("status removal dropped the answer", err)
			}
			var got coord.Ask
			if err := kube.Get(ctx, client.ObjectKeyFromObject(kept), &got); err != nil {
				t.Fatal(err)
			}
			if got.ResourceVersion != before.ResourceVersion || !reflect.DeepEqual(got.Status, before.Status) {
				t.Fatal("refused status removal changed the ask", got.ResourceVersion, got.Status)
			}
		})
	}
}

func TestAskSchemaRequesterClosure(t *testing.T) {
	ctx := t.Context()
	ask := newSchemaAsk(t, ctx, "ask-8888888888888888", "request-closure")
	closure := coord.AskClosure{Reason: "requester-ended", At: metav1.NewTime(ask.Spec.CreatedAt.Add(time.Minute))}
	ask.Status.State = "open"
	if err := kube.Status().Update(ctx, ask); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		state, reason string
	}{
		{"open", closure.Reason},
		{"withdrawn", "some-other"},
	} {
		bad := ask.DeepCopy()
		bad.Status.State = tc.state
		bad.Status.Closure = closure.DeepCopy()
		bad.Status.Closure.Reason = tc.reason
		if err := kube.Status().Update(ctx, bad); !apierrors.IsInvalid(err) {
			t.Fatalf("accepted state %q and reason %q: %v", tc.state, tc.reason, err)
		}
	}
	ask.Status.State, ask.Status.Closure = "withdrawn", &closure
	if err := kube.Status().Update(ctx, ask); err != nil {
		t.Fatal(err)
	}
	var got coord.Ask
	if err := kube.Get(ctx, client.ObjectKeyFromObject(ask), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Status.Closure, &closure) {
		t.Fatalf("closure was lost or changed: %#v", got.Status.Closure)
	}
	got.Status.Closure = nil
	if err := kube.Status().Update(ctx, &got); !apierrors.IsInvalid(err) {
		t.Fatal("closure was cleared", err)
	}
}

func newSchemaAsk(t *testing.T, ctx context.Context, name, requestID string) *coord.Ask {
	t.Helper()
	ask := schemaAsk(name, "")
	ask.Spec.RequestID = requestID
	ask.Spec.RequestDigest = strings.Repeat("ef", 32)
	if err := kube.Create(ctx, ask); err != nil {
		t.Fatal(err)
	}
	return ask
}

func schemaAnswer(ask *coord.Ask) *coord.AskAnswer {
	return &coord.AskAnswer{
		OptionID:   "a",
		AnsweredBy: coord.AskActor{Issuer: "https://issuer.example", Subject: "subject-1", DisplayName: "Board user"},
		AnsweredAt: metav1.NewTime(ask.Spec.CreatedAt.Add(time.Minute)),
	}
}

func schemaGrant(name, requestID string) *coord.Ask {
	created := time.Date(2026, 10, 29, 20, 0, 0, 0, time.UTC)
	return &coord.Ask{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: coord.AskSpec{
			ID: name, Type: "grant", Question: "Access for this session?",
			AllowFreeText: false,
			Context:       coord.AskContext{SessionName: "sess", SessionUID: "uid-1"},
			CreatedAt:     metav1.NewTime(created),
			RequestID:     requestID,
			RequestDigest: strings.Repeat("ab", 32),
			Grant: &coord.AskGrant{
				UID:         "01234567-89ab-cdef-0123-456789abcdef",
				ScopeDigest: strings.Repeat("A", 43),
				Type:        "kube",
				Target:      "dev-env-grant-workloads",
				TTL:         "10m",
				Detail:      "dev",
			},
		},
	}
}

func TestAskSchemaGrantAccepted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ask := schemaGrant("ask-1111111111111111", "request-g1")
	if err := kube.Create(ctx, ask); err != nil {
		t.Fatal("grant with typed scope and no expiry", err)
	}
	yes := true
	ask.Status.State = "answered"
	ask.Status.Answer = &coord.AskAnswer{
		Approved:   &yes,
		AnsweredBy: coord.AskActor{Issuer: "https://issuer.example", Subject: "subject-1", DisplayName: "Board user", Username: "a+b@c"},
		AnsweredAt: metav1.NewTime(ask.Spec.CreatedAt.Add(time.Minute)),
	}
	if err := kube.Status().Update(ctx, ask); err != nil {
		t.Fatal("grant answer with username", err)
	}
}

func TestAskSchemaRefusesGrantShape(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info := schemaAsk("ask-2222222222222222", "")
	info.Spec.RequestID = "request-g2"
	info.Spec.Grant = schemaGrant("ask-2222222222222222", "request-g2").Spec.Grant
	if err := kube.Create(ctx, info); !apierrors.IsInvalid(err) {
		t.Fatal("info with a grant object", err)
	}
	withExpiry := schemaGrant("ask-3333333333333333", "request-g3")
	withExpiry.Spec.ExpiresAt = metav1.NewTime(withExpiry.Spec.CreatedAt.Add(time.Hour))
	if err := kube.Create(ctx, withExpiry); !apierrors.IsInvalid(err) {
		t.Fatal("grant with an expiry", err)
	}
	withScope := schemaGrant("ask-4444444444444444", "request-g4")
	withScope.Spec.Scope = &coord.AskScope{Action: "merge", Target: "repo", ExpiresAt: metav1.NewTime(withScope.Spec.CreatedAt.Add(time.Hour))}
	if err := kube.Create(ctx, withScope); !apierrors.IsInvalid(err) {
		t.Fatal("grant with an approval scope", err)
	}
	missing := schemaGrant("ask-5555555555555555", "request-g5")
	missing.Spec.Grant = nil
	if err := kube.Create(ctx, missing); !apierrors.IsInvalid(err) {
		t.Fatal("grant without a typed scope", err)
	}
}

func TestAskSchemaRefusesUsernameOnTheWrongKind(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	grant := schemaGrant("ask-6666666666666666", "request-g6")
	if err := kube.Create(ctx, grant); err != nil {
		t.Fatal(err)
	}
	yes := true
	grant.Status.State = "answered"
	grant.Status.Answer = &coord.AskAnswer{
		Approved:   &yes,
		AnsweredBy: coord.AskActor{Issuer: "https://issuer.example", Subject: "subject-1", DisplayName: "Board user"},
		AnsweredAt: metav1.NewTime(grant.Spec.CreatedAt.Add(time.Minute)),
	}
	if err := kube.Status().Update(ctx, grant); !apierrors.IsInvalid(err) {
		t.Fatal("grant answer with no username", err)
	}
	slashed := grant.DeepCopy()
	slashed.Status.Answer.AnsweredBy.Username = "tom/x"
	if err := kube.Status().Update(ctx, slashed); !apierrors.IsInvalid(err) {
		t.Fatal("grant answer with a slash in the username", err)
	}
	approval := schemaAsk("ask-7777777777777777", "")
	approval.Spec.RequestID = "request-g7"
	approval.Spec.Type = "approval"
	approval.Spec.Options = nil
	approval.Spec.Recommended = ""
	approval.Spec.AllowFreeText = false
	approval.Spec.Scope = &coord.AskScope{Action: "merge", Target: "repo", ExpiresAt: metav1.NewTime(approval.Spec.CreatedAt.Add(time.Hour))}
	if err := kube.Create(ctx, approval); err != nil {
		t.Fatal(err)
	}
	approval.Status.State = "answered"
	approval.Status.Answer = &coord.AskAnswer{
		Approved:   &yes,
		AnsweredBy: coord.AskActor{Issuer: "https://issuer.example", Subject: "subject-1", DisplayName: "Board user", Username: "tom"},
		AnsweredAt: metav1.NewTime(approval.Spec.CreatedAt.Add(time.Minute)),
	}
	if err := kube.Status().Update(ctx, approval); !apierrors.IsInvalid(err) {
		t.Fatal("approval answer with username", err)
	}
}
