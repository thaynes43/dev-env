package apiserver

import (
	"context"
	"net/http"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (s *Server) requestResourceResize(ctx context.Context, sess *v1alpha1.AgentSession, homeUID string, req apiv1.ComputeResourceChoices, c *caller) (int, any, error) {
	choice := v1alpha1.SessionComputeResources(req).AsResources()
	values, err := v1alpha1.ParseSessionResources(&choice, false)
	if err != nil {
		return 0, nil, invalid(fieldError("resources", "%v", err))
	}
	t, err := s.readResizeTemplates(ctx)
	if err != nil {
		return 0, nil, err
	}
	current, err := t.EffectiveResources(sess)
	if err != nil {
		return 0, nil, resizeConflict("The session's current resources could not be resolved.")
	}
	ceilings, err := v1alpha1.ParseSessionResources(t.ResourceCeilings, true)
	if err != nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The resource ceilings cannot be read.")
	}

	var overrides, previous v1alpha1.SessionComputeResources
	if record := sess.Spec.ResourceResize; record != nil {
		overrides = record.Overrides
	}
	for _, field := range []struct {
		name                  string
		target, base, ceiling resource.Quantity
		override, before      *string
	}{
		{"cpu", values.CPU, *current.Requirements.Limits.Cpu(), ceilings.CPU, &overrides.CPU, &previous.CPU},
		{"memory", values.Memory, *current.Requirements.Limits.Memory(), ceilings.Memory, &overrides.Memory, &previous.Memory},
		{"tmp", values.Tmp, current.Tmp, ceilings.Tmp, &overrides.Tmp, &previous.Tmp},
	} {
		if field.target.IsZero() {
			continue
		}
		switch field.target.Cmp(field.base) {
		case -1:
			return 0, nil, resizeConflict("The " + field.name + " limit can only increase.")
		case 0:
			continue
		}
		if field.ceiling.IsZero() {
			return 0, nil, resizeConflict("No resource ceiling is configured for " + field.name + ".")
		}
		if field.target.Cmp(field.ceiling) > 0 {
			return 0, nil, resizeConflict("The requested " + field.name + " exceeds the configured ceiling of " + field.ceiling.String() + ".")
		}
		var canonical *resource.Quantity
		if field.name == "cpu" {
			canonical = resource.NewMilliQuantity(field.base.MilliValue(), resource.DecimalSI)
		} else {
			canonical = resource.NewQuantity(field.base.Value(), resource.BinarySI)
		}
		*field.before, *field.override = canonical.String(), field.target.String()
	}

	result := resizeResult(sess, nil)
	canonical := values.Canonical()
	result.Resources = &apiv1.ComputeResourceChoices{CPU: canonical.CPU, Memory: canonical.Memory, Tmp: canonical.Tmp}

	if previous == (v1alpha1.SessionComputeResources{}) {
		return http.StatusOK, result, nil
	}
	if sess.HomeResizePending() {
		return 0, nil, resizeConflict("Wait for the current HOME resize request to finish.")
	}

	before := sess.DeepCopy()
	record := v1alpha1.SessionResourceResize{
		Overrides: overrides, Previous: previous, HomeUID: homeUID, Caller: c.String(), At: metav1.NewTime(s.now().UTC()),
	}
	sess.Spec.ResourceResize = &record
	err = s.writeSessionResize(ctx, before, sess, client.FieldValidation(metav1.FieldValidationStrict))
	if err != nil {
		return 0, nil, err
	}
	if saved := sess.Spec.ResourceResize; saved == nil || saved.Overrides != overrides || saved.HomeUID != homeUID {
		return 0, nil, resizeConflict("The installed Session schema cannot record resource increases.")
	}
	s.Log.Info("session resources increased", "session", sess.Name, "uid", sess.UID, "previous", previous, "overrides", overrides, "caller", c.String())
	return http.StatusOK, result, nil
}
