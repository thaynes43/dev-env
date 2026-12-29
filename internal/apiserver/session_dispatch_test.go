package apiserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestSessionDispatchView(t *testing.T) {
	f := newFixture(t)
	f.raiseReady(true, "workbench")
	parent := f.sessionPod("parent", "full", 1)
	f.sessionPod("child", "full", 2)
	path := apiv1.SessionPath("child")
	getDispatch := func(path string, want apiv1.SessionDispatch) {
		t.Helper()
		w := f.do(http.MethodGet, path+"?dispatch=v1", parent, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("show status = %d, want 200: %s", w.Code, w.Body)
		}
		got := decode[apiv1.Session](t, w).Dispatch
		if got == nil || *got != want {
			t.Fatalf("dispatch = %+v, want %+v", got, want)
		}
	}

	getDispatch(apiv1.SessionPath("parent"), apiv1.SessionDispatch{Level: 1, MayStartSessions: true})
	getDispatch(path, apiv1.SessionDispatch{Level: 2})
	f.sessionPod("pending-child", "full", 2)
	f.putPending(f.session("pending-child"))
	getDispatch(apiv1.SessionPath("pending-child"), apiv1.SessionDispatch{Level: 2})
	f.putActive(f.session("child"), true)
	getDispatch(path, apiv1.SessionDispatch{Level: 2, MayStartSessions: true})
	f.srv.Raise.Dispatch = false
	getDispatch(path, apiv1.SessionDispatch{Level: 2})
	f.sessionPod("grandchild", "full", 3)
	getDispatch(apiv1.SessionPath("grandchild"), apiv1.SessionDispatch{Level: 3})

	for _, rawPath := range []string{path, path + "?dispatch=v2", apiv1.SessionsPath} {
		w := f.do(http.MethodGet, rawPath, parent, nil)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"dispatch"`) {
			t.Fatalf("dispatch leaked into %s: %d %s", rawPath, w.Code, w.Body)
		}
	}
}

func TestDepthThreeCreateRefusalIsUnchanged(t *testing.T) {
	f := newFixture(t)
	token := f.sessionPod("creator", "full", 2)
	const sentence = "session creator is 2 levels deep and may not start sessions: two levels is the limit (DESIGN-001 3.4)"
	for _, mode := range []string{"task", "local", "remote"} {
		t.Run(mode, func(t *testing.T) {
			req := task()
			req.Mode = mode
			if mode != "task" {
				req.Prompt = ""
			}
			w := f.do(http.MethodPost, apiv1.SessionsPath, token, req)
			wantSentence(t, w, http.StatusForbidden, sentence)
		})
	}
}
