package portal

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
)

const (
	ApprovalAppManifest  = "/approval-app/manifest.webmanifest"
	ApprovalAppIcon      = "/approval-app/icon-192.png"
	ApprovalAppLargeIcon = "/approval-app/icon-512.png"
)

//go:embed approval_app.webmanifest
var approvalAppManifest []byte

const approvalPushStyle = `
#approval-notifications[hidden], #approval-notifications [hidden] { display: none; }
#approval-notifications .btn { min-height: 44px; }
#approval-notifications p { color: var(--muted); margin-top: 8px; }
#approval-notifications p:empty { margin: 0; }
`

//go:embed approval_push.js
var approvalPushScript string

func ApprovalAppAsset(path string) ([]byte, string) {
	switch path {
	case ApprovalAppManifest:
		return approvalAppManifest, "application/manifest+json"
	case ApprovalAppIcon:
		return PhoneApprovalAsset(PhoneIcon)
	case ApprovalAppLargeIcon:
		return PhoneApprovalAsset(PhoneLargeIcon)
	default:
		return nil, ""
	}
}

func approvalAppPolicy(policy string) string {
	return policy + "; img-src 'self'; manifest-src 'self'"
}

func approvalScriptHash(script string) string {
	digest := sha256.Sum256([]byte(script))
	return "'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
}
