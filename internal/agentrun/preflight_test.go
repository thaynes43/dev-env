package agentrun

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/version"
)

const (
	preflightAstra     = "gpt-6.3-astra"
	preflightNewDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	preflightOldDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func preflightFixture() (launchPreflightInput, launchPreflightReads, launchPreflightSource) {
	in := launchPreflightInput{agent: "codex", model: preflightAstra, effort: "medium",
		project: "hass-sandbox", profile: "workbench", mode: "task"}
	reads := launchPreflightReads{
		operator: apiv1.LaunchPreflight{
			Version: apiv1.LaunchPreflightVersion, OperatorVersion: "fixture", OperatorCommit: "abcdef",
			AgentImage: "ghcr.io/thaynes43/dev-env:2.200.0@" + preflightNewDigest, TemplateRevision: "current",
			Model:   launchFact(apiv1.PreflightReady, "The fixture operator accepts the model."),
			Profile: launchFact(apiv1.PreflightReady, "The new session would use profile \"workbench\"."),
			Project: launchFact(apiv1.PreflightReady, "Project \"hass-sandbox\" and repository \"hass-sandbox\" are eligible."),
			Host:    launchFact(apiv1.PreflightReady, "This launch needs no existing host."),
		},
		fleet: apiv1.Fleet{Revision: "current"},
	}
	source := launchPreflightSource{
		client: version.Info{Version: "fixture", Commit: "abcdef"},
		validateCodex: func(id, effort string) error {
			if id != preflightAstra || effort != "medium" {
				return errors.New("refused by fixture")
			}
			return nil
		},
		agent:  protocol.CodexCatalog{Version: "fixture-agent", Models: []string{preflightAstra}},
		helper: protocol.CodexCatalog{Version: "fixture-helper", Models: []string{preflightAstra}},
		installedCatalog: func(digest string) protocol.CodexCatalog {
			switch digest {
			case preflightNewDigest:
				return protocol.CodexCatalog{Version: "fixture-agent", Models: []string{preflightAstra}}
			case preflightOldDigest:
				return protocol.CodexCatalog{Version: "fixture-old", Models: []string{"fixture-earlier-id"}}
			default:
				return protocol.CodexCatalog{}
			}
		},
	}
	return in, reads, source
}

func requirePreflightCheck(t *testing.T, report launchPreflightReport, id, state string, reason ...string) {
	t.Helper()
	for _, check := range report.Checks {
		if check.ID != id {
			continue
		}
		if check.State != state {
			t.Fatalf("%s state = %q, want %q: %s", id, check.State, state, check.Reason)
		}
		contains(t, id, check.Reason, reason...)
		return
	}
	t.Errorf("missing preflight check %s", id)
}

func TestLaunchPreflightExactAstraFixtures(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*launchPreflightInput, *launchPreflightReads, *launchPreflightSource)
		exit     int
		id       string
		state    string
		reasons  []string
		allModel bool
	}{
		{
			name: "today refuses the exact model", exit: ExitFailed,
			mutate: func(_ *launchPreflightInput, _ *launchPreflightReads, s *launchPreflightSource) {
				s.validateCodex = protocol.ValidateCodexEffort
			},
			id: "model.permitted", state: apiv1.PreflightNotReady, reasons: []string{preflightAstra},
		},
		{
			name: "permitted but missing from agent pin", exit: ExitFailed,
			mutate: func(_ *launchPreflightInput, _ *launchPreflightReads, s *launchPreflightSource) {
				s.agent.Models = []string{"fixture-earlier-id"}
			},
			id: "model.qualified.agent", state: apiv1.PreflightNotReady, reasons: []string{preflightAstra, "fixture-agent"},
		},
		{
			name: "source is qualified but installed revision is old", exit: ExitFailed,
			mutate: func(_ *launchPreflightInput, r *launchPreflightReads, _ *launchPreflightSource) {
				r.operator.AgentImage = "ghcr.io/thaynes43/dev-env:2.199.0@" + preflightOldDigest
				r.operator.TemplateRevision, r.fleet.Revision = "old", "old"
			},
			id: "model.installed", state: apiv1.PreflightNotReady, reasons: []string{preflightAstra, "fixture-old"},
		},
		{
			name: "model facts ready but reserved host absent", exit: ExitFailed, allModel: true,
			mutate: func(in *launchPreflightInput, r *launchPreflightReads, _ *launchPreflightSource) {
				in.mode, in.host, in.name, in.coordinator = "thread", "reserved-workbench", "design", true
				r.operator.HostImage = r.operator.AgentImage // A fixture reports model evidence independently of reservation.
				r.operator.Host = launchFact(apiv1.PreflightNotReady, "The requested workbench host reservation is absent.")
			},
			id: "host", state: apiv1.PreflightNotReady, reasons: []string{"reservation is absent"},
		},
		{
			name: "agent pin qualified and helper pin lacks the model", exit: ExitFailed,
			mutate: func(_ *launchPreflightInput, _ *launchPreflightReads, s *launchPreflightSource) {
				s.helper.Models = []string{"fixture-earlier-id"}
			},
			id: "model.qualified.loginHelper", state: apiv1.PreflightNotReady, reasons: []string{"fixture-helper", "sign-in", "agent image serves the model"},
		},
		{name: "every prerequisite satisfied", exit: ExitOK, allModel: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in, reads, source := preflightFixture()
			if tc.mutate != nil {
				tc.mutate(&in, &reads, &source)
			}
			report := buildLaunchPreflight(in, reads, source)
			if report.exitCode() != tc.exit {
				t.Fatalf("exit = %d, want %d: %+v", report.exitCode(), tc.exit, report)
			}
			if tc.id != "" {
				requirePreflightCheck(t, report, tc.id, tc.state, tc.reasons...)
			}
			if tc.allModel {
				for _, id := range []string{"model.permitted", "model.qualified.agent", "model.qualified.loginHelper", "model.installed"} {
					requirePreflightCheck(t, report, id, apiv1.PreflightReady, preflightAstra)
				}
			}
			if tc.id == "model.qualified.loginHelper" {
				requirePreflightCheck(t, report, "model.qualified.agent", apiv1.PreflightReady, "used for inference")
			}
			for _, check := range report.Checks {
				for _, phrase := range []string{"fixture-earlier-id", "instead", "fallback", "try --model", "try --profile", "try --host"} {
					if strings.Contains(check.Reason, phrase) {
						t.Errorf("%s offers a substitute: %s", check.ID, check.Reason)
					}
				}
			}
		})
	}
}

