package frontdoor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const duetAccount = "dev-env-system/dev-env-claude-duet"

const DefaultDuetModels = "claude-opus-5-6,claude-sonnet-5-6"

const (
	positiveMinimum    = 1
	workItemMaximum    = 1_000_000_000
	duetLockMaximum    = 1<<53 - 1
	duetHoursMaximum   = 3
	duetWorkersMaximum = 2
	duetNotesMaximum   = 100
)

var (
	sessionNamePattern  = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
	duetWorkingStatuses = []string{"Ungroomed", "In progress", "In review"}
)

func duetModelList(configured []string) ([]string, error) {
	if configured == nil {
		return strings.Split(DefaultDuetModels, ","), nil
	}
	models := make([]string, 0, len(configured))
	for _, model := range configured {
		model = strings.TrimSpace(model)
		if !agentrun.KnownDuetCoordinatorModel(model) || slices.Contains(models, model) {
			return nil, errors.New("configured Claude Duet models must be distinct, supported full model IDs")
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, errors.New("configure at least one supported Claude Duet model")
	}
	return models, nil
}

func buildDuetTools(models []string) []map[string]any {
	legacy := make(map[string]map[string]any, len(frontDoorTools))
	for _, entry := range frontDoorTools {
		legacy[entry["name"].(string)] = entry
	}
	var tools []map[string]any
	id := integerBounds(positiveMinimum, workItemMaximum)
	reuse := func(name string, idKeys ...string) {
		entry := legacy[name]
		if len(idKeys) > 0 {
			entry = maps.Clone(entry)
			schema := maps.Clone(entry["inputSchema"].(map[string]any))
			properties := maps.Clone(legacyProperties(entry))
			for _, key := range idKeys {
				properties[key] = id
			}
			schema["properties"] = properties
			entry["inputSchema"] = schema
		}
		tools = append(tools, entry)
	}
	add := func(entry map[string]any) {
		tools = append(tools, entry)
	}
	text := map[string]any{"type": "string"}
	reuse("backlog_find", "epic")
	add(tool("backlog_show", "Read a work item and its latest comment excerpts. Supply a comment number to read that whole comment.",
		hints(true, false, true, false), map[string]any{"id": id, "comment": id}, []string{"id"}))
	add(tool("backlog_comment", "Add a Claude Duet comment to any item in the project.",
		hints(false, false, false, false), map[string]any{"id": id, "text": text}, []string{"id", "text"}))
	add(tool("backlog_create", "Create a story under an epic. Search for an existing story first.",
		hints(false, false, true, false), map[string]any{"epic": id, "title": text, "scope": text, "acceptance": text}, []string{"epic", "title", "scope"}))
	add(tool("backlog_groom", "Replace scope, acceptance, or constraints on an editable item using the lock from backlog_show.",
		hints(false, true, false, false), map[string]any{
			"id": id, "lock": integerBounds(0, duetLockMaximum),
			"fields": legacyProperties(legacy["backlog_groom"])["fields"],
		}, []string{"id", "lock", "fields"}))
	add(tool("backlog_order", "Set priority on an editable item.",
		hints(false, true, true, false), map[string]any{"id": id, "priority": text}, []string{"id", "priority"}))
	add(tool("backlog_status", "Set a working status on an editable item. Ungroomed releases your claim when there is no live coordinator.",
		hints(false, true, true, false), map[string]any{
			"id": id, "status": map[string]any{"type": "string", "enum": duetWorkingStatuses},
		}, []string{"id", "status"}))
	add(tool("coordinator_start", "Claim an editable item and start a coordinator. Refuses an item with a live coordinator.",
		hints(false, true, false, true), map[string]any{
			"item": id, "repo": text, "project": text, "title": text,
			"model":   map[string]any{"type": "string", "enum": models},
			"hours":   integerBounds(positiveMinimum, duetHoursMaximum),
			"workers": integerBounds(positiveMinimum, duetWorkersMaximum),
		}, []string{"item", "model", "hours", "workers"}))
	reuse("session_status", "item")
	add(tool("session_list", "List sessions Claude Duet started, including their current state.",
		hints(true, false, true, false), map[string]any{}, nil))
	add(tool("session_stop", "Request suspension and rescue for one of your sessions and record the request on its item.",
		hints(false, true, false, false), map[string]any{"name": text}, []string{"name"}))
	reuse("parent_send")
	add(tool("parent_waiting", "List unanswered notes and a separate page of matched replies from your sessions.",
		hints(true, false, true, false), map[string]any{
			"limit":          integerBounds(positiveMinimum, duetNotesMaximum),
			"continue":       map[string]any{"type": "string", "maxLength": parentContinuationMax},
			"reply_continue": map[string]any{"type": "string", "maxLength": parentContinuationMax},
		}, nil))
	reuse("parent_read")
	reuse("parent_answer")
	reuse("waiting_on_tom")
	return tools
}

func integerBounds(minimum, maximum int) map[string]any {
	return map[string]any{"type": "integer", "minimum": minimum, "maximum": maximum}
}

func legacyProperties(entry map[string]any) map[string]any {
	return entry["inputSchema"].(map[string]any)["properties"].(map[string]any)
}

type duetItem struct {
	ID              int64                  `json:"id"`
	Lock            *int64                 `json:"lockVersion"`
	Owner           *string                `json:"owner"`
	Status          string                 `json:"status"`
	Priority        string                 `json:"priority"`
	Held            *bool                  `json:"hold"`
	Closed          *bool                  `json:"closed"`
	Context         *agentrun.DuetWorkItem `json:"context"`
	ContextTooLarge string                 `json:"contextTooLarge"`
}

func (h *handler) duetEditableItem(ctx context.Context, id int64, withContext bool) (duetItem, error) {
	args := []string{"show", strconv.FormatInt(id, 10), "--edit-state"}
	limit := opworkOutputCap
	if withContext {
		args = append(args, "--start-context", opt("output-limit", strconv.Itoa(protocol.MaxPromptBytes)))
		limit = protocol.MaxPromptBytes + opworkOutputCap // the context plus the item state
	}
	raw, err := h.work.run(ctx, limit, true, "", args...)
	var item duetItem
	if err != nil || json.Unmarshal([]byte(raw), &item) != nil || item.ID != id ||
		item.Lock == nil || *item.Lock < 0 || item.Owner == nil || item.Status == "" || item.Held == nil || item.Closed == nil {
		return duetItem{}, errors.New("refused: could not verify item state and lock")
	}
	if *item.Held {
		return duetItem{}, errors.New("refused: the item is on hold")
	}
	if *item.Closed {
		return duetItem{}, errors.New("refused: the item is closed")
	}
	if *item.Owner == "" || *item.Owner == h.caller.sessionLabel {
		return item, nil
	}
	owner := executionOwner.FindStringSubmatch(*item.Owner)
	if owner == nil || owner[1] != owner[2] {
		return duetItem{}, errors.New("refused: the item has another owner")
	}
	sess, err := h.op.Get(ctx, owner[1])
	if errors.Is(err, agentrun.ErrOperatorAnswerUnavailable) {
		return duetItem{}, err
	}
	if err != nil || !ownsDuetSession(sess, owner[1]) {
		return duetItem{}, errors.New("refused: the item has another owner")
	}
	return item, nil
}

func (item duetItem) lockArg() string {
	return opt("expect-lock", strconv.FormatInt(*item.Lock, 10))
}

func (h *handler) duetComment(ctx context.Context, id int64, text string) (string, error) {
	if err := checkDuetComment(text); err != nil {
		return "", err
	}
	return h.work.callWithInput(ctx, text, "comment", strconv.FormatInt(id, 10), "-")
}

func checkDuetComment(text string) error {
	if strings.Contains(strings.ToLower(text), "opwork:") || strings.HasPrefix(strings.TrimSpace(text), "Structured checkpoint") {
		return errors.New("comment contains a reserved tracker marker")
	}
	return nil
}

func (h *handler) backlogComment(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args, "id", "text"); err != nil {
		return "", err
	}
	id, ok, err := intArg(args, "id")
	if err != nil || !ok {
		return "", need(err, "id")
	}
	text, ok, err := strArg(args, "text")
	if err != nil || !ok || strings.TrimSpace(text) == "" {
		return "", need(err, "text")
	}
	if len(text) > parentTextLimit {
		return "", errors.New("comment is too long")
	}
	if err := checkDuetComment(text); err != nil {
		return "", err
	}
	if err := h.admitDuetWrite(ctx); err != nil {
		return "", err
	}
	return h.duetComment(ctx, id, text)
}

