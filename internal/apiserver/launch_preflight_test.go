package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestLaunchPreflightAcceptedCatalogAndProfile(t *testing.T) {
	f := newFixture(t)
	bindCatalogFixture(t, f)
	f.tmpl.Profiles["workbench"] = templates.Profile{ServiceAccount: templates.WorkbenchServiceAccount}
	for _, tc := range []struct {
		project, repo, wantState, wantText string
	}{
		{"missing", "", apiv1.PreflightNotReady, "absent from the accepted catalog"},
		{"sample", "", apiv1.PreflightNotReady, "requires --repo to select one of alias, second"},
		{"sample", "arbitrary", apiv1.PreflightNotReady, "requested repository is ineligible"},
		{"sample", "alias", apiv1.PreflightReady, "repository \"alias\" are eligible"},
	} {
		q := url.Values{"agent": {"codex"}, "mode": {"task"}, "model": {"gpt-6.1-sol"},
			"effort": {"medium"}, "project": {tc.project}, "repo": {tc.repo}, "profile": {"workbench"}}
		w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tokHuman, nil)
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		result := decode[apiv1.LaunchPreflight](t, w)
		if result.Project.State != tc.wantState || !strings.Contains(result.Project.Reason, tc.wantText) {
			t.Errorf("%s/%s: %+v, want %q and %q", tc.project, tc.repo, result.Project, tc.wantState, tc.wantText)
		}
		if result.Version != apiv1.LaunchPreflightVersion || result.OperatorVersion == "" ||
			result.AgentImage != f.tmpl.Image || result.TemplateRevision != f.tmpl.Revision() ||
			result.Model.State != apiv1.PreflightReady || result.Profile.State != apiv1.PreflightReady ||
			!strings.Contains(result.Profile.Reason, "\"workbench\"") {
			t.Errorf("unexpected build, model or profile facts: %+v", result)
		}
		if strings.Contains(w.Body.String(), "EXACT_ACCEPTED_RULES") || strings.Contains(w.Body.String(), "actual-source") {
			t.Fatal("preflight exposed catalog content beyond the selected names")
		}
	}
	if f.sessionCount() != 0 {
		t.Fatal("preflight wrote a session")
	}
	if w := f.do(http.MethodPost, apiv1.LaunchPreflightPath, tokHuman, nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("non-GET status = %d", w.Code)
	}
	if w := f.do(http.MethodGet, apiv1.FleetPath, tokHuman, nil); strings.Contains(w.Body.String(), "operatorVersion") || strings.Contains(w.Body.String(), "agentImage") {
		t.Fatal("launch preflight changed the legacy fleet response")
	}
}

func TestLaunchPreflightClaudeFullModelIDs(t *testing.T) {
	// All distinct Claude model IDs observed in AgentSessions on 2026-12-22,
	// plus moving and malformed spellings refused by agent-run.
	for _, tc := range []struct {
		model, refusal string
	}{
		{"claude-fable-5-2", ""},
		{"claude-haiku-4-5", ""},
		{"claude-haiku-5-5", ""},
		{"claude-opus-5-5", ""},
		{"claude-opus-5-6", ""},
		{"claude-sonnet-5-5", ""},
		{"claude-sonnet-5-6", ""},
		{"claude-opus-5-6-latest", "alias that moves with each release"},
		{"claude-sonnet-5-6-latest[1m]", "alias that moves with each release"},
		{"opus", "is an alias"},
		{"claude-opus", "is not a full Claude model id"},
		{"claude-opus-5--6", "is not a full Claude model id"},
		{"claude-opus5", "is not a full Claude model id"},
		{"claude-3", "is not a full Claude model id"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			f := newFixture(t)
			req := task()
			req.Model, req.Effort = tc.model, ""
			q := url.Values{"agent": {"claude"}, "mode": {"task"}, "repo": {req.Repo}, "model": {tc.model}}
			w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tokHuman, nil)
			if w.Code != http.StatusOK {
				t.Fatal(w.Code, w.Body.String())
			}
			verdict := decode[apiv1.LaunchPreflight](t, w).Model
			if f.sessionCount() != 0 {
				t.Fatal("preflight wrote a session")
			}
			w = f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req)
			if tc.refusal == "" {
				if verdict.State != apiv1.PreflightReady || w.Code != http.StatusCreated {
					t.Fatalf("valid full ID refused: %+v, %d %s", verdict, w.Code, w.Body.String())
				}
				created := decode[apiv1.Session](t, w)
				if created.Model != tc.model || f.session(created.Name).Spec.Model != tc.model {
					t.Fatal("full ID was rewritten")
				}
				return
			}
			if verdict.State != apiv1.PreflightNotReady || !strings.Contains(verdict.Reason, tc.refusal) {
				t.Errorf("preflight did not explain the refusal: %+v", verdict)
			}
			e := wantError(t, w, http.StatusUnprocessableEntity, apiv1.CodeInvalid)
			if len(e.Fields) != 1 || e.Fields[0].Field != "model" || !strings.Contains(e.Fields[0].Message, tc.refusal) ||
				f.sessionCount() != 0 {
				t.Fatalf("create did not refuse the model with a field error: %+v", e)
			}
		})
	}
}