func TestLaunchPreflightCannotInferPhoneVisibilityFromPairingCode(t *testing.T) {
	in, reads, source := preflightFixture()
	in.mode, in.project, in.profile, in.host = "thread", "", "dev", "selected-host"
	reads.operator.HostImage = reads.operator.AgentImage
	reads.host = apiv1.Session{
		Name: in.host, Agent: "codex", Mode: "remote", Phase: "Running",
		Dispatch:      &apiv1.SessionDispatch{Level: 2},
		RemoteControl: &apiv1.RemoteControl{State: protocol.CodexRemoteCodeIssued},
	}
	report := buildLaunchPreflight(in, reads, source)
	requirePreflightCheck(t, report, "pairing", apiv1.PreflightReady, "code was issued")
	requirePreflightCheck(t, report, "phone", apiv1.PreflightUnknown, "no read for what the phone can see")
	if report.exitCode() != exitPreflightUnknown {
		t.Fatalf("expected unknown to exit %d: %+v", exitPreflightUnknown, report)
	}
	for _, check := range report.Checks {
		if check.ID != "phone" && check.State != apiv1.PreflightReady {
			t.Errorf("expected only phone to be unknown: %+v", check)
		}
	}
}

func TestLaunchPreflightUnverifiedDigestIsUnknown(t *testing.T) {
	in, reads, source := preflightFixture()
	reads.operator.AgentImage = "ghcr.io/thaynes43/dev-env:2.200.0@sha256:" + strings.Repeat("c", 64)
	report := buildLaunchPreflight(in, reads, source)
	requirePreflightCheck(t, report, "model.installed", apiv1.PreflightUnknown, "no Codex catalog evidence")
	if report.exitCode() != exitPreflightUnknown {
		t.Fatalf("unexpected exit: %+v", report)
	}
}

