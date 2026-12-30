package apiserver

import (
	"net/http"
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const tokDuet = "test-duet"

func duetPolicy() *v1alpha1.CallerPolicy {
	p := meatballPolicy()
	p.Name, p.UID = "claude-duet", "duet-policy-uid"
	p.Spec.ServiceAccount = duetAccount
	return p
}

func bindDuetFixture(t *testing.T, f *fixture) {
	t.Helper()
	id := saIdentity(duetAccount)
	id.PodName, id.PodUID = "duet-front-door", "duet-front-door-pod"
	f.auth[tokDuet] = id
}

func createDuet(t *testing.T, f *fixture, req apiv1.CreateSessionRequest) apiv1.Session {
	t.Helper()
	r := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
	wantStatus(t, r, http.StatusCreated)
	return decode[apiv1.Session](t, r)
}

func TestDuetRefusesMissingOrMismatchedPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.CallerPolicy)
	}{
		{"missing", func(p *v1alpha1.CallerPolicy) { p.Name = "elsewhere" }},
		{"other account", func(p *v1alpha1.CallerPolicy) { p.Spec.ServiceAccount = meatballAccount }},
		{"other profile", func(p *v1alpha1.CallerPolicy) { p.Spec.Profile = "ops" }},
		{"unsupported model", func(p *v1alpha1.CallerPolicy) { p.Spec.Models = []string{"fake-model"} }},
		{"excess workers", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxWorkers = 5 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := duetPolicy()
			tc.change(p)
			f := meatballFixture(t, meatballPolicy(), p)
			bindDuetFixture(t, f)
			f.srv.Policy.Clients = append(f.srv.Policy.Clients, duetAccount)
			wantError(t, f.do(http.MethodGet, apiv1.SessionsPath, tokDuet, nil), http.StatusForbidden, apiv1.CodeForbidden)
			wantError(t, f.do(http.MethodPost, apiv1.SessionSuspendPath("foreign"), tokDuet, nil), http.StatusForbidden, apiv1.CodeForbidden)
			wantStatus(t, f.do(http.MethodGet, apiv1.SessionsPath, tokMeatball, nil), http.StatusOK)
		})
	}
}
