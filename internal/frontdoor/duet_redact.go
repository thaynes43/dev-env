package frontdoor

import (
	"encoding/json"
	"regexp"

	"github.com/thaynes43/dev-env/internal/credentialredact"
)

var otherCallerPattern = regexp.MustCompile(`(?i)meatball`)

func stripDuetZeroWidth(text string) string {
	return credentialredact.WithoutHiddenCharacters(text)
}

func scrubDuet(text, bearer string) string {
	return credentialredact.Scrub(text, bearer)
}

func safeDuetID(raw json.RawMessage, bearer string) bool {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return !otherCallerPattern.MatchString(stripDuetZeroWidth(id)) && scrubDuet(id, bearer) == id
	}
	return json.Unmarshal(raw, new(int64)) == nil
}
