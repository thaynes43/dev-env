package apiv1

const (
	// MaxSessionDepth is the ordinary dispatch limit (DESIGN-001 3.4).
	MaxSessionDepth = 2

	// SessionDispatchQuery opts a single Session GET into the dispatch view.
	SessionDispatchQuery = "dispatch"
	SessionDispatchV1    = "v1"
)

// SessionDispatch describes depth eligibility for starting a session. Each
// create is still subject to admission.
type SessionDispatch struct {
	Level            int  `json:"level"`
	MayStartSessions bool `json:"mayStartSessions"`
}
