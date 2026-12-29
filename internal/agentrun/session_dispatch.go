package agentrun

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const allowNoWorkersFlag = "allow-no-workers"

// leadPreflight checks the depth of a proposed lead's own worker. A caller
// that cannot create at its next level still gets the normal server refusal.
func (a *app) leadPreflight(ctx context.Context, c *conn) (int, string, error) {
	if !c.sessionPod {
		return 0, "", nil
	}
	// As in report, HOSTNAME is the pod and session name. The connection
	// uses this pod's token. The preflight never grants creation rights.
	name := a.env.Getenv("HOSTNAME")
	if !projectName.MatchString(name) {
		return 0, "", fail(ExitFailed, "could not check the new session's level without this session pod's name")
	}
	self, err := a.readSessionDispatch(ctx, c, name)
	if err != nil {
		return 0, "", err
	}
	dispatch := self.Dispatch
	if dispatch == nil {
		// Older operators already expose the label on the self raise read.
		// That view cannot tell whether dispatch raises are enabled.
		var info apiv1.RaiseStatus
		if _, err := a.call(ctx, c, http.MethodGet, apiv1.SessionRaisePath(name), nil, nil, &info); err != nil {
			return 0, "", err
		}
		if info.Name != name || (self.UID != "" && info.UID != self.UID) {
			return 0, "", fail(ExitFailed, "the operator did not return this session's level")
		}
		depth, err := strconv.Atoi(info.Depth)
		if err != nil || depth < 0 {
			depth = 0 // the operator treats an absent or invalid label as level zero
		}
		dispatch = &apiv1.SessionDispatch{Level: depth, MayStartSessions: depth < apiv1.MaxSessionDepth && self.Caller == ""}
	}
	level := dispatch.Level + 1
	workerLevel := level + 1
	if dispatch.MayStartSessions && workerLevel > apiv1.MaxSessionDepth {
		return level, fmt.Sprintf("The new session will be at level %d and will not be able to start workers, so pass --%s to create it anyway.", level, allowNoWorkersFlag), nil
	}
	return level, "", nil
}

func (a *app) readSessionDispatch(ctx context.Context, c *conn, name string) (apiv1.Session, error) {
	var self apiv1.Session
	query := url.Values{apiv1.SessionDispatchQuery: {apiv1.SessionDispatchV1}}
	if _, err := a.call(ctx, c, http.MethodGet, apiv1.SessionPath(name), query, nil, &self); err != nil {
		return apiv1.Session{}, err
	}
	if self.Name != name {
		return apiv1.Session{}, fail(ExitFailed, "the operator did not return this session's details")
	}
	return self, nil
}
