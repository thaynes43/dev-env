package apiserver

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const tokDuet = "test-duet"

func duetPolicy() *v1alpha1.CallerPolicy {
	p := meatballPolicy()
	p.Name, p.UID = "claude-duet", "duet-policy-uid"
	p.Spec.ServiceAccount, p.Spec.Profile = duetAccount, "duet"
	p.Spec.Models = []string{"claude-opus-5-6", "gpt-6.3-astra", "gpt-6.2-sol"}
	p.Spec.MaxTimeout, p.Spec.MaxWorkers = "3h", 2
	starts, weekly := int32(6), int32(70)
	p.Spec.MaxStartsPerDay, p.Spec.WeeklyAllowanceCutoffPercent = &starts, &weekly
	p.Spec.StartWindow = &v1alpha1.CallerPolicyStartWindow{Timezone: duetTimezone, From: "07:00", To: "23:00"}
	return p
}

func duetRequest() apiv1.CreateSessionRequest {
	req := meatballRequest()
	req.Profile, req.Model, req.Limits.Timeout = "duet", "claude-opus-5-6", "3h"
	*req.Limits.MaxWorkers = 2
	return req
}

func bindDuetFixture(t *testing.T, f *fixture) {
	t.Helper()
	f.tmpl.Profiles["duet"] = f.tmpl.Profiles["dev"]
	id := saIdentity(duetAccount)
	id.PodName, id.PodUID = "duet-front-door", "duet-front-door-pod"
	f.auth[tokDuet] = id
}

func createDuet(t *testing.T, f *fixture, req apiv1.CreateSessionRequest) apiv1.Session {
	t.Helper()
	r := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
	if r.Code != http.StatusCreated {
		t.Fatalf("create Duet session: %d %s", r.Code, r.Body.String())
	}
	return decode[apiv1.Session](t, r)
}

func TestDuetFixedCallerPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.CallerPolicy)
	}{
		{"policy for the other account", func(p *v1alpha1.CallerPolicy) { p.Spec.ServiceAccount = meatballAccount }},
		{"wrong object", func(p *v1alpha1.CallerPolicy) { p.Name = "other" }},
		{"wrong profile", func(p *v1alpha1.CallerPolicy) { p.Spec.Profile = "dev" }},
		{"Fable", func(p *v1alpha1.CallerPolicy) { p.Spec.Models[0] = "claude-fable-5-2" }},
		{"too many workers", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxWorkers = 3 }},
		{"too long a task", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxTimeout = "4h" }},
		{"daily absent", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxStartsPerDay = nil }},
		{"window absent", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow = nil }},
		{"weekly absent", func(p *v1alpha1.CallerPolicy) { p.Spec.WeeklyAllowanceCutoffPercent = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duet := duetPolicy()
			tc.change(duet)
			f := meatballFixture(t, meatballPolicy(), duet)
			bindDuetFixture(t, f)
			// Even overlapping configuration leaves Duet in its reserved class.
			f.srv.Policy.Clients = append(f.srv.Policy.Clients, duetAccount)
			wantError(t, f.do(http.MethodGet, apiv1.SessionsPath, tokDuet, nil), http.StatusForbidden, apiv1.CodeForbidden)
			if r := f.do(http.MethodGet, apiv1.SessionsPath, tokMeatball, nil); r.Code != http.StatusOK {
				t.Fatalf("Meatball's own policy: %d %s", r.Code, r.Body.String())
			}
		})
	}
}

func TestDuetModelsAndOrdinaryProfile(t *testing.T) {
	for _, tc := range []struct{ model, agent, effort string }{
		{"claude-opus-5-6", "claude", "xhigh"},
		{"gpt-6.3-astra", "codex", "max"},
		{"gpt-6.2-sol", "codex", "max"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			f := meatballFixture(t, duetPolicy())
			bindDuetFixture(t, f)
			bindCatalogFixture(t, f)
			setDuetAllowance(t, f, tc.agent, "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
			req := duetRequest()
			req.Model, req.Agent = tc.model, tc.agent
			req.Project, req.Repo = "sample", "alias"
			other := req
			other.Profile = "dev"
			wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, other), http.StatusUnprocessableEntity, apiv1.CodeInvalid)
			profile := f.tmpl.Profiles["duet"]
			profile.ServiceAccount = "privileged-test-account"
			f.tmpl.Profiles["duet"] = profile
			wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), http.StatusForbidden, apiv1.CodeForbidden)
			bindDuetFixture(t, f)
			s := createDuet(t, f, req)
			if s.Profile != "duet" || s.Effort != tc.effort || s.Model != tc.model || f.session(s.Name).Spec.Parent != duetAccount {
				t.Fatalf("lost policy binding or preset: %+v", s)
			}
		})
	}
}

