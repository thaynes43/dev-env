package frontdoor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (h *handler) duetCoordinatorStart(ctx context.Context, in agentrun.CoordinatorStartInput) (string, error) {
	req, err := agentrun.PrepareDuetCoordinatorStart(in)
	if err != nil {
		return "", err
	}
	if _, busy := h.starts.LoadOrStore(in.Item, struct{}{}); busy {
		return "", errors.New("a coordinator start is already in progress for this item. Check session_list")
	}
	defer h.starts.Delete(in.Item)

	list, err := h.op.ListMine(ctx)
	if err != nil {
		return "", plainRefusal(err)
	}
	for _, s := range list.Sessions {
		if ownsDuetSession(s, s.Name) && s.IdempotencyKey == req.IdempotencyKey && duetSessionLive(s) {
			auditSession(ctx, s.Name)
			return "", fmt.Errorf("refused: coordinator %s is already live on this item", s.Name)
		}
	}

	snapshot, err := h.duetEditableItem(ctx, in.Item, true)
	if err != nil {
		return "", err
	}
	if field := snapshot.ContextTooLarge; field != "" {
		switch field {
		case "subject", "acceptance", "constraints", "repositories":
		case "description":
			field = "scope"
		default:
			return "", errors.New("refused: could not verify the work item context")
		}
		return "", fmt.Errorf("refused: %s does not fit in the coordinator prompt. No item was claimed", field)
	}
	if snapshot.Context == nil {
		return "", errors.New("refused: could not verify the work item context")
	}
	item := snapshot.Context
	req.Prompt, err = agentrun.DuetCoordinatorPrompt(in, agentrun.DuetWorkItem{
		Subject: scrubDuet(item.Subject, ""), Description: scrubDuet(item.Description, ""),
		Acceptance: scrubDuet(item.Acceptance, ""), Constraints: scrubDuet(item.Constraints, ""),
		Repositories: scrubDuet(item.Repositories, ""),
	})
	if err != nil {
		return "", err
	}
	if err := h.duetClaimItem(ctx, snapshot); err != nil {
		return "", err
	}

	s, err := h.op.Create(ctx, req)
	claimed := fmt.Sprintf("Item #%d remains claimed by Claude Duet.", in.Item)
	if err != nil {
		return claimed, plainRefusal(err)
	}
	if !ownsDuetSession(s, s.Name) || s.IdempotencyKey != req.IdempotencyKey {
		return claimed, errors.New("the operator did not confirm a coordinator for this item")
	}
	auditSession(ctx, s.Name)
	return formatSession(agentrun.CoordinatorOutcome{Item: in.Item, Session: s}), nil
}

func (h *handler) duetClaimItem(ctx context.Context, item duetItem) error {
	raw, err := h.work.callStdout(ctx, "claim", strconv.FormatInt(item.ID, 10), item.lockArg())
	if err != nil {
		return fmt.Errorf("tracker claim not confirmed. No session was started.\n%s\n%w", raw, err)
	}
	var receipt struct {
		ID     int64  `json:"id"`
		Lock   *int64 `json:"lockVersion"`
		Owner  string `json:"owner"`
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.ID != item.ID || receipt.Lock == nil ||
		*receipt.Lock < *item.Lock || receipt.Owner != h.caller.sessionLabel || receipt.Status != "In progress" {
		return errors.New("tracker claim not confirmed. No session was started")
	}
	return nil
}

func duetSessionLive(s apiv1.Session) bool {
	switch s.Phase {
	case phaseSuspended, "Archived", "Failed":
		return false
	}
	if s.AgentStatus != nil {
		switch s.AgentStatus.State {
		case "exited", "failed", "interrupted":
			return false
		}
	}
	return true
}

func (h *handler) duetSessionStatus(ctx context.Context, in agentrun.CoordinatorStatusInput) (string, error) {
	if in.Name != "" && !duetSessionNameOK(in.Name) {
		return "", errors.New("refused: no session owned by this caller matched")
	}
	var selectedUID string
	if in.Name == "" && in.Item > 0 {
		list, err := h.op.ListMine(ctx)
		if err != nil {
			return "", plainRefusal(err)
		}
		key := "coordinator-" + strconv.FormatInt(in.Item, 10)
		var selected apiv1.Session
		for _, s := range list.Sessions {
			if !ownsDuetSession(s, s.Name) || s.IdempotencyKey != key {
				continue
			}
			live, selectedLive := duetSessionLive(s), duetSessionLive(selected)
			if selected.Name != "" && live && selectedLive {
				return "", errors.New("more than one live coordinator for this item. Use session_status with a session name")
			}
			if selected.Name == "" || (live && !selectedLive) || (live == selectedLive && s.CreatedAt.After(selected.CreatedAt)) {
				selected = s
			}
		}
		if selected.Name == "" {
			return "", errors.New("no coordinator owned by this caller matched the item")
		}
		in.Name = selected.Name
		in.Item = 0
		selectedUID = selected.UID
	}
	out, err := agentrun.ExecuteCoordinatorStatus(ctx, h.op, in)
	if err != nil {
		return "", plainRefusal(err)
	}
	if !ownsDuetSession(out.Session, in.Name) || (selectedUID != "" && out.Session.UID != selectedUID) {
		return "", errors.New("refused: no session owned by this caller matched")
	}
	auditSession(ctx, out.Session.Name)
	if a := requestAudit(ctx); a != nil && out.Item > 0 {
		a.Item = out.Item
	}
	return formatSession(out) + formatRescue(out.Session), nil
}