func TestLaunchPreflightDoesNotWidenProjectScopeOrProfile(t *testing.T) {
	f := newFixture(t)
	bindCatalogFixture(t, f)
	tok := f.sessionPod("ordinary", "dev", 0)
	q := url.Values{"agent": {"codex"}, "mode": {"task"}, "model": {"gpt-6.1-sol"},
		"project": {"sample"}, "profile": {"workbench"}}
	w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tok, nil)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	result := decode[apiv1.LaunchPreflight](t, w)
	if result.Project.State != apiv1.PreflightUnknown || result.Profile.State != apiv1.PreflightNotReady ||
		result.CallerSession != "ordinary" || strings.Contains(w.Body.String(), "alias, second") {
		t.Fatalf("preflight exposed wider project selection or authorized widening: %+v", result)
	}

	sess := f.session("ordinary")
	raw, _, err := f.srv.Projects.snapshot(context.Background(), f.srv.Live, "sample", "alias")
	if err != nil {
		t.Fatal(err)
	}
	sess.Spec.Repo = "alias"
	sess.Annotations = map[string]string{v1alpha1.AnnotationProjectSnapshot: string(raw)}
	if err := f.c.Update(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	q.Set("profile", "")
	q.Set("repo", "alias")
	w = f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tok, nil)
	result = decode[apiv1.LaunchPreflight](t, w)
	if w.Code != http.StatusOK || result.Project.State != apiv1.PreflightReady ||
		result.Profile.State != apiv1.PreflightReady || !strings.Contains(result.Profile.Reason, "\"dev\"") {
		t.Fatalf("scoped preflight refused the existing project or profile: %d %+v", w.Code, result)
	}
}

func TestLaunchPreflightRepoOnlyProjectIsUnknown(t *testing.T) {
	f := newFixture(t)
	bindCatalogFixture(t, f)
	for _, mode := range []string{protocol.ModeTask, protocol.ModeLocal, protocol.ModeRemote} {
		q := url.Values{"agent": {"claude"}, "mode": {mode}, "repo": {"alias"}}
		w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tokHuman, nil)
		got := decode[apiv1.LaunchPreflight](t, w).Project
		if w.Code != http.StatusOK || got.State != apiv1.PreflightUnknown || !strings.Contains(got.Reason, "without a project") {
			t.Errorf("repo-only %s = %d %+v, want unknown project lookup", mode, w.Code, got)
		}
	}
}

