package apiv1

// A strict Kubernetes schema refusal proves the requested create did not run.
const (
	ReasonResourceSchemaUnsupported  = "resource_schema_unsupported"
	ResourceSchemaUnsupportedMessage = "The installed Session schema does not support resource choices."
)

// ResourceChoices is the create wire payload. The operator normalizes it
// before persisting the Kubernetes resource record.
type ResourceChoices struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
	Tmp    string `json:"tmp,omitempty"`
	Home   string `json:"home,omitempty"`
}

// RequestedResources describes the next regular pod and the requested HOME.
type RequestedResources struct {
	Preset        string `json:"preset"`
	CPURequest    string `json:"cpuRequest"`
	CPULimit      string `json:"cpuLimit"`
	MemoryRequest string `json:"memoryRequest"`
	MemoryLimit   string `json:"memoryLimit"`
	TmpLimit      string `json:"tmpLimit"`
	HomeRequest   string `json:"homeRequest,omitempty"`
}
