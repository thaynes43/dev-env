package protocol

// CodexDriverModel and CodexDriverEffort are the bounded driver preset.
const (
	CodexDriverModel  = "gpt-6-astra"
	CodexDriverEffort = "max"
)

type codexModel struct {
	noMax, noUltra bool
	notAdopted     string
	qualifiedSince string // first pin expected to include this exact ID
}

// codexModels is the admission table. Catalog membership alone does not grant
// admission. Keep an explicit reason for any catalog entry outside the policy.
var codexModels = map[string]codexModel{
	"gpt-6.3-astra":            {qualifiedSince: "0.177.3"},
	"gpt-6.2-sol":              {qualifiedSince: "0.169.1"},
	"gpt-6.2-astra":            {qualifiedSince: "0.169.1"},
	CodexDriverModel:           {qualifiedSince: "0.160.1"},
	"gpt-6.1-sol":              {qualifiedSince: "0.160.1"},
	"gpt-6.1-terra":            {qualifiedSince: "0.169.1"},
	"gpt-6-sol":                {qualifiedSince: "0.160.1"},
	"gpt-6-luna":               {qualifiedSince: "0.160.1", noUltra: true},
	"gpt-5.6-sol":              {qualifiedSince: "0.160.1"},
	"gpt-5.6-terra":            {qualifiedSince: "0.160.1"},
	"gpt-5.6-luna":             {qualifiedSince: "0.160.1", noUltra: true},
	"gpt-5.5":                  {qualifiedSince: "0.160.1", noMax: true, noUltra: true},
	"codex-auto-review":        {notAdopted: "Codex internal auto-review model"},
	"gpt-daybreak-blue-latest": {notAdopted: "Upstream preview alias without a qualified exact launch ID"},
	"gpt-daybreak-red-latest":  {notAdopted: "Upstream preview alias without a qualified exact launch ID"},
}