func (h *handler) backlogStatus(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args, "id", "status"); err != nil {
		return "", err
	}
	id, ok, err := intArg(args, "id")
	if err != nil || !ok {
		return "", need(err, "id")
	}
	status, ok, err := strArg(args, "status")
	if err != nil || !ok || !slices.Contains(duetWorkingStatuses, status) {
		return "", errors.New("status must be Ungroomed, In progress, or In review")
	}
	if err := h.admitDuetWrite(ctx); err != nil {
		return "", err
	}
	release := status == "Ungroomed"
	if release {
		if _, busy := h.starts.LoadOrStore(id, struct{}{}); busy {
			return "", errors.New("a coordinator start or claim release is in progress. Check session_list")
		}
		defer h.starts.Delete(id)
	}
	item, err := h.duetEditableItem(ctx, id, false)
	if err != nil {
		return "", err
	}
	if release {
		live, err := h.liveDuetCoordinator(ctx, "coordinator-"+strconv.FormatInt(id, 10))
		if err != nil {
			return "", fmt.Errorf("could not check for a live coordinator. The claim was not released: %w", plainRefusal(err))
		}
		if live != "" {
			auditSession(ctx, live)
			return "", fmt.Errorf("refused: coordinator %s is still live on this item. The claim was not released", live)
		}
	}
	if item.Status == status && (!release || *item.Owner == "") {
		return "status: " + status, nil
	}
	return h.work.call(ctx, "status", strconv.FormatInt(id, 10), status, item.lockArg())
}

