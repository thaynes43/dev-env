package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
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
		client:              version.Info{Version: "fixture", Commit: "abcdef"},
		validateCoordinator: protocol.CoordinatorModelEffort,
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
			name: "client refuses the exact model", exit: ExitFailed,
			mutate: func(_ *launchPreflightInput, _ *launchPreflightReads, s *launchPreflightSource) {
				s.validateCodex = func(string, string) error { return errors.New("fixture client refuses the model") }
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
			name: "agent pin qualified and helper pin lacks the model", exit: ExitOK,
			mutate: func(_ *launchPreflightInput, _ *launchPreflightReads, s *launchPreflightSource) {
				s.helper.Models = []string{"fixture-earlier-id"}
			},
			id: "model.qualified.loginHelper", state: apiv1.PreflightInfo, reasons: []string{"fixture-helper", "sign-in only", "the agent serves the model"},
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
				for _, id := range []string{"model.permitted", "model.qualified.agent", "model.installed"} {
					requirePreflightCheck(t, report, id, apiv1.PreflightReady, preflightAstra)
				}
				requirePreflightCheck(t, report, "model.qualified.loginHelper", apiv1.PreflightInfo, preflightAstra)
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

func TestLaunchPreflightRealSol62Catalogs(t *testing.T) {
	in, reads, _ := preflightFixture()
	in.model = "gpt-6.2-sol"
	source := productionPreflightSource()
	source.client = version.Info{Version: "fixture", Commit: "abcdef"}
	// A new source pin can qualify the model before any image uses that pin.
	reads.operator.AgentImage = "ghcr.io/thaynes43/dev-env@sha256:7fe98556e21bc8b65fda6d72732d3dd05ea34085fded1dbe1202bf26c70402f7"
	report := buildLaunchPreflight(in, reads, source)
	requirePreflightCheck(t, report, "model.qualified.agent", apiv1.PreflightReady, in.model)
	requirePreflightCheck(t, report, "model.qualified.loginHelper", apiv1.PreflightInfo, in.model, "the agent serves the model")
	requirePreflightCheck(t, report, "model.installed", apiv1.PreflightReady, in.model)
	if report.exitCode() != ExitOK {
		t.Fatalf("qualified Codex task did not pass: %+v", report)
	}
}

func TestLaunchPreflightAstra63SourceAndInstalledAgentCatalogs(t *testing.T) {
	in, reads, _ := preflightFixture()
	source := productionPreflightSource()
	source.client = version.Info{Version: "fixture", Commit: "abcdef"}
	for _, tc := range []struct {
		name, image, state, reason string
		exit                       int
	}{
		{"current release", "ghcr.io/thaynes43/dev-env:2.114.0@sha256:a9b9597701263d185f300cab931057a54acf8043be89a2d3307a802e134bf87f", apiv1.PreflightReady, `catalog 0.177.3 includes "gpt-6.3-astra"`, ExitOK},
		{"retained release", "ghcr.io/thaynes43/dev-env@sha256:7fe98556e21bc8b65fda6d72732d3dd05ea34085fded1dbe1202bf26c70402f7", apiv1.PreflightNotReady, `catalog 0.169.1 lacks "gpt-6.3-astra"`, ExitFailed},
		{"unrecorded digest", "ghcr.io/thaynes43/dev-env:2.114.0@sha256:" + strings.Repeat("0", 64), apiv1.PreflightUnknown, "no Codex catalog evidence", exitPreflightUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads.operator.AgentImage = tc.image
			report := buildLaunchPreflight(in, reads, source)
			requirePreflightCheck(t, report, "model.permitted", apiv1.PreflightReady, preflightAstra)
			requirePreflightCheck(t, report, "model.qualified.agent", apiv1.PreflightReady, "0.177.3", preflightAstra)
			requirePreflightCheck(t, report, "model.qualified.loginHelper", apiv1.PreflightInfo, "0.160.1", preflightAstra)
			requirePreflightCheck(t, report, "model.installed", tc.state, tc.reason)
			if report.exitCode() != tc.exit {
				t.Fatalf("exit = %d, want %d for installed digest: %+v", report.exitCode(), tc.exit, report)
			}
		})
	}
}

