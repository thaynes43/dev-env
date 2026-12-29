package frontdoor

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

func (h *handler) serveDuet(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	audit := &auditEntry{ID: newSession(), Time: now.UTC(), Caller: duet, Outcome: "internal_error"}
	defer audit.log(h.auditLog, r)
	state, err := tokenfile.Read(h.enabledFile, 5)
	if err != nil || (string(state) != "true" && string(state) != "true\n") {
		audit.Outcome = "disabled"
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	switch r.URL.EscapedPath() {
	case metadataPath:
		if r.Method == http.MethodGet {
			audit.Outcome = "metadata"
			h.oauth.writeMetadata(w)
			return
		}
	case mcpPath:
		h.serveDuetMCP(w, r, audit, now)
		return
	}
	audit.Outcome = "not_found"
	w.WriteHeader(http.StatusNotFound)
}

func (h *handler) serveDuetMCP(w http.ResponseWriter, r *http.Request, audit *auditEntry, now time.Time) {
	if !h.oauth.allowsAddress(r) || !h.oauth.allowsOrigin(r) {
		audit.Outcome = "forbidden"
		w.WriteHeader(http.StatusForbidden)
		return
	}
	bearer, claims := h.oauth.authenticate(r, now)
	if claims == nil {
		audit.Outcome = "unauthorized"
		w.Header().Set("WWW-Authenticate", h.oauth.challenge(len(r.Header.Values(bearerHeader)) > 0))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	audit.SubjectSHA256 = hashAuditID(claims.Subject)
	audit.TokenIDSHA256 = hashAuditID(claims.ID)
	versions := r.Header.Values("Mcp-Protocol-Version")
	if len(versions) > 1 || (len(versions) == 1 && !supportedDuetProtocol(versions[0])) {
		audit.Outcome = "invalid_protocol"
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodPost {
		audit.Outcome = "method_not_allowed"
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), auditKey{}, audit))
	h.post(w, r, bearer)
}

func supportedDuetProtocol(version string) bool {
	switch version {
	case "2025-03-26", "2025-06-18", "2025-11-25":
		return true
	default:
		return false
	}
}

func negotiateDuet(params json.RawMessage) string {
	var requested struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(params, &requested) == nil && supportedDuetProtocol(requested.ProtocolVersion) {
		return requested.ProtocolVersion
	}
	return "2025-11-25"
}
