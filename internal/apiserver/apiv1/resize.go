package apiv1

const (
	// Only clients opting into the resize view receive its additional fields.
	SessionResizeQuery = "resize"
	SessionResizeV1    = "v1"
)

func SessionResizePath(name string) string { return SessionPath(name) + "/resize" }

// ResizeSessionRequest selects one of the two grow-only operations.
type ResizeSessionRequest struct {
	Size string `json:"size,omitempty"`
	Home string `json:"home,omitempty"`
}

type ResizeSessionResult struct {
	Name       string      `json:"name"`
	SessionUID string      `json:"sessionUID"`
	Size       string      `json:"size"`
	Home       *HomeResize `json:"home,omitempty"`
}

type HomeResize struct {
	Storage string `json:"storage"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
}
