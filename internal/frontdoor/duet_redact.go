package frontdoor

import (
	"encoding/json"
	"regexp"
)

var otherCallerPattern = regexp.MustCompile(`(?i)meatball`)

// Match the credential shapes that can appear in tracker text and diagnostics.
// Replace the complete authorization value and any private-key block first.
var duetCredentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`(?i)\bBearer[ \t]+[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,})`),
	regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`),
}

func scrubDuet(text, bearer string) string {
	text = scrub(text, bearer)
	for _, pattern := range duetCredentialPatterns {
		text = pattern.ReplaceAllString(text, "[redacted]")
	}
	return text
}

func safeDuetID(raw json.RawMessage, bearer string) bool {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return !otherCallerPattern.MatchString(id) && scrubDuet(id, bearer) == id
	}
	return json.Unmarshal(raw, new(int64)) == nil
}