func ownsDuetSession(s apiv1.Session, name string) bool {
	return s.Parent == duetAccount && s.UID != "" && s.Name == name && duetSessionNameOK(s.Name)
}

func duetSessionNameOK(name string) bool {
	return sessionNamePattern.MatchString(name) && !otherCallerPattern.MatchString(name)
}

func (h *handler) sessionList(ctx context.Context, args map[string]any) (string, error) {
	if err := onlyFixed(args); err != nil {
		return "", err
	}
	list, err := h.op.ListMine(ctx)
	if err != nil {
		return "", plainRefusal(err)
	}
	var b strings.Builder
	for _, s := range list.Sessions {
		if ownsDuetSession(s, s.Name) {
			fmt.Fprintf(&b, "name: %s\nstate: %s\n", s.Name, s.Phase)
		}
	}
	if b.Len() == 0 {
		return "sessions: none", nil
	}
	return b.String(), nil
}

func (h *handler) duetSessionStop(ctx context.Context, name string) (string, error) {
	if !duetSessionNameOK(name) {
		return "", errors.New("refused: no session owned by this caller matches the name")
	}
	out, err := agentrun.ExecuteCoordinatorStatus(ctx, h.op, agentrun.CoordinatorStatusInput{Name: name})
	var suspendErr error
	var refusal *agentrun.OperatorRefusal
	stateRead := true
	if errors.As(err, &refusal) && refusal.Status == http.StatusForbidden {
		// Policy removal turns off GET but leaves the ownership-checked stop
		// route available. Attribute a comment only from its verified receipt.
		out, err = h.op.SuspendCoordinator(ctx, name)
		if errors.As(err, &refusal) && refusal.Status == http.StatusForbidden {
			return "", errors.New("refused: no session owned by this caller matches the name")
		}
		if err != nil {
			return "", err
		}
		stateRead = false
	} else {
		if err != nil {
			return "", err
		}
		if ownsDuetSession(out.Session, name) {
			receipt, err := h.op.SuspendCoordinator(ctx, name)
			suspendErr = err
			if suspendErr == nil && (!ownsDuetSession(receipt.Session, name) || receipt.Session.UID != out.Session.UID) {
				suspendErr = errors.New("the operator returned a suspend receipt for a different session")
			}
		}
	}
	if !ownsDuetSession(out.Session, name) {
		return "", errors.New("refused: no session owned by this caller matches the name")
	}
	auditSession(ctx, name)
	if a := requestAudit(ctx); a != nil && out.Item > 0 {
		a.Item = out.Item
	}
	state := "stopping"
	note := "Requested suspend and rescue for session " + name + "."
	if suspendErr != nil {
		state = "suspend unconfirmed"
		note = "Suspend and rescue for session " + name + " was requested but the operator did not confirm it."
	}
	// The write limit never holds back a stop. It only skips the comment.
	comment := "recorded"
	var commentErr error
	if out.Item <= 0 {
		comment = "skipped, the session's work item could not be verified"
	} else if h.oauth != nil && !h.writes.take(time.Now()).IsZero() {
		comment = "skipped, the hourly write limit is reached"
	} else if _, commentErr = h.duetComment(ctx, out.Item, note); commentErr != nil {
		comment = "not confirmed"
	}
	text := fmt.Sprintf("name: %s\nstate: %s\ntracker comment: %s", name, state, comment)
	if !stateRead {
		text += "\nThe session state could not be read back."
	}
	return text, errors.Join(suspendErr, commentErr)
}

func formatRescue(s apiv1.Session) string {
	for _, cond := range s.Conditions {
		if cond.Type == "RescueFailed" {
			return fmt.Sprintf("rescue: %s\n", cond.Reason)
		}
	}
	return "rescue: no result reported\n"
}

const parentTextLimit = 16 << 10
