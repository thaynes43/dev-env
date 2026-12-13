package protocol

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ADR-035 requires an explicit effort choice on the coordinator route.
var coordinatorAllowedEfforts = map[string][]string{
	// Keep Sol's established pair until other efforts are qualified for this route.
	"gpt-6.1-sol":   {"medium"},
	"gpt-6.3-astra": {"low", "medium", "high", "xhigh", "max"},
}

// CoordinatorModelEffort checks the requested pair without applying defaults
// or resolving aliases. Caller and host authorization are separate checks.
func CoordinatorModelEffort(model, effort string) error {
	return coordinatorModelEffort(model, effort, coordinatorAllowedEfforts)
}

//nolint:staticcheck // ST1005: every gate displays the diagnostic verbatim as a complete sentence.
func coordinatorModelEffort(model, effort string, allowedEfforts map[string][]string) error {
	// Bound the quoted input so even malformed selectors fit the launch result.
	const request = "The coordinator request for model %.256q with effort %.256q"
	offeredEfforts, ok := allowedEfforts[model]
	if !ok {
		models := slices.Sorted(maps.Keys(allowedEfforts))
		return fmt.Errorf(request+" requires an allowed model (%s).", model, effort, strings.Join(models, ", "))
	}
	var allowed []string
	for _, offered := range offeredEfforts {
		if offered == "" || ValidateCodexEffort(model, offered) != nil {
			continue
		}
		if offered == effort {
			return nil
		}
		allowed = append(allowed, offered)
	}
	if len(allowed) == 0 {
		return fmt.Errorf(request+" cannot launch because this model has no allowed efforts.", model, effort)
	}
	return fmt.Errorf(request+" requires an explicit allowed effort (%s).", model, effort, strings.Join(allowed, ", "))
}
