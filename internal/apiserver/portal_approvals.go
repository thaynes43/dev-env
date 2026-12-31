package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	// PortalApprovalsNamespace is reserved for the approval app's pods.
	PortalApprovalsNamespace = "dev-env-approvals"
	portalApprovalsAccount   = "dev-env-v2-approvals"
	// PortalApprovalsServiceAccount is reserved for the approval app.
	PortalApprovalsServiceAccount = PortalApprovalsNamespace + "/" + portalApprovalsAccount
)

// ValidatePortalApprovalsCaller reserves the account even while it is disabled.
// When the app is enabled, the whole namespace is reserved. The startup
// CallerPolicy check and resolveCaller enforce that reservation for policy callers.
func ValidatePortalApprovalsCaller(p Policy) error {
	if callerClassOverlaps(p, PortalApprovalsNamespace, portalApprovalsAccount) {
		return errors.New("approval app service account overlaps another caller")
	}
	if p.PortalApprovalsIssuer != "" && (p.SessionNamespace == PortalApprovalsNamespace ||
		inPortalApprovalsNamespace(p.Human) || slices.ContainsFunc(p.Clients, inPortalApprovalsNamespace) ||
		slices.ContainsFunc(p.Coordinators, func(host CoordinatorHost) bool {
			return inPortalApprovalsNamespace(host.ServiceAccount)
		})) {
		return fmt.Errorf("approval app namespace %s overlaps another caller", PortalApprovalsNamespace)
	}
	return nil
}

func inPortalApprovalsNamespace(ref string) bool {
	return strings.HasPrefix(ref, PortalApprovalsNamespace+"/")
}

// ValidatePortalApprovalsCallerPolicies checks the live policies before the
// operator starts with approvals enabled. The schema permits summoning
// accounts in this namespace, so resolveCaller also refuses them at runtime.
func ValidatePortalApprovalsCallerPolicies(ctx context.Context, live client.Reader) error {
	var policies v1alpha1.CallerPolicyList
	if err := live.List(ctx, &policies, client.InNamespace(callerPolicyNamespace)); err != nil {
		return fmt.Errorf("check approval app namespace against CallerPolicies: %w", err)
	}
	for _, p := range policies.Items {
		if inPortalApprovalsNamespace(p.Spec.ServiceAccount) ||
			(p.Spec.Summon != nil && inPortalApprovalsNamespace(p.Spec.Summon.ServiceAccount)) {
			return fmt.Errorf("CallerPolicy %s/%s names an account in the approval app namespace %s", p.Namespace, p.Name, PortalApprovalsNamespace)
		}
	}
	return nil
}

func (s *Server) resolvePortalApprovals(ctx context.Context, id Identity) (*caller, error) {
	pod, err := s.portalCallerPod(ctx, id, PortalApprovalsNamespace, portalApprovalsAccount, "approval app", "approval app")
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
		if s.Asks != nil && r.URL.Path == apiv1.PortalPhoneAddedPath &&
			(err != nil || id.serviceAccountRef() != PortalApprovalsServiceAccount) {
			writeError(w, forbidden("only the approval app may report a new phone"))
			return
		}
		if err == nil && id.serviceAccountRef() == PortalApprovalsServiceAccount {
			_, pattern := mux.Handler(r)
			if s.Asks == nil || !portalApprovalsRoute(r, pattern) {
				writeError(w, forbidden("the approval app may only list open asks, read an ask, answer an ask, and report a new phone"))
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
	case apiv1.PortalPhoneAddedPath:
		return r.Method == http.MethodPost
	default:
		return false
	}
}
