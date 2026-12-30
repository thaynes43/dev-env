package frontdoor

import (
	"context"
	"strings"

	"github.com/thaynes43/dev-env/internal/agentrun"
)

type duetDiagnosticKey struct{}

type duetDiagnostic func(backend string, err error)

func (h *handler) withDuetDiagnostics(ctx context.Context, bearer string) context.Context {
	audit := requestAudit(ctx)
	if audit == nil {
		return ctx
	}
	diagnostic := duetDiagnostic(func(backend string, err error) {
		operatorFile := h.operatorTokenFile
		if operatorFile == "" {
			operatorFile = agentrun.DefaultSessionTokenFile
		}
		detail := err.Error()
		for _, file := range []string{operatorFile, h.work.tokenFile} {
			if secret, err := readBearer(file); err == nil {
				detail = strings.ReplaceAll(detail, secret, "[redacted]")
			}
		}
		h.log.Printf("audit_id=%s backend=%s error=%q", audit.ID, backend, scrubDuet(detail, bearer))
	})
	ctx = context.WithValue(ctx, duetDiagnosticKey{}, diagnostic)
	return agentrun.WithOperatorDiagnostics(ctx, func(err error) { diagnostic("operator", err) })
}

func reportDuetTrackerError(ctx context.Context, err error) {
	if diagnostic, ok := ctx.Value(duetDiagnosticKey{}).(duetDiagnostic); ok {
		diagnostic("tracker", err)
	}
}
