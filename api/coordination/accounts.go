// Package coordination holds wire values shared by the CRD and API types.
package coordination

const (
	MeatballServiceAccount = "dev-env-system/dev-env-meatball"
	DuetServiceAccount     = "dev-env-system/dev-env-claude-duet"
)

// IsParentCallerAccount reports whether the account can be a parent-note party.
func IsParentCallerAccount(account string) bool {
	return account == MeatballServiceAccount || account == DuetServiceAccount
}