func TestDuetSuspendRoutesAndOwnership(t *testing.T) {
	ctx := context.Background()
	f := meatballFixture(t, meatballPolicy(), duetPolicy())
	bindDuetFixture(t, f)
	for name, parent := range map[string]string{
		"duet-coordinator": duetAccount,
		"meatball-session": meatballAccount,
		"human-session":    humanSA,
		"other-worker":     "other-session",
		"duet-worker":      "duet-coordinator",
	} {
		f.sessionPod(name, "dev", 1)
		s := f.session(name)
		s.Spec.Parent = parent
		if err := f.c.Update(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	list := f.do(http.MethodGet, apiv1.SessionsPath, tokDuet, nil)
	sessions := decode[apiv1.SessionList](t, list).Sessions
	if list.Code != http.StatusOK || len(sessions) != 1 || sessions[0].Name != "duet-coordinator" {
		t.Fatalf("unexpected Duet session list: %d %s", list.Code, list.Body.String())
	}
	if r := f.do(http.MethodGet, apiv1.SessionPath("duet-coordinator"), tokDuet, nil); r.Code != http.StatusOK {
		t.Fatalf("own session read: %d %s", r.Code, r.Body.String())
	}
	missing := f.do(http.MethodPost, apiv1.SessionSuspendPath("missing"), tokDuet, nil)
	wantError(t, missing, http.StatusForbidden, apiv1.CodeForbidden)
	for _, name := range []string{"meatball-session", "human-session", "other-worker", "duet-worker"} {
		r := f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil)
		if r.Code != missing.Code || r.Body.String() != missing.Body.String() || f.session(name).Spec.OperatingMode != "" {
			t.Fatalf("foreign suspend %s: %d %s", name, r.Code, r.Body.String())
		}
	}
	name := "duet-coordinator"
	for _, call := range []struct{ method, path string }{
		{http.MethodDelete, apiv1.SessionPath(name)},
		{http.MethodPost, apiv1.SessionResumePath(name)},
		{http.MethodGet, apiv1.SessionRaisePath(name)},
		{http.MethodPost, apiv1.SessionRaisePath(name)},
		{http.MethodDelete, apiv1.SessionRaisePath(name)},
		{http.MethodGet, apiv1.SessionPath(name) + "/log"},
	} {
		wantError(t, f.do(call.method, call.path, tokDuet, nil), http.StatusForbidden, apiv1.CodeForbidden)
	}
	wantError(t, f.do(http.MethodPost, apiv1.SessionSuspendPath("meatball-session"), tokMeatball, nil), http.StatusForbidden, apiv1.CodeForbidden)
	for _, want := range []int{http.StatusAccepted, http.StatusOK} {
		r := f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil)
		if r.Code != want || f.session(name).Spec.OperatingMode != v1alpha1.OperatingModeSuspended {
			t.Fatalf("own suspend: %d %s", r.Code, r.Body.String())
		}
	}
	if got := f.session(name).Annotations[v1alpha1.AnnotationSuspendedBy]; got != "policy/"+duetAccount {
		t.Fatalf("incorrect suspend attribution %q", got)
	}
}

func TestDuetSuspendFencesThePatch(t *testing.T) {
	f := meatballFixture(t, duetPolicy(), &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "changing-session", Namespace: sessionNS, UID: "session-uid"},
		Spec:       v1alpha1.AgentSessionSpec{Parent: duetAccount},
	})
	bindDuetFixture(t, f)
	patches := 0
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		patches++
		// Simulate a stale server snapshot at the write boundary.
		var changed v1alpha1.AgentSession
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &changed); err != nil {
			return err
		}
		changed.Spec.Parent = meatballAccount
		if err := c.Update(ctx, &changed); err != nil {
			return err
		}
		return c.Patch(ctx, obj, patch, opts...)
	}})
	r := f.do(http.MethodPost, apiv1.SessionSuspendPath("changing-session"), tokDuet, nil)
	wantError(t, r, http.StatusForbidden, apiv1.CodeForbidden)
	if patches != 1 || f.session("changing-session").Spec.OperatingMode != "" {
		t.Fatal("suspended a session after losing ownership", patches)
	}
}

