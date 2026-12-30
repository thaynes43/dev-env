package frontdoor

const (
	meatball = "meatball"
	duet     = "claude-duet"
)

type callerConfig struct {
	name         string
	instructions string
	writeOrigin  string
	sessionLabel string
	sourcePrefix string
	tools        []map[string]any
}

var callers = map[string]callerConfig{
	meatball: {
		name: meatball, instructions: serverInstructions,
		writeOrigin: meatball, sessionLabel: meatball, sourcePrefix: meatball,
		tools: frontDoorTools,
	},
	duet: {
		name:         duet,
		instructions: "This server connects Claude Duet to the haynes-engineering tracker and to coordinators it starts. Search before creating a story. Respect holds. Grooming and ordering may edit an item with another owner. standing_authority returns the owner's standing instruction for Claude Duet. Use the name returned by parent_send to match the reply's inReplyTo. Session stop requests suspend and rescue. Check session_status for the result.",
		writeOrigin:  duet, sessionLabel: duet, sourcePrefix: duet,
	},
}

func (h *handler) callerSettings() callerConfig {
	if h.caller.name == "" {
		return callers[meatball]
	}
	return h.caller
}
