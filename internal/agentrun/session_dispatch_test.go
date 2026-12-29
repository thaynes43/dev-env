package agentrun

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const callerSession = "parent-831"

func dispatchCaller(h *harness) {
	h.vars[envAgentdTokenFile] = h.vars[envTokenFile]
	delete(h.vars, envTokenFile)
	h.vars["HOSTNAME"] = callerSession
}

func serveDispatchCaller(h *harness, dispatch *apiv1.SessionDispatch) {
	next := h.api.handle
	h.api.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method == http.MethodGet && r.URL.Path == apiv1.SessionPath(callerSession) {
			if r.URL.Query().Get(apiv1.SessionDispatchQuery) != apiv1.SessionDispatchV1 {
				h.t.Error("preflight did not opt into dispatch")
			}
			s := testSession(callerSession, "Running")
			s.Dispatch = dispatch
			writeTestJSON(w, http.StatusOK, s)
			return
		}
		next(w, r, body)
	}
}

func TestInteractiveDispatchPreflight(t *testing.T) {
	const depthRefusal = "session parent-831 is 2 levels deep and may not start sessions: two levels is the limit (DESIGN-001 3.4)"
	cases := []struct {
		name, mode string
		parent     *apiv1.SessionDispatch
		flags      []string
		exit       int
		creates    int
		levelLine  string
		diagnostic string
	}{
		{name: "human starts level zero lead", mode: "local", creates: 1, levelLine: "level 0"},
		{name: "level zero starts level one lead", mode: "local", parent: &apiv1.SessionDispatch{Level: 0, MayStartSessions: true}, creates: 1, levelLine: "level 1"},
		{name: "level one cannot start level two lead by default", mode: "local", parent: &apiv1.SessionDispatch{Level: 1, MayStartSessions: true}, exit: ExitUsage, diagnostic: "The new session will be at level 2 and will not be able to start workers, so pass --allow-no-workers to create it anyway."},
		{name: "level one can explicitly start level two lead", mode: "remote", parent: &apiv1.SessionDispatch{Level: 1, MayStartSessions: true}, flags: []string{"--allow-no-workers"}, creates: 1, levelLine: "level 2"},
		{name: "level one can start level two task", mode: "task", parent: &apiv1.SessionDispatch{Level: 1, MayStartSessions: true}, creates: 1},
		{name: "level two cannot start level three lead", mode: "remote", parent: &apiv1.SessionDispatch{Level: 2}, exit: ExitAuth, creates: 1, diagnostic: "not allowed (403 forbidden): " + depthRefusal},
		{name: "level two cannot start level three task", mode: "task", parent: &apiv1.SessionDispatch{Level: 2}, exit: ExitAuth, creates: 1, diagnostic: "not allowed (403 forbidden): " + depthRefusal},
		{name: "override still gets the server refusal", mode: "remote", parent: &apiv1.SessionDispatch{Level: 2}, flags: []string{"--allow-no-workers"}, exit: ExitAuth, creates: 1, diagnostic: "not allowed (403 forbidden): " + depthRefusal},
		{name: "raised level two needs override to start level three lead", mode: "local", parent: &apiv1.SessionDispatch{Level: 2, MayStartSessions: true}, exit: ExitUsage, diagnostic: "The new session will be at level 3 and will not be able to start workers, so pass --allow-no-workers to create it anyway."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := testSession(name, "Running")
			h.api.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
				if r.Method != http.MethodPost || r.URL.Path != apiv1.SessionsPath {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if mode := decodeCreate(t, body).Mode; mode != tc.mode {
					t.Errorf("mode = %q, want %q", mode, tc.mode)
				}
				if tc.exit == ExitAuth {
					apiError(w, http.StatusForbidden, apiv1.CodeForbidden, depthRefusal)
					return
				}
				writeTestJSON(w, http.StatusCreated, s)
			}
			if tc.parent != nil {
				dispatchCaller(h)
				serveDispatchCaller(h, tc.parent)
			}
			args := []string{"haynes-ops", "--wait=0"}
			switch tc.mode {
			case "task":
				args = append(args, "-p", "do a task")
			case "local":
				args = append(args, "--local")
			case "remote":
				args = append(args, "--interactive")
			}
			h.mustRun(tc.exit, append(args, tc.flags...)...)
			var got []string
			for _, r := range h.api.requests() {
				got = append(got, r.method+" "+r.path)
			}
			var want []string
			if tc.parent != nil && tc.mode != "task" {
				want = append(want, "GET "+apiv1.SessionPath(callerSession))
			}
			if tc.creates == 1 {
				want = append(want, "POST "+apiv1.SessionsPath)
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("requests = %v, want %v", got, want)
			}
			wantStderr := ""
			if tc.diagnostic != "" {
				wantStderr = "agent-run: " + tc.diagnostic + "\n"
			}
			if h.stderr.String() != wantStderr {
				t.Fatalf("stderr = %q, want %q", h.stderr.String(), wantStderr)
			}
			if tc.levelLine != "" {
				contains(t, "create output", h.stdout.String(), "\n  "+tc.levelLine+"\n")
			} else if strings.Contains(h.stdout.String(), "\n  level ") {
				t.Fatalf("unexpected level: %s", h.stdout.String())
			}
		})
	}
}