func TestDuetDailyCountAndIdempotentRepeat(t *testing.T) {
	p := duetPolicy()
	*p.Spec.MaxStartsPerDay = 2
	f := meatballFixture(t, p)
	bindDuetFixture(t, f)
	now := f.now
	ctx := context.Background()
	for _, sample := range []struct {
		name, parent string
		age          time.Duration
		phase        v1alpha1.SessionPhase
	}{
		{"archived", duetAccount, time.Hour, v1alpha1.PhaseArchived},
		{"expired", duetAccount, 24 * time.Hour, v1alpha1.PhaseSuspended},
		{"other-account", meatballAccount, time.Hour, v1alpha1.PhaseFailed},
	} {
		f.now = now.Add(-sample.age)
		f.sessionPod(sample.name, "dev", 0)
		s := f.session(sample.name)
		s.Spec.Parent = sample.parent
		if err := f.c.Update(ctx, s); err != nil {
			t.Fatal(err)
		}
		s.Status.Phase = sample.phase
		if err := f.c.Status().Update(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	f.now = now
	setDuetAllowance(t, f, "claude", "30", now.Add(-time.Hour), now.Add(time.Hour))
	req := duetRequest()
	req.IdempotencyKey = "story-one"
	first := createDuet(t, f, req)
	e := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
	if !strings.Contains(e.Message, "2 starts in 24 hours") {
		t.Fatal(e.Message)
	}
	// A replay skips all start-only gates, including the allowance read.
	if err := f.c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}}); err != nil {
		t.Fatal(err)
	}
	replay := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
	if replay.Code != http.StatusOK || decode[apiv1.Session](t, replay).Name != first.Name {
		t.Fatalf("replay at daily limit: %d %s", replay.Code, replay.Body.String())
	}
}

func TestDuetBoundedResumeUsesItsOwnPolicy(t *testing.T) {
	p := duetPolicy()
	*p.Spec.MaxStartsPerDay = 1
	f := meatballFixture(t, meatballPolicy(), p)
	bindDuetFixture(t, f)
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	first := createDuet(t, f, duetRequest())
	r := f.do(http.MethodPost, apiv1.SessionSuspendPath(first.Name), tokDuet, nil)
	if r.Code != http.StatusAccepted {
		t.Fatalf("suspend: %d %s", r.Code, r.Body.String())
	}
	// The human can resume the same record after the start window closes and
	// while it still uses the only daily slot.
	f.now = time.Date(2026, 10, 7, 7, 0, 0, 0, time.UTC)
	if r := f.do(http.MethodPost, apiv1.SessionResumePath(first.Name), tokHuman, nil); r.Code != http.StatusAccepted {
		t.Fatalf("human resume: %d %s", r.Code, r.Body.String())
	}
	if err := f.c.Delete(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if r := f.do(http.MethodPost, apiv1.SessionSuspendPath(first.Name), tokHuman, nil); r.Code != http.StatusAccepted {
		t.Fatalf("human suspend: %d %s", r.Code, r.Body.String())
	}
	wantError(t, f.do(http.MethodPost, apiv1.SessionResumePath(first.Name), tokHuman, nil), http.StatusForbidden, apiv1.CodeForbidden)
}

func TestDuetCreateReadsEachGateOnceUnderTheLock(t *testing.T) {
	f := meatballFixture(t, duetPolicy())
	bindDuetFixture(t, f)
	setDuetAllowance(t, f, "claude", "30", f.now.Add(-time.Hour), f.now.Add(time.Hour))
	requireLock := func() {
		t.Helper()
		if f.srv.createMu.TryLock() {
			f.srv.createMu.Unlock()
			t.Error("admission snapshot or write happened outside the create lock")
		}
	}
	policies, allowances, sessions, creates := 0, 0, 0, 0
	f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch key {
			case client.ObjectKey{Namespace: callerPolicyNamespace, Name: "claude-duet"}:
				policies++
				if policies > 1 { // The first read authenticates the caller.
					requireLock()
				}
			case client.ObjectKey{Namespace: SessionAllowanceNamespace, Name: SessionAllowanceName}:
				allowances++
				requireLock()
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*v1alpha1.AgentSessionList); ok {
				sessions++
				requireLock()
			}
			return c.List(ctx, list, opts...)
		},
	})
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1alpha1.AgentSession); ok {
				creates++
				requireLock()
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	createDuet(t, f, duetRequest())
	if policies != 2 || allowances != 1 || sessions != 1 || creates != 1 {
		t.Fatalf("reads: policies=%d (including initial authentication), allowance=%d, sessions=%d, creates=%d", policies, allowances, sessions, creates)
	}
}
