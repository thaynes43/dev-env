package protocol

import (
	"fmt"
	"slices"
	"strings"
)

var coordinatorModels = []string{"gpt-6.1-sol", "gpt-6.3-astra"}

// ADR-035 offers the efforts accepted by the current native thread wrapper.
var coordinatorOfferedEfforts = []string{"low", "medium", "high", "xhigh", "max"}

var coordinatorEffortExclusions = map[string][]string{
	// Keep Sol's established pair until other efforts are qualified for this route.
	"gpt-6.1-sol": {"low", "high", "xhigh", "max"},
}

// CoordinatorModelEffort checks the requested pair without applying defaults
// or resolving aliases. Caller and host authorization are separate checks.
//
//nolint:staticcheck // ST1005: every gate displays the diagnostic verbatim as a complete sentence.
func CoordinatorModelEffort(model, effort string) error {
	// Bound the quoted input so even malformed selectors fit the launch result.
	const request = "The coordinator request for model %.256q with effort %.256q"
	if !slices.Contains(coordinatorModels, model) {
		return fmt.Errorf(request+" requires an allowed model (%s).", model, effort, strings.Join(coordinatorModels, ", "))
	}
	var allowed []string
	for _, offered := range coordinatorOfferedEfforts {
		if offered == "" || slices.Contains(coordinatorEffortExclusions[model], offered) || ValidateCodexEffort(model, offered) != nil {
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
