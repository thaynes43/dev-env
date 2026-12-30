package apiserver

import (
	"context"
	"crypto/hpke"
	"encoding/json"
	"errors"
	"net/http"

	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
)

type PortalApprovalPush struct {
	Key       hpke.PublicKey
	Principal approvalpush.Principal
	Namespace string
}

func (s *Server) portalApprovalPushRoute(r *http.Request) bool {
	return s.ApprovalPush != nil && s.Asks != nil &&
		r.Method == http.MethodPost && r.URL.Path == apiv1.PortalApprovalPushPath
}

func (s *Server) setPortalApprovalPush(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if c.kind != kindPortalReader {
		return 0, nil, forbidden("only the home portal may set approval notifications")
	}
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return 0, nil, badRequest("this route takes an exact path and no query")
	}
	var raw json.RawMessage
	if err := decodeJSON(w, r, apiv1.ApprovalPushBodyLimit, &raw, true); err != nil {
		return 0, nil, err
	}
	var fields map[string]json.RawMessage
	var body apiv1.ApprovalPushRequest
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 4 || fields["subscription"] == nil {
		return 0, nil, badRequest("invalid approval push settings")
	}
	if strict, err := kjson.UnmarshalStrict(raw, &body); err != nil || len(strict) != 0 || !body.Valid() {
		return 0, nil, badRequest("invalid approval push settings")
	}
	cfg := s.ApprovalPush
	if !cfg.Principal.Matches(body) ||
		(s.Policy.PortalApprovalsIssuer != "" && body.Issuer == s.Policy.PortalApprovalsIssuer) {
		return 0, nil, forbidden("this person may not set approval notifications")
	}
	store := approvalpush.Store{Reader: s.Live, Writer: s.Client, Namespace: cfg.Namespace}
	err := store.Save(ctx, cfg.Key, body)
	if errors.Is(err, approvalpush.ErrFull) {
		return 0, nil, conflict("at most three phones may receive approval notifications")
	}
	if err != nil {
		return 0, nil, unavailable("approval notification settings unavailable")
	}
	return http.StatusNoContent, nil, nil
}
