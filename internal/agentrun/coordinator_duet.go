package agentrun

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

//go:embed coordinator_duet_brief.txt
var duetCoordinatorBriefTemplate string

const duetPublishInstruction = "This profile has no push credential, merge right or kubectl access. Use agent-run publish to deliver your branch and pull request. Leave the pull request open and ready for review."

// ExecuteDuetCoordinatorStart checks the item after the session lookup and
// immediately before any create. The coordinator claims it with the same lock.
func ExecuteDuetCoordinatorStart(ctx context.Context, door SessionDoor, in CoordinatorStartInput, check func(context.Context) (int64, error)) (CoordinatorOutcome, error) {
	req, err := prepareCoordinatorStart(in, true)
	if err != nil {
		return CoordinatorOutcome{}, err
	}
	if check == nil {
		return CoordinatorOutcome{}, errors.New("coordinator start requires a tracker check")
	}
	return executeCoordinatorStart(ctx, door, in.Item, req, func(ctx context.Context, req *apiv1.CreateSessionRequest) error {
		lock, err := check(ctx)
		if err != nil {
			return err
		}
		if lock < 0 {
			return errors.New("coordinator start requires a valid tracker lock")
		}
		req.Prompt = fmt.Sprintf(duetCoordinatorBriefTemplate, strconv.FormatInt(in.Item, 10), strconv.Itoa(in.Hours),
			strconv.Itoa(in.Workers), duetPublishInstruction, strconv.FormatInt(lock, 10))
		return nil
	})
}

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
