package v1alpha1_test

import (
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestDuetCallerPolicyValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*v1alpha1.CallerPolicy)
		refuse string
	}{
		{"full bounds and model list", func(*v1alpha1.CallerPolicy) {}, ""},
		{"swapped account", func(p *v1alpha1.CallerPolicy) { p.Spec.ServiceAccount = apiv1.MeatballServiceAccount }, "metadata.name claude-duet"},
		{"swapped name", func(p *v1alpha1.CallerPolicy) { p.Name = "meatball" }, "metadata.name claude-duet"},
		{"wrong profile", func(p *v1alpha1.CallerPolicy) { p.Spec.Profile = "ops" }, "profile"},
		{"workers exceed bounds", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxWorkers = 5 }, "maxWorkers"},
		{"timeout exceeds bounds", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxTimeout = "4h1s" }, "maxTimeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := validCallerPolicy()
			p.Name, p.Spec.ServiceAccount = "claude-duet", apiv1.DuetServiceAccount
			tc.edit(p)
			err := k8s.Create(ctx(t), p)
			if tc.refuse != "" {
				wantInvalid(t, err, tc.refuse)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