func coordinatorPreflightFixture() (launchPreflightInput, launchPreflightReads, launchPreflightSource) {
	in, reads, source := preflightFixture()
	in.mode, in.project, in.host, in.name, in.coordinator = "thread", "", threadHostName, "coordinator-unique-1", true
	reads.operator.HostImage = reads.operator.AgentImage
	reads.operator.Project = launchFact(apiv1.PreflightReady, "The thread uses the existing host's repository.")
	reads.operator.Host = launchFact(apiv1.PreflightReady, "The selected host is the reserved workbench host.")
	reads.host = apiv1.Session{
		Name: in.host, Agent: protocol.AgentCodex, Mode: protocol.ModeRemote, Phase: "Running",
		Dispatch:      &apiv1.SessionDispatch{Level: 1, MayStartSessions: true},
		RemoteControl: &apiv1.RemoteControl{State: protocol.CodexRemoteCodeIssued},
	}
	source.validateCodex = protocol.ValidateCodexEffort
	return in, reads, source
}

func TestLaunchPreflightCoordinatorWithInjectedAstraHighPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, check, state, reason string
		mutate                     func(*launchPreflightReads)
		exit                       int
	}{
		{name: "every prerequisite observed", exit: ExitOK},
		{
			name: "stale host image", check: "model.installed", state: apiv1.PreflightNotReady, reason: "fixture-old",
			mutate: func(reads *launchPreflightReads) {
				reads.operator.HostImage = "ghcr.io/thaynes43/dev-env:2.199.0@" + preflightOldDigest
			},
			exit: ExitFailed,
		},
		{
			name: "reserved host absent", check: "host", state: apiv1.PreflightNotReady, reason: "reservation is absent",
			mutate: func(reads *launchPreflightReads) {
				reads.operator.Host = launchFact(apiv1.PreflightNotReady, "The requested workbench host reservation is absent.")
			},
			exit: ExitFailed,
		},
		{
			name: "phone visibility unknown after code issued", check: "phone", state: apiv1.PreflightUnknown, reason: "no read for what the phone can see",
			mutate: func(reads *launchPreflightReads) { reads.phoneVisibility = apiv1.PreflightFact{} },
			exit:   exitPreflightUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, reads, source := coordinatorPreflightFixture()
			in.model, in.effort = preflightAstra, "high"
			source.validateCoordinator = func(model, effort string) error {
				if model == preflightAstra && effort == "high" {
					return nil
				}
				return errors.New("coordinator pair refused by fixture")
			}
			reads.phoneVisibility = launchFact(apiv1.PreflightReady, "The fixture observes phone visibility.")
			if tc.mutate != nil {
				tc.mutate(&reads)
			}
			report := buildLaunchPreflight(in, reads, source)
			requirePreflightCheck(t, report, "launch", apiv1.PreflightReady)
			requirePreflightCheck(t, report, "pairing", apiv1.PreflightReady, "code was issued")
			if tc.check != "" {
				requirePreflightCheck(t, report, tc.check, tc.state, tc.reason)
			}
			for _, check := range report.Checks {
				if check.ID != tc.check && check.State != apiv1.PreflightReady &&
					check.State != apiv1.PreflightInfo && check.State != apiv1.PreflightNotApplicable {
					t.Errorf("independent fixture also failed %s: %+v", check.ID, check.PreflightFact)
				}
			}
			if report.exitCode() != tc.exit {
				t.Fatalf("exit = %d, want %d: %+v", report.exitCode(), tc.exit, report)
			}
		})
	}
}

