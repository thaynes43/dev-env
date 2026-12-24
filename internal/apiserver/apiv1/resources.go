package apiv1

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
