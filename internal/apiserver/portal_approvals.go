package apiserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/asks"
)

const (
	portalApprovalsAccount = "dev-env-v2-approvals"
	// PortalApprovalsServiceAccount is reserved for the approval app.
	PortalApprovalsServiceAccount = asks.Namespace + "/" + portalApprovalsAccount
)

// ValidatePortalApprovalsCaller reserves the account even while it is disabled.
// The CallerPolicy schema excludes dev-agents from summoning accounts, and the
// named coordinator prefix and fixed Meatball and portal accounts are distinct.
func ValidatePortalApprovalsCaller(p Policy) error {
	if callerClassOverlaps(p, asks.Namespace, portalApprovalsAccount) {
		return errors.New("approval app service account overlaps another caller")
	}
	return nil
}

func (s *Server) resolvePortalApprovals(ctx context.Context, id Identity) (*caller, error) {
	pod, err := s.portalCallerPod(ctx, id, asks.Namespace, portalApprovalsAccount, "approval app", "approval app")
	if err != nil {
		return nil, err
	}
	return &caller{kind: kindPortalApprovals, identity: id, parent: PortalApprovalsServiceAccount, pod: pod}, nil
}

// fencePortalApprovals checks the route before the mux can dispatch, redirect,
// or return an error on a route outside the list. Other callers continue
// through the usual dispatch with the same request's authentication result.
func (s *Server) fencePortalApprovals(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := s.authenticateRequest(r)
		if err == nil && id.serviceAccountRef() == PortalApprovalsServiceAccount {
			_, pattern := mux.Handler(r)
			if s.Asks == nil || !portalApprovalsRoute(r, pattern) {
				writeError(w, forbidden("the approval app may only list open asks, read an ask, and answer an ask"))
				return
			}
		}
		review := requestAuthentication{identity: id, err: err}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestAuthenticationKey{}, review)))
	})
}

func portalApprovalsRoute(r *http.Request, pattern string) bool {
	if r.URL.Path != path.Clean(r.URL.Path) || r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	switch pattern {
	case apiv1.PortalAsksPath:
		query, err := url.ParseQuery(r.URL.RawQuery)
		state := query[apiv1.AskQueryState]
		return r.Method == http.MethodGet && err == nil && len(state) == 1 && state[0] == apiv1.AskStateFilterOpen
	case apiv1.PortalAsksPath + "/{id}":
		return r.Method == http.MethodGet
	case apiv1.PortalAsksPath + "/{id}" + apiv1.AskAnswerSuffix:
		return r.Method == http.MethodPost
	default:
		return false
	}
}
