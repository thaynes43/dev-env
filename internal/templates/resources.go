package templates

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

type ResolvedResources struct {
	Preset       v1alpha1.SizeClass
	Requirements corev1.ResourceRequirements
	Tmp          resource.Quantity
	Home         resource.Quantity
	StorageClass string
}

// EffectiveResources resolves the next regular pod and its initial HOME.
// Current ceilings are for admission of new requests. A provisioned claim's
// storage request is authoritative for the retained HOME.
func (t *Templates) EffectiveResources(s *v1alpha1.AgentSession) (ResolvedResources, error) {
	preset := s.NextPodSize()
	size, err := t.Size(preset)
	if err != nil {
		return ResolvedResources{}, err
	}
	result := ResolvedResources{
		Preset:       preset,
		Requirements: corev1.ResourceRequirements{Requests: size.Requests.DeepCopy(), Limits: size.Limits.DeepCopy()},
		Tmp:          resource.MustParse("8Gi"),
		Home:         t.Home.Size.DeepCopy(),
		StorageClass: t.StorageClassFor(s.Spec.Size),
	}
	if size.TmpSizeLimit != nil {
		result.Tmp = size.TmpSizeLimit.DeepCopy()
	}
	if s.Spec.Resources == nil && s.Spec.ResourceResize == nil {
		return result, nil
	}
	if s.Spec.Caller != "" || s.Spec.Workspace != nil || s.Spec.ProjectCanary != nil || s.Spec.PrivatePilot != nil {
		return ResolvedResources{}, fmt.Errorf("resource overrides require an ordinary private session")
	}
	choices, err := v1alpha1.ParseSessionResources(s.Spec.Resources, false)
	if err != nil {
		return ResolvedResources{}, fmt.Errorf("spec.resources: %w", err)
	}
	if resize := s.Spec.ResourceResize; resize != nil {
		overrides := resize.Overrides.AsResources()
		raised, err := v1alpha1.ParseSessionResources(&overrides, false)
		if err != nil {
			return ResolvedResources{}, fmt.Errorf("spec.resourceResize.overrides: %w", err)
		}
		before := resize.Previous.AsResources()
		previous, err := v1alpha1.ParseSessionResources(&before, false)
		if err != nil || resize.HomeUID == "" || resize.Caller == "" || resize.At.IsZero() ||
			(!previous.CPU.IsZero() && raised.CPU.Cmp(previous.CPU) <= 0) ||
			(!previous.Memory.IsZero() && raised.Memory.Cmp(previous.Memory) <= 0) ||
			(!previous.Tmp.IsZero() && raised.Tmp.Cmp(previous.Tmp) <= 0) {
			return ResolvedResources{}, fmt.Errorf("spec.resourceResize has an invalid audit record")
		}

		if raised.CPU.Cmp(choices.CPU) > 0 {
			choices.CPU = raised.CPU
		}
		if raised.Memory.Cmp(choices.Memory) > 0 {
			choices.Memory = raised.Memory
		}
		if raised.Tmp.Cmp(choices.Tmp) > 0 {
			choices.Tmp = raised.Tmp
		}
	}
	if choices.CPU.Cmp(*result.Requirements.Limits.Cpu()) > 0 {
		result.Requirements.Limits[corev1.ResourceCPU] = choices.CPU
	}
	if choices.Memory.Cmp(*result.Requirements.Limits.Memory()) > 0 {
		result.Requirements.Limits[corev1.ResourceMemory] = choices.Memory
		limit := choices.Memory.Value()
		// Round up without adding to the limit, and keep any larger preset request.
		request := resource.NewQuantity((limit-1)/4+1, resource.BinarySI)
		if request.Cmp(*result.Requirements.Requests.Memory()) > 0 {
			result.Requirements.Requests[corev1.ResourceMemory] = *request
		}
	}
	if choices.Tmp.Cmp(result.Tmp) > 0 {
		result.Tmp = choices.Tmp
	}
	if !choices.Home.IsZero() {
		result.Home = choices.Home
	}
	return result, nil
}

// AdmitResourceChoices applies the current ceilings to a new Session only.
func (t *Templates) AdmitResourceChoices(s *v1alpha1.AgentSession) (ResolvedResources, error) {
	effective, err := t.EffectiveResources(s)
	if err != nil || s.Spec.Resources == nil {
		return effective, err
	}
	base, err := t.EffectiveResources(&v1alpha1.AgentSession{Spec: v1alpha1.AgentSessionSpec{Size: s.Spec.Size}})
	if err != nil {
		return ResolvedResources{}, err
	}
	ceilings, err := v1alpha1.ParseSessionResources(t.ResourceCeilings, true)
	if err != nil {
		return ResolvedResources{}, fmt.Errorf("resourceCeilings: %w", err)
	}
	for _, field := range []struct {
		name, choice         string
		value, base, ceiling resource.Quantity
	}{
		{"cpu", s.Spec.Resources.CPU, *effective.Requirements.Limits.Cpu(), *base.Requirements.Limits.Cpu(), ceilings.CPU},
		{"memory", s.Spec.Resources.Memory, *effective.Requirements.Limits.Memory(), *base.Requirements.Limits.Memory(), ceilings.Memory},
		{"tmp", s.Spec.Resources.Tmp, effective.Tmp, base.Tmp, ceilings.Tmp},
		{"home", s.Spec.Resources.Home, effective.Home, base.Home, ceilings.Home},
	} {
		if field.choice == "" {
			continue
		}
		if field.ceiling.IsZero() {
			return ResolvedResources{}, fmt.Errorf("%s has no configured resource ceiling", field.name)
		}
		if field.value.Cmp(field.base) <= 0 {
			return ResolvedResources{}, fmt.Errorf("%s must exceed the preset quantity %s", field.name, field.base.String())
		}
		if field.value.Cmp(field.ceiling) > 0 {
			return ResolvedResources{}, fmt.Errorf("%s exceeds the configured ceiling %s", field.name, field.ceiling.String())
		}
	}
	return effective, nil
}
