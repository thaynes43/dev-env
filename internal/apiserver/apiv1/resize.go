package apiv1

const (
	// Only clients opting into the resize view receive its additional fields.
	SessionResizeQuery = "resize"
	SessionResizeV1    = "v1"
)

func SessionResizePath(name string) string { return SessionPath(name) + "/resize" }

// ResizeSessionRequest selects one grow-only operation.
type ResizeSessionRequest struct {
	Size      string                  `json:"size,omitempty"`
	Home      string                  `json:"home,omitempty"`
	Resources *ComputeResourceChoices `json:"resources,omitempty"`
}

type ComputeResourceChoices struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
	Tmp    string `json:"tmp,omitempty"`
}

func (r ResizeSessionRequest) OperationCount() int {
	var count int
	if r.Size != "" {
		count++
	}
	if r.Home != "" {
		count++
	}
	if r.Resources != nil {
		count++
	}
	return count
}

type ResizeSessionResult struct {
	Name       string                  `json:"name"`
	SessionUID string                  `json:"sessionUID"`
	Size       string                  `json:"size"`
	Home       *HomeResize             `json:"home,omitempty"`
	Resources  *ComputeResourceChoices `json:"resources,omitempty"`
}

type HomeResize struct {
	Storage string `json:"storage"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
}

// HomeClaimResources reports the request and the provisioner's capacity from
// the owned claim. Empty measurements mean the claim has no evidence.
type HomeClaimResources struct {
	Request           string   `json:"request,omitempty"`
	Capacity          string   `json:"capacity,omitempty"`
	ResizeErrors      []string `json:"resizeErrors,omitempty"`
	UnavailableReason string   `json:"unavailableReason,omitempty"`
}
