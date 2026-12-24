package apiv1

const (
	LaunchPreflightPath    = "/v1/launch-preflight"
	LaunchPreflightVersion = "launch-preflight.v1"
	PreflightReady         = "ready"
	PreflightNotReady      = "not ready"
	PreflightUnknown       = "unknown"
	PreflightInfo          = "info"
	PreflightNotApplicable = "not applicable"
)

type PreflightFact struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// LaunchPreflight is confined to the dedicated GET route. The template image
// is for new sessions. A thread needs the image of its own running host.
type LaunchPreflight struct {
	Version            string              `json:"version"`
	OperatorVersion    string              `json:"operatorVersion"`
	OperatorCommit     string              `json:"operatorCommit"`
	TemplateRevision   string              `json:"templateRevision,omitempty"`
	AgentImage         string              `json:"agentImage,omitempty"`
	HostUID            string              `json:"hostUID,omitempty"`
	HostImage          string              `json:"hostImage,omitempty"`
	CallerSession      string              `json:"callerSession,omitempty"`
	Model              PreflightFact       `json:"model"`
	Project            PreflightFact       `json:"project"`
	Profile            PreflightFact       `json:"profile"`
	Host               PreflightFact       `json:"host"`
	ResourceCheck      *PreflightFact      `json:"resourceCheck,omitempty"`
	RequestedResources *RequestedResources `json:"requestedResources,omitempty"`
}
