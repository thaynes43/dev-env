package apiv1

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ThreadTitleMaxRunes is the platform cap. Codex rust-v0.177.3 trims names
// and refuses an empty one, but has no length limit of its own.
const ThreadTitleMaxRunes = 80

const ThreadTitleRule = "use 1 to 80 Unicode characters after trimming, with only ordinary spaces and no control or format characters, line or paragraph separators, or characters above U+FFFF"

// NormalizeThreadTitle validates before trimming so disallowed characters
// at the start or end are refused too.
func NormalizeThreadTitle(s string) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	for _, r := range s {
		if r > 0xffff || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) ||
			(r != ' ' && unicode.Is(unicode.Zs, r)) {
			return "", false
		}
	}
	s = strings.TrimSpace(s)
	return s, s != "" && utf8.RuneCountInString(s) <= ThreadTitleMaxRunes
}

// SessionThreadTitlePath is the metadata-only PUT for one exact native ID.
func SessionThreadTitlePath(host, id string) string {
	return SessionThreadsPath(host) + "/" + id + "/title"
}

type ThreadTitleRequest struct {
	Coordinator bool   `json:"coordinator,omitempty"`
	Title       string `json:"title"`
}

// ThreadTitleResult is the receipt from agentd and the operator. Title is
// present only after provider read-back. Code is empty on success.
type ThreadTitleResult struct {
	Host     string `json:"host"`
	ThreadID string `json:"threadId"`
	Title    string `json:"title,omitempty"`
	Code     string `json:"code,omitempty"`
}

func (r ThreadTitleResult) Exit() int {
	switch r.Code {
	case "":
		return 0
	case "title_unconfirmed":
		return 6
	default:
		return 1
	}
}

func (r ThreadTitleResult) Matches(host, id, title string) bool {
	if r.Host != host || r.ThreadID != id {
		return false
	}
	if r.Code == "" {
		return r.Title == title
	}
	return threadLaunchToken.MatchString(r.Code) && r.Title == ""
}
