package apiserver

import (
	"net/http"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// This test also builds on main d10baac9. The explicit JSON field is what the
// new agent sends. Main ignores it and accepts the existing HOME wire format.
func TestResourceSizingNewAgentdLegacyHeartbeatReply(t *testing.T) {
	f := newFixture(t)
	const name = "resource-legacy-heartbeat"
	token := f.sessionPod(name, "full", 0)
	body := struct {
		protocol.Status
		SessionMemory *protocol.CodexHostMemory `json:"sessionMemory"`
	}{Status: status(name), SessionMemory: &protocol.CodexHostMemory{CurrentBytes: 2 << 30, LimitBytes: 4 << 30, ObservedAt: f.now}}
	body.HomeHeadroom = &protocol.HomeHeadroom{
		Version: protocol.HomeHeadroomVersion, State: protocol.HeadroomOK, ObservedAt: f.now,
		Bytes:  &protocol.HeadroomFigure{State: protocol.HeadroomOK, Total: 20 << 30, Available: 15 << 30},
		Inodes: &protocol.HeadroomFigure{State: protocol.HeadroomOK, Total: 100, Available: 50},
	}
	w := f.do(http.MethodPost, protocol.HeartbeatPath(name), token, body)
	if w.Code != http.StatusOK || w.Body.String() != "{\"title\":{\"text\":\"\"}}\n" {
		t.Fatalf("legacy heartbeat reply changed: %d %s", w.Code, w.Body.String())
	}
	if s := f.session(name); s.Status.Agent == nil || s.Status.Agent.LastHeartbeat == nil {
		t.Fatal("new reading fields blocked legacy liveness")
	}
}
