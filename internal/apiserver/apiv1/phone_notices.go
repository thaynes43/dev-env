package apiv1

import (
	"regexp"
	"time"
)

// PortalPhoneAddedPath accepts a POST from the approval app. An empty 200
// acknowledges durable storage, including a retry of a retained ID.
const PortalPhoneAddedPath = "/v1/portal/approvals/phone-added"

const (
	PhoneNoticeMaxAge    = 10 * time.Minute
	PhoneNoticeClockSkew = time.Minute
)

// PhoneAddedRequest contains only the opaque enrollment ID and its UTC time.
type PhoneAddedRequest struct {
	ID      string `json:"id"`
	AddedAt string `json:"addedAt"` // RFC 3339, with Z or +00:00
}

var phoneNoticeID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidPhoneNoticeID(id string) bool { return phoneNoticeID.MatchString(id) }
