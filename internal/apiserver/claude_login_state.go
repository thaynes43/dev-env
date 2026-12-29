package apiserver

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexauth"
)

func decodeClaudeLoginState(raw json.RawMessage) *protocol.ClaudeLoginState {
	var in protocol.ClaudeLoginState
	if len(raw) == 0 || len(raw) > protocol.ClaudeLoginStateMaxBytes ||
		codexauth.DecodeStrict(raw, &in) != nil || !in.Valid() {
		return nil
	}
	if in.Subagents != nil {
		// encoding/json can turn missing or null scalar counts into zeros.
		// Require the fields of the snapshot before treating it as evidence.
		var shape struct {
			Subagents map[string]json.RawMessage
		}
		if json.Unmarshal(raw, &shape) != nil {
			return nil
		}
		for _, key := range []string{"coverageComplete", "stopped", "answered", "unknownState",
			"beforeStart", "interrupted", "noId", "unknownKind", "rejectedRequests"} {
			val := shape.Subagents[key]
			if len(val) == 0 || bytes.Equal(val, []byte("null")) {
				return nil
			}
		}
	}
	return &in
}

func mergeClaudeLoginState(old, incoming *protocol.ClaudeLoginState, now, launchedAt time.Time) *protocol.ClaudeLoginState {
	if old == nil && incoming == nil {
		return nil
	}
	var before, next protocol.ClaudeLoginState
	if old != nil {
		before = *old
	}
	if incoming != nil {
		next = *incoming
	}
	if launchedAt.After(now) {
		launchedAt = time.Time{}
	}
	out := &protocol.ClaudeLoginState{
		Subagents: mergeClaudeLoginObservation(before.Subagents, next.Subagents, now, launchedAt,
			func(v *protocol.ClaudeLoginSubagents) *protocol.ClaudeAuthTimestamp { return &v.ObservedAt }),
		Rejection: mergeClaudeLoginObservation(before.Rejection, next.Rejection, now, launchedAt,
			func(v *protocol.ClaudeLoginRejection) *protocol.ClaudeAuthTimestamp { return &v.ObservedAt }),
		Wake: mergeClaudeLoginObservation(before.Wake, next.Wake, now, launchedAt,
			func(v *protocol.ClaudeLoginWake) *protocol.ClaudeAuthTimestamp { return &v.ObservedAt }),
		LastHold: mergeClaudeLoginObservation(before.LastHold, next.LastHold, now, time.Time{},
			func(v *protocol.ClaudeLoginHold) *protocol.ClaudeAuthTimestamp { return &v.ObservedAt }),
	}
	if !out.Valid() {
		return nil
	}
	return out
}

// A fresh heartbeat may repeat an old observation. A newer observation with
// unchanged values refreshes the stored time at most once per minute. Changes
// take effect immediately. A delayed observation cannot replace a newer
// stored observation.
func mergeClaudeLoginObservation[T comparable](old, next *T, now, floor time.Time, stamp func(*T) *protocol.ClaudeAuthTimestamp) *T {
	if old != nil && stamp(old).Time().Before(floor) {
		old = nil
	}
	if next == nil {
		return old
	}
	at := stamp(next).Time()
	if at.After(now) || at.Before(floor) {
		return old
	}
	if old == nil {
		return next
	}
	previous := stamp(old).Time()
	if !at.After(previous) {
		return old
	}
	if at.Sub(previous) >= protocol.ClaudeLoginStateRefresh {
		return next
	}
	a, b := *old, *next
	*stamp(&a), *stamp(&b) = "", ""
	if a == b {
		return old
	}
	return next
}
