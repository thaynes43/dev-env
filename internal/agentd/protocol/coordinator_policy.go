package protocol

import (
	"errors"
	"slices"
)

// coordinatorEfforts lists the explicit pairs for the named workbench route.
var coordinatorEfforts = map[string][]string{
	"gpt-6.1-sol": {"medium"},
}

// CoordinatorModelEffort checks the requested pair without applying defaults
// or resolving aliases. Caller and host authorization are separate checks.
func CoordinatorModelEffort(model, effort string) error {
	if slices.Contains(coordinatorEfforts[model], effort) {
		return nil
	}
	return errors.New("requires gpt-6.1-sol with medium effort")
}
