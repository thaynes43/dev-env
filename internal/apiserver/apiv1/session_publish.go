package apiv1

const (
	SessionPublishPattern = SessionsPath + "/{name}/publish"
	MaxPublishFiles       = 128
	MaxPublishPath        = 512
	MaxPublishData        = 2 << 20
	MaxPublishRequest     = 3 << 20
	MaxPublishTitle       = 256
	MaxPublishBody        = 16 << 10
	CodePublishRefused    = "PublishRefused"
	CodePublishDisabled   = "PublishDisabled"
	CodePublishUnknown    = "PublishUnknown"
)

func SessionPublishPath(name string) string {
	return SessionsPath + "/" + name + "/publish"
}

// PublishRequest describes the complete change relative to Base. Key identifies
// the exact intent, including the base, files and pull request text.
type PublishRequest struct {
	Base  string        `json:"base"`
	Files []PublishFile `json:"files"`
	Title string        `json:"title"`
	Body  string        `json:"body"`
	Key   string        `json:"key"`
}

type PublishFile struct {
	Path    string  `json:"path"`
	Mode    string  `json:"mode,omitempty"`
	Content *[]byte `json:"content,omitempty"`
	Delete  bool    `json:"delete,omitempty"`
}

type PublishResult struct {
	Head string `json:"head"`
	URL  string `json:"url"`
}

// PublishedPull reports the session's pull request and check runs for Head.
// Review comments are untrusted text from GitHub.
type PublishedPull struct {
	PublishResult
	State          string                   `json:"state"`
	Checks         []PublishedCheck         `json:"checks"`
	ReviewComments []PublishedReviewComment `json:"reviewComments"`
	Truncated      bool                     `json:"truncated,omitempty"`
}

type PublishedCheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type PublishedReviewComment struct {
	ID     int64  `json:"id"`
	Author string `json:"author"`
	Path   string `json:"path"`
	Line   int    `json:"line,omitempty"`
	Body   string `json:"body"`
}