func TestLaunchPreflightRejectsInvalidProfileSelector(t *testing.T) {
	f := newFixture(t)
	for _, mode := range []string{"thread", "task"} {
		q := url.Values{"agent": {"codex"}, "mode": {mode}, "profile": {"injected\nprofile: ready"}}
		if mode == "thread" {
			q.Set("host", "selected-host")
		}
		w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tokHuman, nil)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "injected") {
			t.Fatalf("invalid %s profile returned %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func TestLaunchPreflightBudgetBoundSessionAgreesWithCreate(t *testing.T) {
	for _, agent := range []string{protocol.AgentClaude, protocol.AgentCodex} {
		t.Run(agent, func(t *testing.T) {
			f := newFixture(t)
			bindCatalogFixture(t, f)
			token := f.sessionPod("budget-bound", "dev", 0)
			sess := f.session("budget-bound")
			ctx := context.Background()
			req := coordinatorTask()
			if agent == protocol.AgentCodex {
				req.Agent, req.Model, req.Effort = agent, "gpt-6.1-sol", "medium"
				req.Limits = &apiv1.Limits{Timeout: "1m"}
			}
			raw, _, err := f.srv.Projects.snapshot(ctx, f.srv.Live, req.Project, req.Repo)
			if err != nil {
				t.Fatal(err)
			}
			sess.Spec.Repo = req.Repo
			sess.Annotations = map[string]string{
				v1alpha1.AnnotationProjectSnapshot: string(raw),
				TaskBudgetUIDAnnotation:            "fixture-budget",
			}
			if err := f.c.Update(ctx, sess); err != nil {
				t.Fatal(err)
			}

			q := url.Values{"agent": {req.Agent}, "mode": {req.Mode}, "model": {req.Model},
				"effort": {req.Effort}, "project": {req.Project}, "repo": {req.Repo}, "profile": {req.Profile}}
			w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), token, nil)
			result := decode[apiv1.LaunchPreflight](t, w)
			if w.Code != http.StatusOK || result.Model.State != apiv1.PreflightReady || result.Project.State != apiv1.PreflightReady ||
				result.Profile.State != apiv1.PreflightNotReady || !strings.Contains(result.Profile.Reason, "budget-bound session") {
				t.Fatalf("budget-bound preflight = %d %+v", w.Code, result)
			}

			w = f.do(http.MethodPost, apiv1.SessionsPath, token, req)
			refusal := wantError(t, w, http.StatusForbidden, apiv1.CodeForbidden)
			if !strings.Contains(refusal.Message, "first task-budget pilot dispatches direct host children only") || f.sessionCount() != 1 {
				t.Fatalf("create did not refuse at the task-budget gate: %+v", refusal)
			}
		})
	}
}

func TestLaunchPreflightSessionChildLimit(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason string
		count               int
		listErr             error
	}{
		{"below limit", apiv1.PreflightReady, `profile "dev"`, maxRunningChildrenPerAgent - 1, nil},
		{"at limit", apiv1.PreflightNotReady, fmt.Sprintf("%d unfinished children for the requested agent (limit %d)", maxRunningChildrenPerAgent, maxRunningChildrenPerAgent), maxRunningChildrenPerAgent, nil},
		{"read error", apiv1.PreflightUnknown, "could not count this session's unfinished children", 0, errors.New("fixture list failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureWith(t, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, children := list.(*v1alpha1.AgentSessionList); children && tc.listErr != nil {
						return tc.listErr
					}
					return c.List(ctx, list, opts...)
				},
			})
			token := f.sessionPod("parent", "dev", 0)
			req := task()
			for range tc.count {
				w := f.do(http.MethodPost, apiv1.SessionsPath, token, req)
				if w.Code != http.StatusCreated {
					t.Fatalf("create fixture child: %d %s", w.Code, w.Body)
				}
			}
			q := url.Values{"agent": {req.Agent}, "mode": {req.Mode}, "model": {req.Model}, "effort": {req.Effort}, "repo": {req.Repo}}
			w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), token, nil)
			got := decode[apiv1.LaunchPreflight](t, w).Profile
			if w.Code != http.StatusOK || got.State != tc.state || !strings.Contains(got.Reason, tc.reason) {
				t.Fatalf("profile = %d %+v, want %s with %q", w.Code, got, tc.state, tc.reason)
			}
			if tc.count == maxRunningChildrenPerAgent {
				w = f.do(http.MethodPost, apiv1.SessionsPath, token, req)
				refusal := wantError(t, w, http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
				if !strings.Contains(refusal.Message, "unfinished claude children") {
					t.Fatalf("create did not refuse at the child limit: %+v", refusal)
				}
				f.tmplOK = false
				w = f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), token, nil)
				if got := decode[apiv1.LaunchPreflight](t, w).Profile; got.State != tc.state || !strings.Contains(got.Reason, tc.reason) {
					t.Fatalf("preflight lost the child-limit refusal when templates were unavailable: %+v", got)
				}
			}
		})
	}
}

