package agentrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func threadNoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (a *app) threadTitle(ctx context.Context, args []string) error {
	cmd := newCommand("thread", outputJSON)
	var req apiv1.ThreadTitleRequest
	cmd.fs.StringVar(&req.Title, "title", "", "")
	cmd.fs.BoolVar(&req.Coordinator, "coordinator", false, "")
	pos, err := cmd.parse(a, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 || !projectName.MatchString(pos[0]) || !apiv1.ValidThreadID(pos[1]) ||
		(cmd.c.output != "" && cmd.c.output != outputJSON) {
		return usageError("thread title takes a host and an exact native thread ID")
	}
	title, valid := apiv1.NormalizeThreadTitle(req.Title)
	if !valid {
		return usageError("--title: %s", apiv1.ThreadTitleRule)
	}
	req.Title = title
	host, id := pos[0], pos[1]
	ctx, cancel := context.WithTimeout(ctx, threadStatusBound)
	defer cancel()
	var result apiv1.ThreadTitleResult
	if req.Coordinator || a.inSessionPod() && !a.inWorkbenchPod() {
		result, err = a.threadTitleViaAPI(ctx, cmd, host, id, req)
	} else {
		result, err = a.threadTitleOnHost(ctx, cmd, host, id, title)
	}
	if err != nil {
		return err
	}
	switch result.Code {
	case "route_unsupported":
		_, _ = fmt.Fprintln(a.env.Stderr, "agent-run: thread title requires support in the target agentd and, for the API route, the operator.")
	case "title_unconfirmed":
		_, _ = fmt.Fprintln(a.env.Stderr, "agent-run: the title write is unconfirmed. Check the provider title for this ID with thread status.")
	case "title_duplicate":
		_, _ = fmt.Fprintln(a.env.Stderr, "agent-run: another thread on this host already uses that title.")
	}
	if err := json.NewEncoder(a.env.Stdout).Encode(result); err != nil {
		return fail(ExitFailed, "thread title output unavailable")
	}
	return &exitError{code: result.Exit()}
}

func (a *app) threadTitleOnHost(ctx context.Context, cmd *command, host, id, title string) (apiv1.ThreadTitleResult, error) {
	result := apiv1.ThreadTitleResult{Host: host, ThreadID: id}
	argv, s, err := a.sessionExecTarget(ctx, cmd, "thread title", host)
	if err != nil {
		return result, err
	}
	switch {
	case s.Agent != "codex" || s.Mode != "remote":
		result.Code = "not_codex_host"
	case s.Phase != "Running" || s.Reaping || s.OperatingMode == "Suspended":
		result.Code = "host_not_running"
	case s.UID == "" || s.Name != host:
		result.Code = "thread_target_changed"
	case a.env.RunCapture == nil:
		result.Code = "exec_failed"
	}
	if result.Code != "" {
		return result, nil
	}
	argv = append(argv, "--", "agentd", "ctl", "thread-title", "--host", host, "--thread", id, "--title", title, "--expected-session-uid", s.UID)
	stderr := &cappedOutput{}
	code, raw, err := a.env.RunCapture(ctx, argv, strings.NewReader(""), stderr)
	if err == nil && code == 2 && len(bytes.TrimSpace(raw)) == 0 && bytes.Contains(stderr.data, []byte("usage: ctl")) {
		result.Code = "route_unsupported"
		return result, nil
	}
	var receipt apiv1.ThreadTitleResult
	if err != nil || json.Unmarshal(raw, &receipt) != nil || !receipt.Matches(host, id, title) || receipt.Exit() != code {
		result.Code = "title_unconfirmed"
		return result, nil
	}
	return receipt, nil
}

func (a *app) threadTitleViaAPI(ctx context.Context, cmd *command, host, id string, req apiv1.ThreadTitleRequest) (apiv1.ThreadTitleResult, error) {
	result := apiv1.ThreadTitleResult{Host: host, ThreadID: id}
	c, err := a.connect(ctx, cmd.c.conn)
	if err != nil {
		return result, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	once, client := *c, *c.http
	client.CheckRedirect = threadNoRedirect
	once.http = &client
	status, raw, err := a.send(ctx, &once, http.MethodPut, c.url+apiv1.SessionThreadTitlePath(url.PathEscape(host), id), payload)
	var apiErr apiv1.ErrorResponse
	isAPIError := json.Unmarshal(raw, &apiErr) == nil && apiErr.Error.Code != ""
	var receipt apiv1.ThreadTitleResult
	var tokenErr *exitError
	switch {
	case errors.As(err, &tokenErr):
		return result, err
	case err != nil || status >= 500:
		result.Code = "title_unconfirmed"
	case status == http.StatusOK:
		if json.Unmarshal(raw, &receipt) == nil && receipt.Matches(host, id, req.Title) {
			return receipt, nil
		}
		result.Code = "title_unconfirmed"
	case status == http.StatusNotFound && (!isAPIError || strings.HasPrefix(apiErr.Error.Message, "no route ")):
		result.Code = "route_unsupported"
	case status == http.StatusUnauthorized:
		result.Code = "unauthenticated"
	case status == http.StatusForbidden:
		result.Code = "caller_not_allowed"
	case status == http.StatusNotFound:
		result.Code = "host_not_found"
	default:
		result.Code = "api_refused"
	}
	return result, nil
}
