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
	req, err := agentrun.PrepareCoordinatorStart(in)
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

	live, err := h.liveDuetCoordinator(ctx, in.Item)
	if err != nil {
		return "", err
	}
	if live != "" {
		auditSession(ctx, live)
		return "", fmt.Errorf("refused: coordinator %s is already live on this item", live)
	}

	snapshot, err := h.readDuetItem(ctx, in.Item, true)
	if err != nil {
		return "", err
	}
	if *snapshot.Held {
		return "", errors.New("refused: the item is on hold")
	}
	if *snapshot.Closed {
		return "", errors.New("refused: the item is closed")
	}
	if err := h.duetStartOwner(ctx, snapshot); err != nil {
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

	// Each successful claim has a distinct board lock. Pair the create with
	// that claim, while retaining the item ID for status and close.
	req.IdempotencyKey += "-claim-" + strconv.FormatInt(claimLock, 10)

	result, err := h.op.CreateDuetCoordinator(ctx, req)
	if err != nil {
		if result.Refused {
			restored := h.restoreDuetClaim(ctx, snapshot, claimLock)
			return "The operator refused the start. " + restored, plainRefusal(err)
		}
		return unknownDuetStart(in.Item), err
	}
	s := result.Session
	if !ownsDuetSession(s, s.Name) || s.IdempotencyKey != req.IdempotencyKey {
		return unknownDuetStart(in.Item), errors.New("the operator did not confirm a coordinator for this item")
	}
	auditSession(ctx, s.Name)
	return formatSession(agentrun.CoordinatorOutcome{Item: in.Item, Session: s}), nil
}

func unknownDuetStart(id int64) string {
	return fmt.Sprintf("The start outcome is unknown. Item #%d remains claimed by Claude Duet. Check session_list before trying again.", id)
}

func (h *handler) duetClaimItem(ctx context.Context, item duetItem) (int64, error) {
	raw, err := h.work.callStdout(ctx, "claim", strconv.FormatInt(item.ID, 10), item.lockArg())
	if err != nil {
		return 0, fmt.Errorf("tracker claim not confirmed. No session was started .\n%s\n%w", raw, err)
	}
	var receipt struct {
		ID     int64  `json:"id"`
		Lock   *int64 `json:"lockVersion"`
		Owner  string `json:"owner"`
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(raw), &receipt) != nil || receipt.ID != item.ID || receipt.Lock == nil ||
		*receipt.Lock != *item.Lock+1 || *receipt.Lock > duetLockMaximum || receipt.Owner != h.caller.sessionLabel || receipt.Status != "In progress" {
		return 0, errors.New("tracker claim not confirmed. No session was started ")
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
	default:
		return fmt.Sprintf("Item #%d was returned to its previous coordinator and its previous status was restored.", before.ID)
	}
}

func (h *handler) liveDuetCoordinator(ctx context.Context, id int64) (string, error) {
	list, err := h.op.ListMine(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range list.Sessions {
		if ownsDuetSession(s, s.Name) && sessionForItem(s, id) && duetSessionLive(s) {
			return s.Name, nil
		}
	}
	return "", nil
}

func sessionForItem(s apiv1.Session, id int64) bool {
	return id > 0 && duetSessionItem(s) == id
}

func duetSessionItem(s apiv1.Session) int64 {
	key, ok := strings.CutPrefix(s.IdempotencyKey, "coordinator-")
	if !ok {
		return 0
	}
	item, lock, claimed := strings.Cut(key, "-claim-")
	id, err := strconv.ParseInt(item, 10, 64)
	if err != nil || id <= 0 || id > workItemMaximum {
		return 0
	}
	if claimed {
		value, err := strconv.ParseInt(lock, 10, 64)
		if err != nil || value <= 0 || value > duetLockMaximum {
			return 0
		}
	}
	return id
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
		var selected apiv1.Session
		for _, s := range list.Sessions {
			if !ownsDuetSession(s, s.Name) || !sessionForItem(s, in.Item) {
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
	text := formatSession(out) + formatRescue(out.Session)
	if out.Session.OperatingMode != "" {
		text += "operating mode: " + out.Session.OperatingMode + "\n"
	}
	return text, nil
}
