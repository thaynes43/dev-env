package frontdoor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (h *handler) duetCoordinatorStart(ctx context.Context, in agentrun.CoordinatorStartInput) (string, error) {
	req, err := agentrun.PrepareDuetCoordinatorStart(in)
	if err != nil {
		return "", err
	}
	if err := h.admitDuetWrite(ctx); err != nil {
		return "", err
	}
	if _, busy := h.starts.LoadOrStore(in.Item, struct{}{}); busy {
		return "", errors.New("a coordinator start or claim release is already in progress for this item. Check session_list")
	}
	defer h.starts.Delete(in.Item)

	live, err := h.liveDuetCoordinator(ctx, req.IdempotencyKey)
	if err != nil {
		return "No daily start was used.", err
	}
	if live != "" {
		auditSession(ctx, live)
		return "", fmt.Errorf("refused: coordinator %s is already live on this item", live)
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
	claimLock, err := h.duetClaimItem(ctx, snapshot)
	if err != nil {
		return "", err
	}

	result, err := h.op.CreateDuetCoordinator(ctx, req)
	if err != nil {
		if result.Refused {
			restored := h.restoreDuetClaim(ctx, snapshot, claimLock)
			charge := "The operator did not say whether a daily start was used."
			switch result.Reason {
			case apiv1.ReasonStartNotCharged:
				charge = "No daily start was used."
			case apiv1.ReasonStartCharged:
				charge = "One of the day's starts was used."
			}
			return fmt.Sprintf("The operator refused the start. %s %s", restored, charge), plainRefusal(err)
		}
		return unknownDuetStart(in.Item, result.Reason), err
	}
	s := result.Session
	if !ownsDuetSession(s, s.Name) || s.IdempotencyKey != req.IdempotencyKey {
		return unknownDuetStart(in.Item, ""), errors.New("the operator did not confirm a coordinator for this item")
	}
	auditSession(ctx, s.Name)
	return formatSession(agentrun.CoordinatorOutcome{Item: in.Item, Session: s}), nil
}

func unknownDuetStart(id int64, reason string) string {
	charge := "The operator did not say whether a daily start was used."
	if reason == apiv1.ReasonStartUnknown {
		charge = "One of the day's starts was used."
	}
	return fmt.Sprintf("The start outcome is unknown. Item #%d remains claimed by Claude Duet. %s Check session_list before trying again. A retry can use another daily start.", id, charge)
}

func (h *handler) duetClaimItem(ctx context.Context, item duetItem) (int64, error) {
	raw, err := h.work.callStdout(ctx, "claim", strconv.FormatInt(item.ID, 10), item.lockArg())
	if err != nil {
		return 0, fmt.Errorf("tracker claim not confirmed. No session was started and no daily start was used.\n%s\n%w", raw, err)
	}
	var receipt struct {
		ID     int64  `json:"id"`
		Lock   *int64 `json:"lockVersion"`
		Owner  string `json:"owner"`
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.ID != item.ID || receipt.Lock == nil ||
		*receipt.Lock < *item.Lock || receipt.Owner != h.caller.sessionLabel || receipt.Status != "In progress" {
		return 0, errors.New("tracker claim not confirmed. No session was started and no daily start was used")
	}
	return *receipt.Lock, nil
}

func (h *handler) restoreDuetClaim(ctx context.Context, before duetItem, claimLock int64) string {
	text, err := h.work.call(ctx, "restore-duet-claim", strconv.FormatInt(before.ID, 10),
		opt("expect-lock", strconv.FormatInt(claimLock, 10)), opt("owner", *before.Owner), opt("status", before.Status))
	if err != nil {
		if strings.HasPrefix(text, "CONFLICT:") {
			return fmt.Sprintf("Item #%d changed after the claim. The newer board state was left in place. Read it again to check its current owner and status.", before.ID)
		}
		return fmt.Sprintf("Could not confirm restoration of item #%d. Read it again to check its current owner and status.", before.ID)
	}
	switch *before.Owner {
	case "":
		return fmt.Sprintf("Item #%d is unclaimed again and its previous status was restored.", before.ID)
	case h.caller.sessionLabel:
		return fmt.Sprintf("Item #%d remains claimed by Claude Duet, as before, and its previous status was restored.", before.ID)
	default:
		return fmt.Sprintf("Item #%d was returned to its previous coordinator and its previous status was restored.", before.ID)
	}
}

func (h *handler) liveDuetCoordinator(ctx context.Context, key string) (string, error) {
	list, err := h.op.ListMine(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range list.Sessions {
		if ownsDuetSession(s, s.Name) && s.IdempotencyKey == key && duetSessionLive(s) {
			return s.Name, nil
		}
	}
	return "", nil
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
