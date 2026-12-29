package v1alpha1_test

import (
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func validDuetCallerPolicy() *v1alpha1.CallerPolicy {
	p := validCallerPolicy()
	p.Name = "claude-duet"
	p.Spec.ServiceAccount, p.Spec.Profile = "dev-env-system/dev-env-claude-duet", "duet"
	p.Spec.Models = []string{"claude-opus-5-6", "gpt-6.3-astra", "gpt-6.2-sol"}
	p.Spec.MaxTimeout, p.Spec.MaxWorkers = "3h", 2
	starts, workers, weekly := int32(24), int32(12), int32(95)
	p.Spec.MaxStartsPerDay, p.Spec.MaxWorkerStartsPerDay, p.Spec.WeeklyAllowanceCutoffPercent = &starts, &workers, &weekly
	p.Spec.StartWindow = &v1alpha1.CallerPolicyStartWindow{Timezone: "America/New_York", From: "07:00", To: "23:00"}
	return p
}

func TestCallerPolicyDuetValidation(t *testing.T) {
	sonnet := validDuetCallerPolicy()
	sonnet.Spec.Models[0] = "claude-sonnet-5-6"
	if err := k8s.Create(ctx(t), sonnet, client.DryRunAll); err != nil {
		t.Fatalf("accept Duet Sonnet alongside future Codex models: %v", err)
	}
	for _, bounds := range []struct {
		starts, workers, weekly int32
		from, to                string
	}{
		{24, 12, 95, "07:00", "23:00"},
		{1, 1, 1, "23:00", "00:00"},
	} {
		p := validDuetCallerPolicy()
		p.Spec.MaxStartsPerDay, p.Spec.MaxWorkerStartsPerDay, p.Spec.WeeklyAllowanceCutoffPercent = &bounds.starts, &bounds.workers, &bounds.weekly
		p.Spec.StartWindow.From, p.Spec.StartWindow.To = bounds.from, bounds.to
		if err := k8s.Create(ctx(t), p, client.DryRunAll); err != nil {
			t.Fatalf("accept Duet bounds %+v: %v", bounds, err)
		}
	}
	for _, tc := range []struct {
		name, want string
		change     func(*v1alpha1.CallerPolicy)
	}{
		{"wrong name", "metadata.name claude-duet", func(p *v1alpha1.CallerPolicy) { p.Name = "meatball" }},
		{"wrong account at reserved name", "metadata.name claude-duet", func(p *v1alpha1.CallerPolicy) { p.Spec.ServiceAccount = "dev-env-system/dev-env-meatball" }},
		{"wrong profile", "profile must match", func(p *v1alpha1.CallerPolicy) { p.Spec.Profile = "dev" }},
		{"Fable", "Claude Duet models", func(p *v1alpha1.CallerPolicy) { p.Spec.Models[0] = "claude-fable-5-2" }},
		{"legacy Codex", "Claude Duet models", func(p *v1alpha1.CallerPolicy) { p.Spec.Models[0] = "gpt-6-astra" }},
		{"timeout", "maxTimeout is at most 3h", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxTimeout = "3h1s" }},
		{"workers", "maxWorkers is at most 2", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxWorkers = 3 }},
		{"missing starts", "maxStartsPerDay is required", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxStartsPerDay = nil }},
		{"zero starts", "maxStartsPerDay", func(p *v1alpha1.CallerPolicy) { *p.Spec.MaxStartsPerDay = 0 }},
		{"too many starts", "maxStartsPerDay", func(p *v1alpha1.CallerPolicy) { *p.Spec.MaxStartsPerDay = 25 }},
		{"missing worker starts", "maxWorkerStartsPerDay is required", func(p *v1alpha1.CallerPolicy) { p.Spec.MaxWorkerStartsPerDay = nil }},
		{"zero worker starts", "maxWorkerStartsPerDay", func(p *v1alpha1.CallerPolicy) { *p.Spec.MaxWorkerStartsPerDay = 0 }},
		{"too many worker starts", "maxWorkerStartsPerDay", func(p *v1alpha1.CallerPolicy) { *p.Spec.MaxWorkerStartsPerDay = 13 }},
		{"missing window", "startWindow is required", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow = nil }},
		{"wrong timezone", "startWindow.timezone", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow.Timezone = "Etc/UTC" }},
		{"missing timezone", "startWindow.timezone", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow.Timezone = "" }},
		{"bad from", "startWindow.from", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow.From = "7:00" }},
		{"bad to", "startWindow.to", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow.To = "24:00" }},
		{"same time", "startWindow from and to must differ", func(p *v1alpha1.CallerPolicy) { p.Spec.StartWindow.To = p.Spec.StartWindow.From }},
		{"missing weekly cutoff", "weeklyAllowanceCutoffPercent is required", func(p *v1alpha1.CallerPolicy) { p.Spec.WeeklyAllowanceCutoffPercent = nil }},
		{"zero weekly cutoff", "weeklyAllowanceCutoffPercent", func(p *v1alpha1.CallerPolicy) { *p.Spec.WeeklyAllowanceCutoffPercent = 0 }},
		{"weekly cutoff too high", "weeklyAllowanceCutoffPercent", func(p *v1alpha1.CallerPolicy) { *p.Spec.WeeklyAllowanceCutoffPercent = 96 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := validDuetCallerPolicy()
			tc.change(p)
			wantInvalid(t, k8s.Create(ctx(t), p, client.DryRunAll), tc.want)
		})
	}
}

func TestCallerPolicyDuetFieldsStayOutOfOtherShapes(t *testing.T) {
	p := validCallerPolicy()
	p.Name = "meatball"
	if err := k8s.Create(ctx(t), p, client.DryRunAll); err != nil {
		t.Fatalf("existing Meatball policy: %v", err)
	}
	duet := validDuetCallerPolicy().Spec
	tests := []struct {
		field  string
		change func(*v1alpha1.CallerPolicySpec)
	}{
		{"maxStartsPerDay", func(p *v1alpha1.CallerPolicySpec) { p.MaxStartsPerDay = duet.MaxStartsPerDay }},
		{"maxWorkerStartsPerDay", func(p *v1alpha1.CallerPolicySpec) { p.MaxWorkerStartsPerDay = duet.MaxWorkerStartsPerDay }},
		{"startWindow", func(p *v1alpha1.CallerPolicySpec) { p.StartWindow = duet.StartWindow }},
		{"weeklyAllowanceCutoffPercent", func(p *v1alpha1.CallerPolicySpec) { p.WeeklyAllowanceCutoffPercent = duet.WeeklyAllowanceCutoffPercent }},
	}
	for _, tc := range tests {
		for _, p := range []*v1alpha1.CallerPolicy{validCallerPolicy(), pairPolicy()} {
			tc.change(&p.Spec)
			wantInvalid(t, k8s.Create(ctx(t), p, client.DryRunAll), tc.field)
		}
	}
	p = validCallerPolicy()
	p.Spec.Models = duet.Models
	wantInvalid(t, k8s.Create(ctx(t), p, client.DryRunAll), "Meatball models")
	p = validCallerPolicy()
	p.Spec.Profile = "duet"
	wantInvalid(t, k8s.Create(ctx(t), p, client.DryRunAll), "profile must match")
}
