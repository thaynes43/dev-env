package templates

import (
	"os"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func TestResourceCeilingsAreStrictAndExcludedFromRevisions(t *testing.T) {
	doc, err := os.ReadFile("testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	base, err := Parse(map[string]string{Key: string(doc)})
	if err != nil {
		t.Fatal(err)
	}
	baseReview, err := base.ReviewRevision()
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range []string{`{}`, `{cpu: "8", memory: 24Gi, tmp: 64Gi, home: 40Gi}`} {
		got, err := Parse(map[string]string{Key: string(doc) + "\nresourceCeilings: " + block})
		if err != nil {
			t.Fatal(err)
		}
		review, err := got.ReviewRevision()
		if err != nil || got.ResourceCeilings == nil || review != baseReview || got.Revision() != base.Revision() {
			t.Fatalf("block %s changed revisions: %s, %s (%v)", block, got.Revision(), review, err)
		}
	}
	for _, block := range []string{
		`null`, `{cpu: null}`, `{cpu: ""}`, `{cpu: 8}`, `{cpu: "8", cpu: "7"}`, `{CPu: "8"}`,
		`{cpu: "8001m"}`, `{memory: "25769803777"}`, `{tmp: "68719476737"}`, `{home: "9Ei"}`,
	} {
		if _, err := Parse(map[string]string{Key: string(doc) + "\nresourceCeilings: " + block}); err == nil {
			t.Errorf("accepted ceilings %s", block)
		}
	}
}

func TestResourceChoiceBoundsAreIndependent(t *testing.T) {
	doc, err := os.ReadFile("testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	conf, err := Parse(map[string]string{Key: string(doc)})
	if err != nil {
		t.Fatal(err)
	}
	bounds := v1alpha1.SessionResources{CPU: "8", Memory: "24Gi", Tmp: "64Gi", Home: "40Gi"}
	s := &v1alpha1.AgentSession{Spec: v1alpha1.AgentSessionSpec{Size: v1alpha1.SizeS, Resources: &bounds}}
	for _, tc := range []struct {
		name   string
		field  func(*v1alpha1.SessionResources) *string
		above  string
		preset string
	}{
		{"cpu", func(r *v1alpha1.SessionResources) *string { return &r.CPU }, "8001m", "2"},
		{"memory", func(r *v1alpha1.SessionResources) *string { return &r.Memory }, "25769803777", "4Gi"},
		{"tmp", func(r *v1alpha1.SessionResources) *string { return &r.Tmp }, "68719476737", "8Gi"},
		{"home", func(r *v1alpha1.SessionResources) *string { return &r.Home }, "42949672961", "20Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ceilings, choices := bounds, bounds
			conf.ResourceCeilings, s.Spec.Resources = &ceilings, &choices
			if _, err := conf.AdmitResourceChoices(s); err != nil {
				t.Fatalf("boundary refused: %v", err)
			}
			*tc.field(&choices) = tc.above
			if _, err := conf.AdmitResourceChoices(s); err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("above-cap choice was not identified: %v", err)
			}
			*tc.field(&choices) = tc.preset
			if _, err := conf.AdmitResourceChoices(s); err == nil || !strings.Contains(err.Error(), "exceed the preset") {
				t.Fatalf("equal choice accepted: %v", err)
			}
			*tc.field(&choices) = *tc.field(&bounds)
			*tc.field(&ceilings) = ""
			if _, err := conf.AdmitResourceChoices(s); err == nil || !strings.Contains(err.Error(), tc.name+" has no") {
				t.Fatalf("missing per-field ceiling was not identified: %v", err)
			}
		})
	}
}

func TestResourceMemoryRequestUsesGreaterPresetAndRoundsUp(t *testing.T) {
	doc, err := os.ReadFile("testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	conf, err := Parse(map[string]string{Key: string(doc)})
	if err != nil {
		t.Fatal(err)
	}

	s := &v1alpha1.AgentSession{Spec: v1alpha1.AgentSessionSpec{
		Size: v1alpha1.SizeS, Resources: &v1alpha1.SessionResources{Memory: "4294967297"},
	}}
	got, err := conf.EffectiveResources(s)
	if err != nil || got.Requirements.Requests.Memory().Value() != 1073741825 {
		t.Fatalf("round request up to a whole byte: %+v, %v", got, err)
	}
	s.Spec.SizeResize = &v1alpha1.SessionSizeResize{Size: v1alpha1.SizeM}
	got, err = conf.EffectiveResources(s)
	if err != nil || got.Requirements.Requests.Memory().String() != "2Gi" {
		t.Fatalf("use raised preset's request: %+v, %v", got, err)
	}
}