func TestLaunchPreflightCursorGates(t *testing.T) {
	f := cursorEnabledFixture(t)
	q := url.Values{"agent": {"cursor"}, "model": {"grok-code-fast-1"}, "mode": {"task"},
		"project": {"sample"}, "repo": {"alias"}, "profile": {"dev"}}
	path := apiv1.LaunchPreflightPath + "?" + q.Encode()
	check := func(token, wantState, wantReason string) {
		t.Helper()
		w := f.do(http.MethodGet, path, token, nil)
		got := decode[apiv1.LaunchPreflight](t, w).Profile
		if w.Code != http.StatusOK || got.State != wantState || !strings.Contains(got.Reason, wantReason) {
			t.Fatalf("Cursor launch profile = %d %+v, want %q and %q", w.Code, got, wantState, wantReason)
		}
	}
	check(tokHuman, apiv1.PreflightReady, `profile "dev"`)
	token := f.sessionPod("budget-bound", "dev", 0)
	sess := f.session("budget-bound")
	sess.Annotations = map[string]string{TaskBudgetUIDAnnotation: "fixture-budget"}
	if err := f.c.Update(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	check(token, apiv1.PreflightNotReady, "budget-bound caller")
	f.tmpl.Cursor = nil
	check(tokHuman, apiv1.PreflightNotReady, "cursor sessions are not enabled")
	f.tmplOK = false
	check(tokHuman, apiv1.PreflightUnknown, "Cursor enablement gate")
}

func TestLaunchPreflightNamedCodexRemoteProfileUsesHostPolicy(t *testing.T) {
	f := newFixture(t)
	f.tmpl.Profiles["workbench"] = templates.Profile{ServiceAccount: templates.WorkbenchServiceAccount}
	f.tmpl.Profiles["unresolved"] = templates.Profile{ServiceAccount: "unresolved-account"}
	for _, tc := range []struct{ profile, state, reason string }{
		{"dev", apiv1.PreflightReady, `profile "dev"`},
		{"workbench", apiv1.PreflightNotReady, "declared in git"},
		{"unresolved", apiv1.PreflightUnknown, "Codex remote host policy gate"},
	} {
		q := url.Values{"agent": {"codex"}, "mode": {"remote"}, "profile": {tc.profile}, "repo": {"sample"}}
		w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tokHuman, nil)
		got := decode[apiv1.LaunchPreflight](t, w).Profile
		if w.Code != http.StatusOK || got.State != tc.state || !strings.Contains(got.Reason, tc.reason) {
			t.Errorf("profile %s = %d %+v, want %q and %q", tc.profile, w.Code, got, tc.state, tc.reason)
		}
	}
}

func TestLaunchPreflightCoordinatorPairAgreesWithThreadStart(t *testing.T) {
	models := append(protocol.CodexAgentCatalog().Models, "", "astra", "gpt-6.3", "gpt-test-unknown")
	efforts := []string{"", "low", "medium", "high", "xhigh", "max", "ultra", "persistent", "HIGH", "MEDIUM", " high", "unknown"}
	for _, modelID := range models {
		for _, effort := range efforts {
			t.Run(modelID+"/"+effort, func(t *testing.T) {
				f := newFixture(t)
				const host = "reserved"
				ex := coordinatorHostFixture(t, f, host)
				q := url.Values{"agent": {"codex"}, "mode": {"thread"}, "model": {modelID},
					"effort": {effort}, "host": {host}, "coordinator": {"true"}}
				w := f.do(http.MethodGet, apiv1.LaunchPreflightPath+"?"+q.Encode(), tokHuman, nil)
				if w.Code != http.StatusOK || ex.calls() != 0 {
					t.Fatalf("preflight status = %d, exec calls = %d", w.Code, ex.calls())
				}
				model := decode[apiv1.LaunchPreflight](t, w).Model
				refusal := protocol.CoordinatorModelEffort(modelID, effort)

				req := coordinatorRequest()
				req.Model, req.Effort = modelID, effort
				w = f.do(http.MethodPost, apiv1.SessionThreadsPath(host), tokHuman, req)
				if refusal == nil {
					if model.State != apiv1.PreflightReady {
						t.Fatalf("allowed pair: preflight verdict = %+v, shared policy = %v", model, refusal)
					}
					if w.Code != http.StatusOK || ex.calls() != 1 {
						t.Fatalf("allowed pair: HTTP %d %s, execs=%d", w.Code, w.Body, ex.calls())
					}
					if !strings.Contains(ex.cmds[0], " --model "+modelID+" --effort "+effort+" --name ") {
						t.Fatalf("coordinator pair changed in host args: %s", ex.cmds[0])
					}
					return
				}
				if model.State != apiv1.PreflightNotReady || model.Reason != refusal.Error() {
					t.Fatalf("refused pair: preflight verdict = %+v, shared policy = %v", model, refusal)
				}
				body := decode[apiv1.ErrorResponse](t, w)
				if w.Code != http.StatusUnprocessableEntity || ex.calls() != 0 || len(body.Error.Fields) != 1 ||
					body.Error.Fields[0].Field != "coordinator" || body.Error.Fields[0].Message != refusal.Error() {
					t.Fatalf("refused pair: HTTP %d %s, execs=%d", w.Code, w.Body, ex.calls())
				}
			})
		}
	}
}

