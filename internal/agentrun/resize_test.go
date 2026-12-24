package agentrun

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestResizeCommand(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, raw []byte) {
		if r.Method != http.MethodPost || r.URL.Path != apiv1.SessionResizePath(name) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req apiv1.ResizeSessionRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result := apiv1.ResizeSessionResult{Name: name, SessionUID: "existing-uid", Size: "L"}
		switch req {
		case (apiv1.ResizeSessionRequest{Size: "L"}):
			writeTestJSON(w, http.StatusOK, result)
		case (apiv1.ResizeSessionRequest{Home: "40Gi"}):
			result.Home = &apiv1.HomeResize{Storage: "40Gi", State: "Pending"}
			writeTestJSON(w, http.StatusAccepted, result)
		default:
			t.Errorf("unexpected resize request %+v", req)
			w.WriteHeader(http.StatusBadRequest)
		}
	}
	h.mustRun(ExitOK, "resize", name, "--size", "L")
	contains(t, "stdout", h.stdout.String(), "will use size L on its next resume")
	h.mustRun(ExitOK, "resize", name, "--home", "40Gi", "-o", "json")
	contains(t, "stdout", h.stdout.String(), "existing-uid", "40Gi", "Pending")
	h.mustRun(ExitUsage, "resize", name, "--size", "L", "--home", "40Gi")
}

func TestResizeDoesNotResendAnUnconfirmedWrite(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		apiError(w, http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The outcome is unavailable.")
	}
	h.mustRun(ExitUnconfirmed, "resize", name, "--size", "L")
	if len(h.api.requests()) != 1 || len(h.sleeps) != 0 {
		t.Fatal("unconfirmed resize was retried")
	}
}

func TestShowResizeDetailsOptIn(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		s := showOnceSession()
		s.Size = "L"
		if r.URL.Query().Get(apiv1.SessionResizeQuery) == apiv1.SessionResizeV1 {
			s.PodSize = "S"
			s.HomeResize = &apiv1.HomeResize{Storage: "40Gi", State: "Requested"}
		}
		writeTestJSON(w, http.StatusOK, s)
	}
	h.mustRun(ExitOK, "show", showOnceSession().Name)
	contains(t, "stdout", h.stdout.String(), "current pod size:", "40Gi (Requested)")
	h.mustRun(ExitOK, "show", showOnceSession().Name, "--json", "--once")
	var raw map[string]any
	if err := json.Unmarshal(h.stdout.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, pod := raw["podSize"]; pod || raw["homeResize"] != nil || raw["size"] != "L" {
		t.Fatalf("strict show received resize details: %s", h.stdout.String())
	}
}
