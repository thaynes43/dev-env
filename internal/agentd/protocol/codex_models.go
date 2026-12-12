package protocol

// CodexCoordinatorModel and CodexCoordinatorEffort are the exact model and
// effort for the privileged, reserved-host coordinator thread.
const (
	CodexCoordinatorModel  = "gpt-6.1-sol"
	CodexCoordinatorEffort = "medium"
)

// CodexDriverModel and CodexDriverEffort are the bounded driver preset.
const (
	CodexDriverModel  = "gpt-6-astra"
	CodexDriverEffort = "max"
)

type codexModel struct {
	noMax, noUltra bool
	notAdopted     string
}

// codexModels is the admission table. Catalog membership alone does not grant
// admission. Keep an explicit reason for any catalog entry outside the policy.
var codexModels = map[string]codexModel{
	"gpt-6.2-sol":              {},
	"gpt-6.2-astra":            {},
	CodexDriverModel:           {},
	CodexCoordinatorModel:      {},
	"gpt-6.1-terra":            {},
	"gpt-6-sol":                {},
	"gpt-6-luna":               {noUltra: true},
	"gpt-5.6-sol":              {},
	"gpt-5.6-terra":            {},
	"gpt-5.6-luna":             {noUltra: true},
	"gpt-5.5":                  {noMax: true, noUltra: true},
	"codex-auto-review":        {notAdopted: "Codex internal auto-review model"},
	"gpt-daybreak-blue-latest": {notAdopted: "Upstream preview alias without a qualified exact launch ID"},
	"gpt-daybreak-red-latest":  {notAdopted: "Upstream preview alias without a qualified exact launch ID"},
}