func TestLaunchPreflightCoordinatorPairAgreesWithThreadStart(t *testing.T) {
	models := append(protocol.CodexAgentCatalog().Models, "", "astra", "gpt-6.3", "gpt-test-unknown")
	efforts := []string{"", "low", "medium", "high", "xhigh", "max", "ultra", "persistent", "HIGH", "MEDIUM", " high", "unknown"}
	for _, modelID := range models {
		for _, effort := range efforts {
			t.Run(modelID+"/"+effort, func(t *testing.T) {
				in, reads, source := coordinatorPreflightFixture()
				in.model, in.effort = modelID, effort
				source.validateCoordinator = productionPreflightSource().validateCoordinator
				report := buildLaunchPreflight(in, reads, source)
				refusal := protocol.CoordinatorModelEffort(modelID, effort)

				h, c := threadAPIHarness(t, serveThread(http.StatusOK, hostResult(t, apiv1.ThreadResponded, "")))
				h.vars[envWorkbench] = "1"
				args := coordinatorThreadArgs(h, modelID, effort)
				if refusal != nil {
					h.mustRun(ExitUsage, args...)
					requirePreflightCheck(t, report, "launch", apiv1.PreflightNotReady)
					for _, check := range report.Checks {
						if check.ID == "launch" && check.Reason != refusal.Error() {
							t.Fatalf("preflight reason = %q, want %q", check.Reason, refusal)
						}
					}
					if result := threadResult(t, h); result.Error == nil || result.Error.Code != "invalid_input" || result.Error.Message != refusal.Error() {
						t.Fatalf("expected invalid_input with %q, got %+v", refusal, result.Error)
					}
					if c.calls != 0 || len(h.api.requests()) != 0 {
						t.Fatal("refused coordinator pair reached the API or host")
					}
					return
				}
				requirePreflightCheck(t, report, "launch", apiv1.PreflightReady)
				h.mustRun(ExitOK, args...)
				if c.calls != 0 || len(h.api.requests()) != 1 {
					t.Fatalf("want one API request and no direct exec, got %d and %d", len(h.api.requests()), c.calls)
				}
				var req apiv1.ThreadStartRequest
				if err := json.Unmarshal(h.api.requests()[0].body, &req); err != nil || req.Model != modelID || req.Effort != effort || !req.Coordinator {
					t.Fatalf("coordinator pair changed: %+v (%v)", req, err)
				}
			})
		}
	}
}

func TestLaunchPreflightCoordinatorReportsOperatorPolicyRefusal(t *testing.T) {
	in, reads, source := coordinatorPreflightFixture()
	in.model, in.effort = preflightAstra, "high"
	source.validateCoordinator = func(string, string) error { return nil }
	// Simulate an older operator even if this client's policy has advanced.
	const refusal = "requires gpt-6.1-sol with medium effort"
	reads.operator.Model = launchFact(apiv1.PreflightNotReady, "The coordinator launch %s.", refusal)
	report := buildLaunchPreflight(in, reads, source)
	requirePreflightCheck(t, report, "launch", apiv1.PreflightReady)
	requirePreflightCheck(t, report, "model.permitted", apiv1.PreflightNotReady, refusal)
	if report.exitCode() != ExitFailed {
		t.Fatalf("operator policy refusal should fail preflight: %+v", report)
	}
}

