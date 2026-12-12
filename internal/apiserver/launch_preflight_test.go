package apiserver

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
		q := url.Values{"agent": {"codex"}, "mode": {"task"}, "model": {protocol.CodexCoordinatorModel},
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

func TestLaunchPreflightDoesNotWidenProjectScopeOrProfile(t *testing.T) {
	f := newFixture(t)
	bindCatalogFixture(t, f)
	tok := f.sessionPod("ordinary", "dev", 0)
	q := url.Values{"agent": {"codex"}, "mode": {"task"}, "model": {protocol.CodexCoordinatorModel},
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

func TestLaunchPreflightReservedHostReadsWithoutExec(t *testing.T) {
	f := newFixture(t)
	const host = "reserved"
	q := url.Values{"agent": {"codex"}, "mode": {"thread"}, "model": {protocol.CodexCoordinatorModel},
		"effort": {protocol.CodexCoordinatorEffort}, "host": {host}, "coordinator": {"true"}}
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
