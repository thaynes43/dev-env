package frontdoor

import (
	"encoding/json"
	"regexp"

	"strings"
	"unicode"
)

var otherCallerPattern = regexp.MustCompile(`(?i)meatball`)

// Match the credential shapes that can appear in tracker text and diagnostics.
// Replace the complete authorization value and any private-key block first.
var duetCredentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`opapi-[0-9A-Za-z]{16,}`),
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`),
	regexp.MustCompile(`\beyJ(?:[A-Za-z0-9_-]|[\r\n]|\\[rn])+\.(?:[A-Za-z0-9_-]|[\r\n]|\\[rn])+\.(?:[A-Za-z0-9_-]|[\r\n]|\\[rn])*`),
	regexp.MustCompile(`(?i)\bBearer(?:[ \t]+|%20)+[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`(?i)\bBasic[ \t]+[A-Za-z0-9+/=]{8,}`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,})`),
	regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`(?i)\b(?:xox[abprs]-[a-z0-9-]+|AGE-SECRET-KEY-1[a-z0-9]+|PVEAPIToken=[^\s"'<>]+|ops_[a-z0-9_-]+)`),
}

func stripDuetZeroWidth(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || r == '\u034f' || r == '\u180b' || r == '\u180c' || r == '\u180d' || r >= '\ufe00' && r <= '\ufe0f' {
			return -1
		}
		return r
	}, text)
}

func scrubDuet(text string, exact ...string) string {
	for _, secret := range exact {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	normalized := stripDuetZeroWidth(text)
	redacted := normalized
	for _, secret := range exact {
		if secret != "" {
			redacted = strings.ReplaceAll(redacted, secret, "[redacted]")
		}
	}
	for _, pattern := range duetCredentialPatterns {
		redacted = pattern.ReplaceAllString(redacted, "[redacted]")
	}
	if redacted == normalized {
		return text
	}
	return redacted
}

func safeDuetID(raw json.RawMessage, bearer string) bool {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return !otherCallerPattern.MatchString(stripDuetZeroWidth(id)) && scrubDuet(id, bearer) == id
	}
	return json.Unmarshal(raw, new(int64)) == nil
}
