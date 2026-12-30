package frontdoor

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// The operator's constants live in Kubernetes packages. Keep those imports
// out of this binary; TestCloseReclaimConstantsMatchOperator checks parity.
const (
	phaseSuspended               = "Suspended"
	conditionTerminalTaskReclaim = "TerminalTaskPodReclaim"
)

// session_id() writes this form. Requiring the branch and worktree to agree
// avoids treating an arbitrary mention of a session as execution ownership.
var executionOwner = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30} \| worktree ([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?) \| branch agent/([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)$`)

func (h *handler) closeCoordinatorItem(ctx context.Context, id int64, evidence string) (string, error) {
	item := strconv.FormatInt(id, 10)
	text, err := h.work.call(ctx, "complete", item, opt("evidence", evidence), "--guard-json")
	if err == nil {
		return text, nil
	}
	// Preserve the initial refusal and diagnostic verbatim. A failed proof adds
	// one sentence and never falls through to a mutation or alternate lookup.
	refuse := func(reason string) (string, error) {
		sentence := "Takeover not attempted: " + reason + "."
		return text, fmt.Errorf("%w\n%s", err, sentence)
	}
	var failure *opworkFailure
	if !errors.As(err, &failure) || failure.guard == nil {
		return refuse("opwork did not report a structured ownership refusal")
	}
	g := failure.guard
	if g.Reason != "ownership" || g.Hold == nil || *g.Hold {
		return refuse("the item is held or its hold status is unproven")
	}
	if g.ID != id || g.LockVersion == nil || *g.LockVersion < 0 || g.Status == "" {
		return refuse("the refused item's identity, status or lock is unproven")
	}
	owner := executionOwner.FindStringSubmatch(g.Owner)
	if owner == nil || owner[1] != owner[2] {
		return refuse("the execution owner does not name a session in opwork's format")
	}
	var out agentrun.CoordinatorOutcome
	var lookupErr error
	if h.oauth == nil {
		out, lookupErr = agentrun.ExecuteCoordinatorStatus(ctx, h.op, agentrun.CoordinatorStatusInput{Item: id})
	} else {
		out.Session, lookupErr = h.duetCoordinatorForClose(ctx, id)
	}
	if lookupErr != nil {
		return refuse("the operator could not prove this caller has one coordinator for the item")
	}
	sess := out.Session
	matches := sess.Name == owner[1] && sess.IdempotencyKey == "coordinator-"+item
	if h.oauth != nil {
		matches = ownsDuetSession(sess, owner[1]) && sessionForItem(sess, id)
	}
	if !matches {
		return refuse("the caller's coordinator for the item does not match the execution owner")
	}
	if sess.Mode != "task" || sess.AgentStatus == nil || sess.AgentStatus.State != "exited" || sess.AgentStatus.Task == nil || sess.AgentStatus.Task.FinishedAt.IsZero() {
		return refuse("the coordinator's task is not proven finished")
	}
	verdict := sess.AgentStatus.Task.Verdict().State
	if verdict != apiv1.TaskSucceeded && verdict != apiv1.TaskFailed {
		return refuse("the coordinator's task did not end with Succeeded or Failed")
	}
	if reason := coordinatorStopRefusal(sess, true); reason != "" {
		return refuse(reason)
	}
	note := fmt.Sprintf("Taking over from this caller's own finished coordinator %s for item #%s; task %s.", sess.Name, item, verdict)
	claimText, claimErr := h.work.call(ctx, "claim", item, "--force", opt("expect-lock", strconv.FormatInt(*g.LockVersion, 10)), opt("note", note))
	if claimErr != nil {
		var claimFailure *opworkFailure
		if errors.As(claimErr, &claimFailure) && claimFailure.code == 3 {
			return refuse("the guarded claim was refused because the item changed or could not be claimed")
		}
		return h.closeReadBack(ctx, item, claimText, fmt.Errorf("takeover was not confirmed; completion was not attempted: %w", claimErr))
	}
	text, err = h.work.call(ctx, "complete", item, opt("evidence", evidence))
	if err != nil {
		return h.closeReadBack(ctx, item, text, fmt.Errorf("the claim succeeded; completion was not confirmed: %w", err))
	}
	return claimText + "\n" + text, nil
}

func coordinatorStopRefusal(sess apiv1.Session, taskEnded bool) string {
	if sess.Phase != phaseSuspended {
		return "the coordinator's phase is not Suspended, so its pod is not proven reclaimed"
	}
	if !taskEnded {
		return ""
	}
	return coordinatorReclaimRefusal(sess.Conditions)
}

func coordinatorReclaimRefusal(conditions []apiv1.Condition) string {
	reclaimConditions, reclaimReason := 0, ""
	for _, condition := range conditions {
		if condition.Type == conditionTerminalTaskReclaim {
			reclaimConditions++
			reclaimReason = condition.Reason
		}
	}
	if reclaimConditions != 1 {
		return "the operator did not report exactly one TerminalTaskPodReclaim condition proving the coordinator's pod was reclaimed"
	}
	if reclaimReason != "Reclaimed" {
		return "the operator has not confirmed the coordinator's pod was reclaimed after its workers stopped"
	}
	return ""
}

// Prove one retained coordinator by its claimed-item key, then read it fresh.
func (h *handler) duetCoordinatorForClose(ctx context.Context, id int64) (apiv1.Session, error) {
	list, err := h.op.ListMine(ctx)
	if err != nil {
		return apiv1.Session{}, err
	}
	var picked apiv1.Session
	for _, session := range list.Sessions {
		if !ownsDuetSession(session, session.Name) || !sessionForItem(session, id) {
			continue
		}
		if picked.Name != "" {
			return apiv1.Session{}, errors.New("multiple coordinators match the item")
		}
		picked = session
	}
	if picked.Name == "" {
		return apiv1.Session{}, errors.New("no coordinator matches the item")
	}
	session, err := h.op.Get(ctx, picked.Name)
	if err != nil {
		return apiv1.Session{}, err
	}
	if session.UID != picked.UID || !ownsDuetSession(session, picked.Name) || !sessionForItem(session, id) {
		return apiv1.Session{}, errors.New("the coordinator changed during lookup")
	}
	return session, nil
}

// A mutation may already have landed. Read only, report the actual state and
// never undo the claim or repeat either mutation when its outcome is uncertain.
func (h *handler) closeReadBack(ctx context.Context, item, text string, err error) (string, error) {
	state, readErr := h.work.call(ctx, "show", item)
	if readErr != nil {
		return text, fmt.Errorf("%w; current tracker state is unconfirmed: %w", err, readErr)
	}
	return text + "\nCurrent tracker state (read back):\n" + state, err
}
