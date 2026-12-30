package frontdoor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"time"
)

type auditEntry struct {
	ID            string    `json:"audit_id"`
	Time          time.Time `json:"time"`
	Caller        string    `json:"caller"`
	SubjectSHA256 string    `json:"subject_sha256,omitempty"`
	TokenIDSHA256 string    `json:"token_id_sha256,omitempty"`
	Tool          string    `json:"tool,omitempty"`
	Item          int64     `json:"item,omitempty"`
	Session       string    `json:"session,omitempty"`
	Outcome       string    `json:"outcome"`
	DurationMS    int64     `json:"duration_ms"`
	CFRay         string    `json:"cf_ray,omitempty"`
}

type auditKey struct{}

var rayPattern = regexp.MustCompile(`^(?:[0-9a-fA-F]{16})(?:-[A-Z]{3})?$`)

func (a *auditEntry) log(logger *log.Logger, r *http.Request) {
	a.DurationMS = time.Since(a.Time).Milliseconds()
	values := r.Header.Values("Cf-Ray")
	if len(values) == 1 && rayPattern.MatchString(values[0]) {
		a.CFRay = values[0]
	}
	if raw, err := json.Marshal(a); err == nil {
		logger.Print(string(raw))
	}
}

func requestAudit(ctx context.Context) *auditEntry {
	a, _ := ctx.Value(auditKey{}).(*auditEntry)
	return a
}

func auditOutcome(ctx context.Context, outcome string) {
	if a := requestAudit(ctx); a != nil {
		a.Outcome = outcome
	}
}

func auditSession(ctx context.Context, session string) {
	if a := requestAudit(ctx); a != nil && sessionNamePattern.MatchString(session) && !otherCallerPattern.MatchString(session) {
		a.Session = session
	}
}

func hashAuditID(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}
