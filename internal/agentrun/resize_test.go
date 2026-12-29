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
		switch {
		case req == (apiv1.ResizeSessionRequest{Size: "L"}):
			writeTestJSON(w, http.StatusOK, result)
		case req == (apiv1.ResizeSessionRequest{Home: "40Gi"}):
			result.Home = &apiv1.HomeResize{Storage: "40Gi", State: "Pending"}
			writeTestJSON(w, http.StatusAccepted, result)
		case req.OperationCount() == 1 && req.Resources != nil && *req.Resources == (apiv1.ComputeResourceChoices{CPU: "6000m", Memory: "16Gi", Tmp: "32Gi"}):
			result.Resources = &apiv1.ComputeResourceChoices{CPU: "6", Memory: "16Gi", Tmp: "32Gi"}
			writeTestJSON(w, http.StatusOK, result)
		default:
			t.Errorf("unexpected resize request %+v", req)
			w.WriteHeader(http.StatusBadRequest)
		}
	}
	h.mustRun(ExitOK, "resize", name, "--size", "L")
	contains(t, "stdout", h.stdout.String(), "will use size L on its next resume")
	h.mustRun(ExitOK, "resize", name, "--home", "40Gi", "-o", "json")
	contains(t, "stdout", h.stdout.String(), "existing-uid", "40Gi", "Pending")
	h.mustRun(ExitOK, "resize", name, "--cpu", "6000m", "--memory", "16Gi", "--tmp", "32Gi")
	contains(t, "stdout", h.stdout.String(), "CPU 6, memory 16Gi, /tmp 32Gi")
	h.mustRun(ExitUsage, "resize", name, "--size", "L", "--home", "40Gi")
	h.mustRun(ExitUsage, "resize", name, "--size", "L", "--cpu", "6")
	h.mustRun(ExitUsage, "resize", name, "--home", "40Gi", "--memory", "16Gi")
	h.mustRun(ExitUsage, "resize", name, "--cpu", "6", "--cpu", "7")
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
			s.HomeClaim = &apiv1.HomeClaimResources{Request: "40Gi", Capacity: "20Gi", ResizeErrors: []string{"ControllerResizeError"}}
			s.RequestedResourcesUnknown = "The resource templates could not be read."
		}
		writeTestJSON(w, http.StatusOK, s)
	}
	h.mustRun(ExitOK, "show", showOnceSession().Name)
	contains(t, "stdout", h.stdout.String(), "current pod size:", "40Gi (Requested)", "HOME claim request:", "HOME claim capacity:",
		"20Gi", "ControllerResizeError", "Unknown. The resource templates could not be read.")
	h.mustRun(ExitOK, "show", showOnceSession().Name, "--json", "--once")
	var raw map[string]any
	if err := json.Unmarshal(h.stdout.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, pod := raw["podSize"]; pod || raw["homeResize"] != nil || raw["homeClaim"] != nil || raw["requestedResourcesUnknown"] != nil || raw["size"] != "L" {
		t.Fatalf("strict show received resize details: %s", h.stdout.String())
	}
}

func TestShowNamesMissingRecordedHome(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		s := showOnceSession()
		s.HomeClaim = &apiv1.HomeClaimResources{UnavailableReason: "The recorded HOME claim home-" + s.Name + " is gone. The session needs HOME recovery before it can start."}
		writeTestJSON(w, http.StatusOK, s)
	}
	h.mustRun(ExitOK, "show", showOnceSession().Name)
	contains(t, "stdout", h.stdout.String(), "HOME claim:", "home-"+showOnceSession().Name+" is gone")
}

func TestExactResizeReceiptMustCoverAllFields(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, apiv1.ResizeSessionResult{
			Name: name, SessionUID: "existing-uid", Size: "M", Resources: &apiv1.ComputeResourceChoices{Memory: "16Gi"},
		})
	}
	h.mustRun(ExitUnconfirmed, "resize", name, "--cpu", "6", "--memory", "16Gi")
	if len(h.api.requests()) != 1 {
		t.Fatal("incomplete resize receipt triggered another write")
	}
}
