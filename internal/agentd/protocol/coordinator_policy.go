package protocol

import "errors"

// CoordinatorModelEffort checks the requested pair without applying defaults
// or resolving aliases. Caller and host authorization are separate checks.
func CoordinatorModelEffort(model, effort string) error {
	if (model == "gpt-6.1-sol" && effort == "medium") ||
		(model == "gpt-6.3-astra" && effort == "high") {
		return nil
	}
	return errors.New("requires gpt-6.1-sol with explicit medium effort or gpt-6.3-astra with explicit high effort")
}