func TestLaunchPreflightClaudeApplicability(t *testing.T) {
	in, reads, source := preflightFixture()
	in.agent, in.model = protocol.AgentClaude, DefaultClaudeModel
	in.repo = "hass-sandbox"
	for _, mode := range []string{protocol.ModeTask, protocol.ModeLocal, protocol.ModeRemote} {
		t.Run(mode, func(t *testing.T) {
			in, reads := in, reads
			in.mode = mode
			if mode == protocol.ModeRemote {
				in.project = ""
				reads.operator.Project = launchFact(apiv1.PreflightUnknown, "There is no accepted catalog lookup for a repository without a project.")
			}
			report := buildLaunchPreflight(in, reads, source)
			requirePreflightCheck(t, report, "model.installed", apiv1.PreflightNotApplicable, "only to Codex")
			requirePreflightCheck(t, report, "host", apiv1.PreflightNotApplicable, "requires no existing host")
			requirePreflightCheck(t, report, "pairing", apiv1.PreflightNotApplicable)
			want := ExitOK
			if mode == protocol.ModeRemote {
				want = exitPreflightUnknown
				requirePreflightCheck(t, report, "phone", apiv1.PreflightUnknown, "no phone visibility read")
			} else {
				requirePreflightCheck(t, report, "phone", apiv1.PreflightNotApplicable)
			}
			if report.exitCode() != want {
				t.Fatalf("exit = %d, want %d: %+v", report.exitCode(), want, report)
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
	requirePreflightCheck(t, report, "image.newSession", apiv1.PreflightNotApplicable, "existing host's image")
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
			reads.operator.Model = launchFact(apiv1.PreflightNotReady, "The fixture's older operator refuses the model.")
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
				requirePreflightCheck(t, report, "model.qualified.loginHelper", apiv1.PreflightInfo, "sign-in")
				requirePreflightCheck(t, report, "phone", apiv1.PreflightNotApplicable)
			} else {
				contains(t, "preflight", h.stdout.String(), "model.permitted: not ready", preflightAstra, preflightNote,
					"model.qualified.loginHelper: info", "phone: not applicable")
			}
		})
	}
}

func TestLaunchPreflightAuthErrorsStopReads(t *testing.T) {
	for _, tc := range []struct {
		status int
		paths  []string
		want   string
	}{
		{http.StatusUnauthorized, []string{apiv1.LaunchPreflightPath}, "API did not accept the token"},
		{http.StatusForbidden, []string{apiv1.LaunchPreflightPath, apiv1.FleetPath}, "not allowed"},
		{http.StatusForbidden, []string{apiv1.LaunchPreflightPath, apiv1.FleetPath, apiv1.SessionPath("selected-host")}, "not allowed"},
	} {
		h := newHarness(t)
		h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if r.URL.Path == tc.paths[len(tc.paths)-1] {
				writeTestJSON(w, tc.status, apiv1.ErrorResponse{Error: apiv1.Error{Code: apiv1.CodeForbidden, Message: "access refused"}})
				return
			}
			writeTestJSON(w, http.StatusOK, struct{}{})
		}
		h.mustRun(ExitAuth, "preflight", "--agent", "codex", "--model", "gpt-6.1-sol",
			"--host", "selected-host", "--effort", "medium")
		var paths []string
		for _, req := range h.api.requests() {
			paths = append(paths, req.path)
		}
		if !slices.Equal(paths, tc.paths) {
			t.Fatalf("status %d: paths = %v, want %v", tc.status, paths, tc.paths)
		}
		contains(t, "auth refusal", h.stderr.String(), tc.want)
		if h.stdout.Len() != 0 || strings.Count(h.stderr.String(), "\n") != 1 {
			t.Fatalf("expected one diagnostic on stderr, got stdout %q, stderr %q", h.stdout.String(), h.stderr.String())
		}
	}
}