func TestLaunchPreflightReservedHostReadsWithoutExec(t *testing.T) {
	f := newFixture(t)
	const host = "reserved"
	q := url.Values{"agent": {"codex"}, "mode": {"thread"}, "model": {"gpt-6.1-sol"},
		"effort": {"medium"}, "host": {host}, "coordinator": {"true"}}
	path := apiv1.LaunchPreflightPath + "?" + q.Encode()
	f.srv.CodexWorkbenchHosts = codexworkbench.Policy{Name: host, Namespace: sessionNS}
	w := f.do(http.MethodGet, path, tokHuman, nil)
	if got := decode[apiv1.LaunchPreflight](t, w).Host; got.State != apiv1.PreflightNotReady || !strings.Contains(got.Reason, "absent") {
		t.Fatalf("missing reserved host = %+v", got)
	}
	ex := coordinatorHostFixture(t, f, host)
	ctx := context.Background()
	var pod corev1.Pod
	if err := f.c.Get(ctx, client.ObjectKey{Namespace: sessionNS, Name: host}, &pod); err != nil {
		t.Fatal(err)
	}
	const hostImage = "ghcr.io/thaynes43/dev-env:fixture"
	pod.Spec.Containers = []corev1.Container{{Name: controller.ContainerName, Image: hostImage}}
	pod.Labels[v1alpha1.LabelProfile] = "workbench"
	if err := f.c.Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	w = f.do(http.MethodGet, path, tokHuman, nil)
	result := decode[apiv1.LaunchPreflight](t, w)
	if w.Code != http.StatusOK || result.Host.State != apiv1.PreflightReady || result.HostImage != hostImage ||
		result.HostUID != string(f.session(host).UID) || result.Profile.State != apiv1.PreflightReady {
		t.Fatalf("reserved host facts = %d %+v", w.Code, result)
	}
	f.srv.Exec = nil
	w = f.do(http.MethodGet, path, tokHuman, nil)
	if got := decode[apiv1.LaunchPreflight](t, w).Host; got.State != apiv1.PreflightNotReady || !strings.Contains(got.Reason, "Exec gate") {
		t.Fatalf("reserved host without Exec = %+v", got)
	}
	f.srv.Exec = ex
	sess := f.session(host)
	if sess.Annotations == nil {
		sess.Annotations = make(map[string]string)
	}
	sess.Annotations[TaskBudgetUIDAnnotation] = "fixture-budget"
	if err := f.c.Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	w = f.do(http.MethodGet, path, tokHuman, nil)
	if got := decode[apiv1.LaunchPreflight](t, w).Host; got.State != apiv1.PreflightUnknown || !strings.Contains(got.Reason, "checkSessionTaskBudget") {
		t.Fatalf("budget-bound reserved host = %+v", got)
	}
	if len(ex.cmds) != 0 || f.sessionCount() != 1 {
		t.Fatal("host preflight ran a command or created a session")
	}
	tok := f.sessionPod("ordinary", "dev", 0)
	w = f.do(http.MethodGet, path, tok, nil)
	result = decode[apiv1.LaunchPreflight](t, w)
	if result.Host.State != apiv1.PreflightNotReady || result.HostImage != "" || result.HostUID != "" {
		t.Fatalf("ordinary session obtained privileged host evidence: %+v", result)
	}
}
