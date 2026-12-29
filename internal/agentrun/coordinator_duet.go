package agentrun

import (
	"context"
	_ "embed"
	"net/http"
	"net/url"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

//go:embed coordinator_duet_brief.txt
var duetCoordinatorBriefTemplate string

const duetPublishInstruction = "This profile has no push credential, merge right or kubectl access. Use agent-run publish to deliver your branch and pull request. Leave the pull request open and ready for review."

// SuspendCoordinator requests a suspend once. The returned session is an
// acknowledgement from the operator, not a completed rescue.
func (o *Operator) SuspendCoordinator(ctx context.Context, name string) error {
	if !projectName.MatchString(name) {
		return usageError("coordinator suspend takes one valid session name")
	}
	transport := *o.conn.http
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	one := *o.conn
	one.http, one.rejectOversizeResponse = &transport, true
	var session apiv1.Session
	status, err := o.app.callOnce(ctx, &one, http.MethodPost, apiv1.SessionSuspendPath(url.PathEscape(name)), nil, &session)
	if err != nil {
		return parentOperatorError(status, err)
	}
	if (status != http.StatusAccepted && status != http.StatusOK) || session.Name != name {
		return fail(ExitUnconfirmed, "the operator did not confirm the suspend request")
	}
	return nil
}
