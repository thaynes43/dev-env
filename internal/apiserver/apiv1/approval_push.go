package apiv1

import (
	"crypto/ecdh"
	"encoding/base64"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	PortalApprovalPushPath = "/v1/portal/approval-push"
	ApprovalPushBodyLimit  = 8192
	ApprovalPushHost       = "web.push.apple.com"
)

// ApprovalPushRequest carries a per-installation ID and a server-supplied actor.
// A nil subscription removes that installation's slot.
type ApprovalPushRequest struct {
	PhoneID      string                    `json:"phoneId"`
	Issuer       string                    `json:"issuer"`
	Subject      string                    `json:"subject"`
	Subscription *ApprovalPushSubscription `json:"subscription"`
}

type ApprovalPushSubscription struct {
	Endpoint string `json:"endpoint"`
	P256DH   string `json:"p256dh"`
	Auth     string `json:"auth"`
}

func (ApprovalPushSubscription) String() string     { return "[redacted push subscription]" }
func (v ApprovalPushSubscription) GoString() string { return v.String() }
func (ApprovalPushRequest) String() string          { return "[redacted push request]" }
func (v ApprovalPushRequest) GoString() string      { return v.String() }

func DecodePushBase64(value string) ([]byte, bool) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return raw, err == nil && base64.RawURLEncoding.EncodeToString(raw) == value
}

func ValidPushPhoneID(id string) bool {
	if len(id) != 22 {
		return false
	}
	raw, ok := DecodePushBase64(id)
	return ok && len(raw) == 16
}

func ValidPushPrincipal(issuer, subject string) bool {
	for _, value := range []struct {
		text string
		max  int
	}{{issuer, AskActorIssuerMaxRunes}, {subject, AskActorSubjectMaxRunes}} {
		if value.text == "" || strings.TrimSpace(value.text) != value.text ||
			!utf8.ValidString(value.text) || utf8.RuneCountInString(value.text) > value.max ||
			strings.ContainsFunc(value.text, unicode.IsControl) {
			return false
		}
	}
	u, err := url.Parse(issuer)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		!u.ForceQuery && u.RawQuery == "" && !strings.Contains(issuer, "#")
}

func PushPublicKey(encoded string) (*ecdh.PublicKey, bool) {
	if len(encoded) != 87 {
		return nil, false
	}
	raw, ok := DecodePushBase64(encoded)
	if !ok {
		return nil, false
	}
	key, err := ecdh.P256().NewPublicKey(raw)
	return key, err == nil
}

func (s ApprovalPushSubscription) Keys() (*ecdh.PublicKey, []byte, bool) {
	key, ok := PushPublicKey(s.P256DH)
	if !ok || len(s.Auth) != 22 {
		return nil, nil, false
	}
	auth, ok := DecodePushBase64(s.Auth)
	return key, auth, ok && len(auth) == 16
}

func (s ApprovalPushSubscription) Valid() bool {
	if s.Endpoint == "" || len(s.Endpoint) > 2048 || strings.Contains(s.Endpoint, "#") ||
		strings.ContainsAny(s.Endpoint, "\r\n\t ") {
		return false
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		(u.Host != ApprovalPushHost && u.Host != ApprovalPushHost+":443") ||
		u.Path == "" || u.Path == "/" {
		return false
	}
	_, _, ok := s.Keys()
	return ok
}

func (r ApprovalPushRequest) Valid() bool {
	return ValidPushPhoneID(r.PhoneID) && ValidPushPrincipal(r.Issuer, r.Subject) &&
		(r.Subscription == nil || r.Subscription.Valid())
}