func TestLaunchPreflightUsesOnlyReadsAndFormatsResults(t *testing.T) {
	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			h := newHarness(t)
			_, reads, _ := preflightFixture()
			reads.operator.CallerSession = callerSession
			h.api.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
				if r.Method != http.MethodGet || len(body) != 0 {
					t.Errorf("non-read request: %s %s", r.Method, r.URL.Path)
				}
				switch r.URL.Path {
				case apiv1.LaunchPreflightPath:
					q := r.URL.Query()
					for key, want := range map[string]string{"model": preflightAstra, "effort": "medium",
						"agent": "codex", "mode": "task", "project": "hass-sandbox", "repo": "hass-sandbox", "profile": "workbench"} {
						if q.Get(key) != want {
							t.Errorf("%s = %q, want %q", key, q.Get(key), want)
						}
					}
					writeTestJSON(w, http.StatusOK, reads.operator)
				case apiv1.FleetPath:
					writeTestJSON(w, http.StatusOK, reads.fleet)
				default:
					t.Errorf("unexpected read: %s", r.URL.Path)
				}
			}
			serveDispatchCaller(h, &apiv1.SessionDispatch{Level: 1, MayStartSessions: true})
			args := []string{"preflight", "--agent", "codex", "--model", preflightAstra, "--effort", "medium",
				"--project", "hass-sandbox", "--profile", "workbench", "hass-sandbox"}
			if format == "json" {
				args = append(args, "-o", format)
			}
			h.mustRun(ExitFailed, args...)
			if len(h.ran) != 0 || len(h.api.requests()) != 3 {
				t.Fatalf("requests = %v, subprocesses = %v", h.api.requests(), h.ran)
			}
			if format == "json" {
				var report launchPreflightReport
				if err := json.Unmarshal(h.stdout.Bytes(), &report); err != nil || report.Version != apiv1.LaunchPreflightVersion || report.Note != preflightNote {
					t.Fatalf("unexpected report: %v, %s", err, h.stdout.String())
				}
				requirePreflightCheck(t, report, "model.permitted", apiv1.PreflightNotReady, preflightAstra)
				requirePreflightCheck(t, report, "dispatch", apiv1.PreflightReady, "level 2", "cannot start sessions")
			} else {
				contains(t, "preflight", h.stdout.String(), "model.permitted: not ready", preflightAstra, preflightNote)
			}
		})
	}
}

func TestLaunchPreflightOlderOperatorAndReadDenial(t *testing.T) {
	for _, tc := range []struct {
		code  int
		paths []string
	}{
		{http.StatusNotFound, []string{apiv1.LaunchPreflightPath, apiv1.FleetPath}},
		{http.StatusForbidden, []string{apiv1.LaunchPreflightPath}},
	} {
		h := newHarness(t)
		h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if r.URL.Path == apiv1.FleetPath {
				writeTestJSON(w, http.StatusOK, apiv1.Fleet{Revision: "older-fleet"})
				return
			}
			w.WriteHeader(tc.code)
		}
		h.mustRun(exitPreflightUnknown, "preflight", "--agent", "codex", "--model", protocol.CodexCoordinatorModel, "--project", "hass-sandbox")
		var paths []string
		for _, req := range h.api.requests() {
			paths = append(paths, req.path)
		}
		if !slices.Equal(paths, tc.paths) {
			t.Fatalf("status %d: paths = %v, want %v", tc.code, paths, tc.paths)
		}
		contains(t, "older or denied preflight", h.stdout.String(), "model.permitted: unknown", "project: unknown")
	}
}

func TestLaunchPreflightRequiresExistingToken(t *testing.T) {
	h := newHarness(t)
	delete(h.vars, envTokenFile)
	h.mustRun(exitPreflightUnknown, "preflight", "--agent", "codex", "--model", protocol.CodexCoordinatorModel, "--project", "hass-sandbox")
	if len(h.api.requests()) > 0 || len(h.ran) > 0 {
		t.Fatal("preflight tried to acquire credentials")
	}
}

func TestLaunchPreflightOlderOperatorStillReadsHostStatus(t *testing.T) {
	h := newHarness(t)
	const host = "selected-host"
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case apiv1.LaunchPreflightPath:
			w.WriteHeader(http.StatusNotFound)
		case apiv1.FleetPath:
			writeTestJSON(w, http.StatusOK, apiv1.Fleet{Revision: "older-fleet"})
		case apiv1.SessionPath(host):
			writeTestJSON(w, http.StatusOK, apiv1.Session{
				Name: host, UID: "older-host", Agent: "codex", Mode: "remote", Phase: "Running",
				Dispatch:      &apiv1.SessionDispatch{Level: 1, MayStartSessions: true},
				RemoteControl: &apiv1.RemoteControl{State: protocol.CodexRemoteCodeIssued},
			})
		default:
			t.Errorf("unexpected read %s", r.URL.Path)
		}
	}
	h.mustRun(exitPreflightUnknown, "preflight", "--agent", "codex", "--host", host,
		"--model", protocol.CodexCoordinatorModel, "--effort", protocol.CodexCoordinatorEffort)
	contains(t, "legacy host status", h.stdout.String(), "dispatch: ready", "pairing: ready", "phone: unknown", "model.installed: unknown")
}