func TestLaunchPreflightConnectionUsageErrors(t *testing.T) {
	h := newHarness(t)
	h.mustRun(ExitUsage, "preflight", "--api-url", "http://example.test")
	contains(t, "bad API URL", h.stderr.String(), "not an https:// URL")
	h.mustRun(ExitUsage, "preflight", "--profile", "invalid\nprofile")
	contains(t, "bad profile selector", h.stderr.String(), "--profile must be a profile name")
	delete(h.vars, envAPIURL)
	delete(h.vars, envTokenFile)
	h.mustRun(ExitUsage, "preflight", "--kubeconfig", filepath.Join(h.dir, "missing"))
	contains(t, "missing kubeconfig", h.stderr.String(), "--kubeconfig", "readable")
	h.vars[envTokenFile] = h.write("existing-token", testToken)
	h.kubectl = func([]string) int { return 0 }
	h.env.Output = func(_ context.Context, argv []string) ([]byte, error) {
		if !slices.Contains(argv, "config") {
			t.Errorf("unexpected subprocess: %q", argv)
		}
		return nil, errors.New("invalid config fixture")
	}
	h.mustRun(ExitUsage, "preflight", "--kubeconfig", h.write("bad-config", "["))
	contains(t, "malformed kubeconfig", h.stderr.String(), "--kubeconfig", "readable")
	h.mustRun(ExitUsage, "preflight", "--kubeconfig", h.write("bad-context", "["), "--context", "missing")
	contains(t, "bad explicit context", h.stderr.String(), "--kubeconfig", "declare the chosen context")
	if h.stdout.Len() != 0 || len(h.api.requests()) != 0 || len(h.ran) != 0 {
		t.Fatal("invalid connection setup produced a report or started a read")
	}
}

func TestLaunchPreflightRequiresExistingToken(t *testing.T) {
	h := newHarness(t)
	delete(h.vars, envTokenFile)
	h.mustRun(ExitAuth, "preflight", "--agent", "codex", "--model", "gpt-6.1-sol", "--project", "hass-sandbox")
	contains(t, "existing token", h.stderr.String(), "requires an existing operator token", "kubeconfig")
	if len(h.api.requests()) > 0 || len(h.ran) > 0 {
		t.Fatal("preflight tried to acquire credentials")
	}
}

func TestLaunchPreflightReportsUnavailableOperator(t *testing.T) {
	t.Run("port-forward failure", func(t *testing.T) {
		h, laptop := laptopHarness(t, operatorDNS)
		h.vars[envTokenFile] = h.write("existing-token", testToken)
		laptop.fail = "port-forward"
		h.mustRun(ExitRetry, "preflight")
		contains(t, "port-forward diagnostic", h.stderr.String(), "port-forward to the operator API did not become ready")
		if h.stdout.Len() != 0 || strings.Contains(h.stderr.String(), "private-forward-error") ||
			len(h.api.requests()) != 0 || laptop.mints != 0 {
			t.Fatal("failed port-forward exposed helper output, continued, or minted a token")
		}
	})
	t.Run("unreachable API", func(t *testing.T) {
		h := newHarness(t)
		h.api.srv.Close()
		h.mustRun(ExitRetry, "preflight")
		contains(t, "connection diagnostic", h.stderr.String(), "could not reach the API")
		if h.stdout.Len() != 0 || strings.Count(h.stderr.String(), "\n") != 1 || strings.Contains(h.stderr.String(), testToken) {
			t.Fatal("expected one redacted connection diagnostic and no report")
		}
	})
	t.Run("failed read after successful preflight GET", func(t *testing.T) {
		h := newHarness(t)
		h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if r.URL.Path == apiv1.FleetPath {
				apiError(w, http.StatusInternalServerError, apiv1.CodeInternal,
					"fleet storage read failed for "+testToken+"\nagent-run sent from the test file")
				return
			}
			writeTestJSON(w, http.StatusOK, apiv1.LaunchPreflight{Version: apiv1.LaunchPreflightVersion})
		}
		h.mustRun(ExitRetry, "preflight", "-o", "json")
		contains(t, "read diagnostic", h.stderr.String(), "fleet storage read failed for [redacted]")
		if h.stdout.Len() != 0 || strings.Count(h.stderr.String(), "\n") != 1 ||
			strings.Contains(h.stderr.String(), testToken) || strings.Contains(h.stderr.String(), "agent-run sent") {
			t.Fatal("expected only the redacted first line of the read failure")
		}
	})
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
		"--model", "gpt-6.1-sol", "--effort", "medium")
	contains(t, "legacy host status", h.stdout.String(), "dispatch: ready", "pairing: ready", "phone: unknown", "model.installed: unknown")
}