func TestInteractiveDispatchOlderOperator(t *testing.T) {
	h := newHarness(t)
	dispatchCaller(h)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method != http.MethodGet || r.URL.Path != apiv1.SessionRaisePath(callerSession) {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeTestJSON(w, http.StatusOK, apiv1.RaiseStatus{Name: callerSession, Depth: "1"})
	}
	serveDispatchCaller(h, nil)
	h.mustRun(ExitUsage, "haynes-ops", "--interactive", "--wait=0")
	contains(t, "preflight diagnostic", h.stderr.String(), "level 2", "--allow-no-workers")
}

func TestInteractiveRestoreDispatchPreflight(t *testing.T) {
	h := newHarness(t)
	dispatchCaller(h)
	const stamp = "20261006-2104"
	serveRescues(h, apiv1.RescueList{Rescues: []apiv1.Rescue{rescueAt(stamp, repoWith("haynes-ops"))}})
	serveDispatchCaller(h, &apiv1.SessionDispatch{Level: 1, MayStartSessions: true})
	h.mustRun(ExitUsage, "rescue", "restore", rescueSession+"/"+stamp, "--local")
	assertNoCreate(t, h)
	contains(t, "restore warning", h.stderr.String(), "level 2", "--allow-no-workers")
}

func TestRCAndThreadDispatchPreflight(t *testing.T) {
	for _, command := range []string{"rc", "thread"} {
		t.Run(command, func(t *testing.T) {
			h := newHarness(t)
			dispatchCaller(h)
			rcServe(h, http.StatusCreated, func(int) apiv1.Session { return rcView(5) }, http.StatusAccepted)
			serveDispatchCaller(h, &apiv1.SessionDispatch{Level: 1, MayStartSessions: true})
			args := rcArgs(h)
			args[0] = command
			h.mustRun(ExitFailed, args...)
			reqs := h.api.requests()
			if len(reqs) != 1 || reqs[0].method != http.MethodGet {
				t.Fatalf("preflight should only read the caller: %v", reqs)
			}
			contains(t, "diagnostic", h.stderr.String(), "level 2", "--allow-no-workers")
			contains(t, "launch result", h.stdout.String(), `"code":"lead_cannot_dispatch"`)
			wantExit := ExitOK
			if command == "thread" {
				wantExit = ExitPending // a registered link does not prove a first response
			}
			h.mustRun(wantExit, append(args, "--allow-no-workers")...)
			reqs = h.api.requests()
			if len(reqs) < 3 || reqs[2].method != http.MethodPost || reqs[2].path != apiv1.SessionsPath {
				t.Fatalf("override should reach create: %v", reqs)
			}
			contains(t, "create level", h.stderr.String(), "Session level 2.")
		})
	}
}

func TestShowSessionDispatch(t *testing.T) {
	for _, tc := range []struct {
		level int
		can   bool
		want  string
	}{
		{level: 0, can: true, want: "yes"},
		{level: 2, want: "no"},
		{level: 2, can: true, want: "yes"},
		{level: 3, want: "no"},
	} {
		t.Run(fmt.Sprintf("%d/%s", tc.level, tc.want), func(t *testing.T) {
			h := newHarness(t)
			h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
				s := testSession("child", "Running")
				if r.URL.Query().Get(apiv1.SessionDispatchQuery) == apiv1.SessionDispatchV1 {
					s.Dispatch = &apiv1.SessionDispatch{Level: tc.level, MayStartSessions: tc.can}
				}
				writeTestJSON(w, http.StatusOK, s)
			}
			h.mustRun(ExitOK, "show", "child")
			normalized := strings.Join(strings.Fields(h.stdout.String()), " ")
			contains(t, "show output", normalized, fmt.Sprintf("level: %d may start sessions: %s", tc.level, tc.want))
			for _, flags := range [][]string{{"-o", "json"}, {"--json", "--once"}} {
				h.mustRun(ExitOK, append([]string{"show", "child"}, flags...)...)
				if strings.Contains(h.stdout.String(), `"dispatch"`) {
					t.Fatalf("JSON show opted into the text view: %s", h.stdout.String())
				}
			}
		})
	}
}
