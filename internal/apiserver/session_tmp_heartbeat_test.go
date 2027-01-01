package apiserver

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// The explicit wire field also builds against the pre-OP251 operator. Both
// operators must return the same success reply without changing other readings.
func TestSessionTmpHeartbeatWireCompatibility(t *testing.T) {
	f := newFixture(t)
	const name = "tmp-wire"
	token := f.sessionPod(name, "full", 0)
	beat := status(name)
	beat.SessionMemory, beat.HomeHeadroom = fixtureResourceReadings(f.now)
	at := f.now.Format(time.RFC3339Nano)
	payload := struct {
		protocol.Status
		Tmp json.RawMessage `json:"sessionTmp,omitempty"`
	}{Status: beat, Tmp: json.RawMessage(`{"usedBytes":0,"limitBytes":8589934592,"complete":false,"observedAt":"` + at + `","podUID":"body-pod"}`)}
	w := f.do(http.MethodPost, protocol.HeartbeatPath(name), token, payload)
	if w.Code != http.StatusOK || w.Body.String() != "{\"title\":{\"text\":\"\"}}\n" {
		t.Fatalf("tmp evidence changed heartbeat reply: %d %s", w.Code, w.Body.String())
	}
	got := f.session(name).Status.Agent
	if got == nil || got.LastHeartbeat == nil || got.PodUID != f.auth[token].PodUID ||
		got.SessionMemory == nil || got.HomeHeadroom == nil {
		t.Fatalf("tmp evidence interfered with heartbeat: %+v", got)
	}
}

func TestHeartbeatKeepsTmpCompleteFlagAndDropsInvalidReadingsAlone(t *testing.T) {
	f := newFixture(t)
	const name = "tmp-heartbeat"
	token := f.sessionPod(name, "full", 0)
	beat := status(name)
	beat.SessionMemory, beat.HomeHeadroom = fixtureResourceReadings(f.now)
	at := f.now.Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name, body string
		known      bool
	}{
		{"valid partial zero", `{"usedBytes":0,"limitBytes":8589934592,"complete":false,"observedAt":"` + at + `"}`, true},
		{"invalid type", `true`, false},
		{"missing complete", `{"usedBytes":0,"limitBytes":8589934592,"observedAt":"` + at + `"}`, false},
		{"missing used", `{"limitBytes":8589934592,"complete":true,"observedAt":"` + at + `"}`, false},
		{"negative used", `{"usedBytes":-1,"limitBytes":8589934592,"complete":true,"observedAt":"` + at + `"}`, false},
		{"oversized limit", `{"usedBytes":1,"limitBytes":68719476737,"complete":true,"observedAt":"` + at + `"}`, false},
		{"expired", `{"usedBytes":1,"limitBytes":8589934592,"complete":true,"observedAt":"` + f.now.Add(-4*time.Minute).Format(time.RFC3339Nano) + `"}`, false},
		{"old agentd", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Seed an earlier valid observation so omission and bad evidence
			// must clear the field while an old agentd still reports liveness.
			beat.SessionTmp = &protocol.SessionTmp{UsedBytes: 1, LimitBytes: 8 << 30, Complete: true, ObservedAt: f.now}
			path := protocol.HeartbeatPath(name)
			if w := f.do(http.MethodPost, path, token, beat); w.Code != http.StatusOK {
				t.Fatalf("seed heartbeat failed: %d %s", w.Code, w.Body.String())
			}
			payload := struct {
				protocol.Status
				Tmp json.RawMessage `json:"sessionTmp,omitempty"`
			}{Status: beat, Tmp: json.RawMessage(tc.body)}
			w := f.do(http.MethodPost, path, token, payload)
			got := f.session(name).Status.Agent
			if w.Code != http.StatusOK || got == nil || got.LastHeartbeat == nil ||
				got.HomeHeadroom == nil || got.SessionMemory == nil || got.PodUID != f.auth[token].PodUID {
				t.Fatalf("tmp reading interfered with heartbeat: %d %+v", w.Code, got)
			}
			if tc.known {
				if tmp := got.SessionTmp; tmp == nil || tmp.UsedBytes != 0 || tmp.LimitBytes != 8<<30 || tmp.Complete || !tmp.ObservedAt.Time.Equal(f.now) {
					t.Fatalf("partial reading = %+v", tmp)
				}
			} else if got.SessionTmp != nil {
				t.Fatalf("invalid or absent reading was stored: %+v", got.SessionTmp)
			}
		})
	}
}
