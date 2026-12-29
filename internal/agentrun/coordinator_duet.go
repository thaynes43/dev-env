package agentrun

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessiontitle"
)

//go:embed coordinator_duet_brief.txt
var duetCoordinatorBriefTemplate string

const duetPublishInstruction = "This profile has no push credential, merge right or kubectl access. Use agent-run publish to deliver your branch and pull request. Leave the pull request open and ready for review."

// DuetWorkItem carries the bounded tracker context a confined coordinator needs.
type DuetWorkItem struct {
	Subject      string `json:"subject"`
	Description  string `json:"description"`
	Acceptance   string `json:"acceptance"`
	Constraints  string `json:"constraints"`
	Repositories string `json:"repositories"`
}

// PrepareDuetCoordinatorStart validates the Duet request. The front door
// attaches the brief from the item snapshot after checking for a live session.
func PrepareDuetCoordinatorStart(in CoordinatorStartInput) (apiv1.CreateSessionRequest, error) {
	key, err := coordinatorKey(in.Item, in.Run)
	if err != nil {
		return apiv1.CreateSessionRequest{}, err
	}
	agent := "claude"
	switch in.Model {
	case "claude-opus-5-6":
	case "gpt-6.3-astra", "gpt-6.2-sol":
		agent = "codex"
	default:
		return apiv1.CreateSessionRequest{}, usageError("--model must be claude-opus-5-6, gpt-6.3-astra or gpt-6.2-sol")
	}
	if in.Hours < 1 || in.Workers < 1 || int64(in.Workers) > math.MaxInt32 {
		return apiv1.CreateSessionRequest{}, usageError("--hours and --workers must be positive whole numbers")
	}
	if (in.Repo == "") == (in.Project == "") {
		return apiv1.CreateSessionRequest{}, usageError("give exactly one of --repo or --project")
	}
	if in.Repo != "" && (!coordinatorRepo.MatchString(in.Repo) || len(in.Repo) > 100) {
		return apiv1.CreateSessionRequest{}, usageError("--repo must be a repository name under the GitHub owner")
	}
	if in.Project != "" && !projectName.MatchString(in.Project) {
		return apiv1.CreateSessionRequest{}, usageError("--project must be a declared project name")
	}
	if agent == "codex" && in.Project == "" {
		return apiv1.CreateSessionRequest{}, usageError("%s needs --project: managed Codex tasks run in a declared project", in.Model)
	}
	title := strings.TrimSpace(in.Title)
	if reason := sessiontitle.Validate(title); reason != "" {
		return apiv1.CreateSessionRequest{}, usageError("title: %s", sessiontitle.Explain(reason))
	}
	workers := int32(in.Workers)
	return apiv1.CreateSessionRequest{
		Repo: in.Repo, Project: in.Project, Agent: agent, Model: in.Model, Title: title, Mode: "task", Profile: "duet", Size: "M",
		Limits: &apiv1.Limits{Timeout: fmt.Sprintf("%dh", in.Hours), MaxWorkers: &workers}, IdempotencyKey: key,
	}, nil
}

// DuetCoordinatorPrompt encloses the snapshot in a JSON data block. json.Marshal
// escapes angle brackets so item text cannot include a literal closing marker.
func DuetCoordinatorPrompt(in CoordinatorStartInput, item DuetWorkItem) (string, error) {
	data, err := json.Marshal(item)
	if err != nil || strings.TrimSpace(item.Subject) == "" || len(data) > 24<<10 {
		return "", errors.New("the coordinator's work item context is missing or too large")
	}
	return fmt.Sprintf(duetCoordinatorBriefTemplate, in.Item, in.Hours, in.Workers, duetPublishInstruction, data), nil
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
