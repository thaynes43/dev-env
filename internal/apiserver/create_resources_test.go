package apiserver

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestResourceCreateRetryAndRequestedView(t *testing.T) {
	doc, err := os.ReadFile("../templates/testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	with, err := templates.Parse(map[string]string{templates.Key: string(doc) + "\nresourceCeilings: {cpu: '8', memory: 24Gi, tmp: 64Gi, home: 40Gi}\n"})
	if err != nil {
		t.Fatal(err)
	}
	without, err := templates.Parse(map[string]string{templates.Key: string(doc)})
	if err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[templates.Templates]
	current.Store(with)
	l := startLiveWith(t, func(s *Server) {
		s.Templates = func(context.Context) (*templates.Templates, error) { return current.Load(), nil }
	})
	ctx := context.Background()
	human := l.token(humanSA, []string{apiv1.TokenAudience}, nil)
	path := apiv1.LaunchPreflightPath + "?mode=local&agent=claude&model=claude-opus-5-5&repo=fixture&cpu=6"
	preflight := unmarshal[apiv1.LaunchPreflight](t, l.want(http.MethodGet, path, human, nil, http.StatusOK))
	if preflight.ResourceCheck == nil || preflight.ResourceCheck.State != apiv1.PreflightReady {
		t.Fatalf("the installed schema refused resource preflight: %+v", preflight.ResourceCheck)
	}

	req := task()
	req.Repo = "resource-fixture"
	req.IdempotencyKey = "resource-fixture"
	req.Resources = &apiv1.ResourceChoices{CPU: "6000m", Memory: "16384Mi", Tmp: "16Gi", Home: "40Gi"}
	created := unmarshal[apiv1.Session](t, l.want(http.MethodPost, apiv1.SessionsPath, human, req, http.StatusCreated))
	var stored v1alpha1.AgentSession
	key := client.ObjectKey{Namespace: sessionNS, Name: created.Name}
	if err := l.k8s.Get(ctx, key, &stored); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Other API tests share this envtest control plane and namespace.
		if err := l.k8s.Delete(ctx, &stored, client.Preconditions{UID: &stored.UID}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("clean up resource test Session: %v", err)
		}
	})
	if stored.Spec.Resources == nil || *stored.Spec.Resources != (v1alpha1.SessionResources{CPU: "6", Memory: "16Gi", Tmp: "16Gi", Home: "40Gi"}) {
		t.Fatalf("stored intent: %+v", stored.Spec.Resources)
	}
	if created.RequestedResources != nil || created.Size != "M" {
		t.Fatalf("ordinary create wire changed: %+v", created)
	}

	stored.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := l.k8s.Update(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	current.Store(without)
	req.Resources.CPU, req.Resources.Memory = "6", "16Gi"
	replayed := unmarshal[apiv1.Session](t, l.want(http.MethodPost, apiv1.SessionsPath, human, req, http.StatusOK))
	if replayed.UID != created.UID {
		t.Fatalf("retry returned %q, want original %q", replayed.UID, created.UID)
	}
	req.Resources.CPU = "7"
	l.want(http.MethodPost, apiv1.SessionsPath, human, req, http.StatusConflict)
	req.IdempotencyKey = "different-key"
	l.want(http.MethodPost, apiv1.SessionsPath, human, req, http.StatusUnprocessableEntity)

	path = apiv1.SessionPath(created.Name)
	plain := unmarshal[apiv1.Session](t, l.want(http.MethodGet, path, human, nil, http.StatusOK))
	if plain.RequestedResources != nil {
		t.Fatal("default wire JSON gained resource details")
	}
	optIn := path + "?resize=v1"
	got := unmarshal[apiv1.Session](t, l.want(http.MethodGet, optIn, human, nil, http.StatusOK))
	if got.RequestedResources == nil || *got.RequestedResources != (apiv1.RequestedResources{
		Preset: "M", CPURequest: "250m", CPULimit: "6", MemoryRequest: "4Gi", MemoryLimit: "16Gi", TmpLimit: "16Gi", HomeRequest: "40Gi",
	}) {
		t.Fatalf("resolved request after ceiling removal: %+v", got.RequestedResources)
	}

	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sessionNS, Name: "home-" + created.Name,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&stored, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("48Gi")}},
		},
	}
	if err := l.k8s.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.k8s.Delete(ctx, claim, client.Preconditions{UID: &claim.UID}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("clean up resource test claim: %v", err)
		}
	})
	checkResourceLegacyCLI(t, l, human, created.Name)
	got = unmarshal[apiv1.Session](t, l.want(http.MethodGet, optIn, human, nil, http.StatusOK))
	if got.RequestedResources == nil || got.RequestedResources.HomeRequest != "48Gi" {
		t.Fatalf("projection ignored the owned claim: %+v", got.RequestedResources)
	}
}

func TestResourceCreateRefusesInvalidWireAndMissingCeilings(t *testing.T) {
	f := newFixture(t)
	validLead := `{"repo":"fixture","mode":"task","agent":"claude","model":"claude-opus-5-5","prompt":"fixture",`
	for _, bad := range []string{
		`"resources":null}`, `"resources":{}}`, `"resources":{"memory":"16Gi","cpu":null}}`,
		`"resources":{"cpu":""}}`, `"resources":{"cpu":"6","cpu":"7"}}`, `"resources":{"unknown":"7"}}`,
		`"resources":{"cpu":"6"},"resources":{"cpu":"7"}}`, `"resources":{"cpu":"4000.5m"}}`,
	} {
		w := f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, validLead+bad)
		if w.Code != http.StatusBadRequest && w.Code != http.StatusUnprocessableEntity {
			t.Errorf("accepted %s: %d %s", bad, w.Code, w.Body.String())
		}
	}
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8"}
	req := task()
	req.Resources = &apiv1.ResourceChoices{CPU: "6", Tmp: "16Gi"}
	w := f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req)
	wantError(t, w, http.StatusUnprocessableEntity, apiv1.CodeInvalid)
	if !strings.Contains(w.Body.String(), "tmp has no configured resource ceiling") || f.sessionCount() != 0 {
		t.Fatalf("bad field did not refuse the whole create: %s", w.Body.String())
	}
}

func TestResourceCreatePreservesCallerGates(t *testing.T) {
	f := coordinatorFixture(t)
	bindCatalogFixture(t, f)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8", Home: "40Gi"}
	req := coordinatorTask()
	req.Resources = &apiv1.ResourceChoices{CPU: "8"}
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokCoordinator, req), http.StatusForbidden, apiv1.CodeForbidden)
	req.Size = "L"
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokCoordinator, req), http.StatusForbidden, apiv1.CodeForbidden)
	req.Resources, req.Size = nil, "M"
	if w := f.do(http.MethodPost, apiv1.SessionsPath, tokCoordinator, req); w.Code != http.StatusCreated {
		t.Fatalf("coordinator's preset create changed: %d %s", w.Code, w.Body.String())
	}

	req = task()
	req.Size, req.Resources = "L", &apiv1.ResourceChoices{Home: "40Gi"}
	for _, tok := range []string{tokHuman, tokClient, f.sessionPod("ordinary-parent", "dev", 0)} {
		if w := f.do(http.MethodPost, apiv1.SessionsPath, tok, req); w.Code != http.StatusCreated {
			t.Fatalf("ordinary caller refused: %d %s", w.Code, w.Body.String())
		}
	}
	for _, tok := range []string{tokStranger, f.sessionPod("deep-parent", "dev", 2)} {
		plain := req
		plain.Resources = nil
		before := f.do(http.MethodPost, apiv1.SessionsPath, tok, plain)
		with := f.do(http.MethodPost, apiv1.SessionsPath, tok, req)
		if before.Code != http.StatusForbidden || before.Code != with.Code || before.Body.String() != with.Body.String() {
			t.Fatalf("refused caller's result changed: %d %s -> %d %s", before.Code, before.Body, with.Code, with.Body)
		}
	}

	boundedToken := f.sessionPod("budget-parent", "dev", 0)
	bounded := f.session("budget-parent")
	bounded.Annotations = map[string]string{TaskBudgetUIDAnnotation: "fixture-budget"}
	if err := f.c.Update(t.Context(), bounded); err != nil {
		t.Fatal(err)
	}
	refusal := f.do(http.MethodPost, apiv1.SessionsPath, boundedToken, req)
	wantError(t, refusal, http.StatusForbidden, apiv1.CodeForbidden)
	if !strings.Contains(refusal.Body.String(), "only for ordinary private session creates") {
		t.Fatalf("resource-specific budget gate did not refuse: %s", refusal.Body)
	}

	policy := meatballFixture(t, meatballPolicy())
	r := meatballRequest()
	r.Resources = &apiv1.ResourceChoices{Memory: "16Gi"}
	wantError(t, policy.do(http.MethodPost, apiv1.SessionsPath, tokMeatball, r), http.StatusForbidden, apiv1.CodeForbidden)
}

func TestResourceCreateUsesStrictSchemaAdmission(t *testing.T) {
	f := newFixtureWith(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		options := (&client.CreateOptions{}).ApplyOptions(opts)
		if options.FieldValidation == metav1.FieldValidationStrict {
			return apierrors.NewBadRequest(`strict decoding error: unknown field "spec.resources"`)
		}
		return c.Create(ctx, obj, opts...)
	}})
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8"}
	req := task()
	req.Resources = &apiv1.ResourceChoices{CPU: "6"}
	w := f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req)
	wantError(t, w, http.StatusConflict, apiv1.CodeConflict)
	if decode[apiv1.ErrorResponse](t, w).Error.Reason != apiv1.ReasonResourceSchemaUnsupported || f.sessionCount() != 0 {
		t.Fatalf("unexpected schema response: %s", w.Body)
	}
	path := apiv1.LaunchPreflightPath + "?mode=local&agent=claude&model=claude-opus-5-5&repo=fixture&cpu=6"
	got := decode[apiv1.LaunchPreflight](t, f.do(http.MethodGet, path, tokHuman, nil))
	if got.RequestedResources != nil || got.ResourceCheck == nil || got.ResourceCheck.State != apiv1.PreflightNotReady ||
		got.ResourceCheck.Reason != apiv1.ResourceSchemaUnsupportedMessage || f.sessionCount() != 0 {
		t.Fatalf("unexpected preflight schema response: %+v", got)
	}

}

func TestRestoreUsesNewResourceChoices(t *testing.T) {
	const old = "source-fixture"
	f := newFixture(t, &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: sessionNS, Name: old, UID: types.UID("source")},
		Spec:       v1alpha1.AgentSessionSpec{Size: v1alpha1.SizeL, Resources: &v1alpha1.SessionResources{Home: "80Gi"}},
	})
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Home: "40Gi"}
	sh := &fakeShelf{list: protocol.RescueList{Rescues: []protocol.RescueEntry{
		rescueEntry(old, "20261001-1200", true, map[string][]string{"haynes-ops": {"refs/heads/agent/" + old}}),
	}}}
	f.srv.Shelf = sh
	req := task()
	req.Restore, req.IdempotencyKey = old+"/20261001-1200", "restore-fixture"
	req.Resources = &apiv1.ResourceChoices{Home: "40Gi"}
	req.Resources.Home = "41Gi"
	refused := f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req)
	wantError(t, refused, http.StatusUnprocessableEntity, apiv1.CodeInvalid)
	if !strings.Contains(refused.Body.String(), "exceeds the configured ceiling") || f.sessionCount() != 1 || len(sh.held) != 0 {
		t.Fatalf("restore crossed the ceiling or touched the shelf: %s", refused.Body)
	}
	req.Resources.Home = "40Gi"

	w := f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	newName := decode[apiv1.Session](t, w).Name
	stored := f.session(newName)
	if stored.Spec.Resources == nil || stored.Spec.Resources.Home != "40Gi" || stored.Spec.Size == v1alpha1.SizeL || stored.Spec.Base != "refs/rescued/heads/agent/"+old {
		t.Fatalf("restore used incorrect intent: %+v", stored.Spec)
	}
	f.srv.Shelf = nil
	f.tmpl.ResourceCeilings = nil
	w = f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req)
	if w.Code != http.StatusOK || decode[apiv1.Session](t, w).Name != newName || len(sh.held) != 1 {
		t.Fatalf("replayed restore rechecked shelf or ceilings: %d %s", w.Code, w.Body)
	}
}

func TestPreflightResolvesResourceChoices(t *testing.T) {
	f := newFixture(t)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8", Memory: "24Gi", Tmp: "32Gi", Home: "40Gi"}
	path := apiv1.LaunchPreflightPath + "?mode=local&agent=claude&model=claude-opus-5-5&repo=fixture&size=S&cpu=6&memory=16Gi&tmp=32Gi&home=40Gi"
	w := f.do(http.MethodGet, path, tokHuman, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight: %d %s", w.Code, w.Body)
	}
	got := decode[apiv1.LaunchPreflight](t, w)
	want := apiv1.RequestedResources{Preset: "S", CPURequest: "100m", CPULimit: "6", MemoryRequest: "4Gi", MemoryLimit: "16Gi", TmpLimit: "32Gi", HomeRequest: "40Gi"}
	if got.ResourceCheck == nil || got.ResourceCheck.State != apiv1.PreflightReady || got.RequestedResources == nil || *got.RequestedResources != want {
		t.Fatalf("unresolved preflight: %+v %+v", got.ResourceCheck, got.RequestedResources)
	}
	f.tmpl.ResourceCeilings.Tmp = ""
	got = decode[apiv1.LaunchPreflight](t, f.do(http.MethodGet, path, tokHuman, nil))
	if got.ResourceCheck == nil || got.ResourceCheck.State != apiv1.PreflightNotReady || got.RequestedResources != nil || f.sessionCount() != 0 {
		t.Fatalf("preflight accepted disabled choice: %+v %+v", got.ResourceCheck, got.RequestedResources)
	}
}

// Use a 65e280bb agent-run for the mixed-version check. CI also checks frozen
// wire JSON without needing a second build.
func checkResourceLegacyCLI(t *testing.T, l *live, token, name string) {
	t.Helper()
	binary := os.Getenv("DEV_ENV_TEST_LEGACY_AGENT_RUN")
	if binary == "" {
		return
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("DEV_ENV_TEST_LEGACY_AGENT_RUN must be an absolute path")
	}
	tokenFile := filepath.Join(t.TempDir(), "fixture-token")
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"show", name}, {"show", name, "-o", "json"}, {"show", name, "--json", "--once"},
		{"list", "-o", "json"}, {"fleet", "-o", "json"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, binary, append(args, "--api-url", l.base, "--token-file", tokenFile, "--ca-file", l.caFile)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		out, err := cmd.Output()
		cancel()
		if err != nil {
			t.Fatalf("legacy agent-run failed %v: %v", args, err)
		}
		if args[0] != "fleet" && !bytes.Contains(out, []byte(name)) {
			t.Fatalf("legacy agent-run %v did not report the Session", args)
		}
		t.Logf("legacy agent-run accepted %v", args)
	}
}

func TestResourcesOnCodexHostPreserveReuseRules(t *testing.T) {
	f := newCodexFixture(t)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Memory: "24Gi"}
	f.addCodexHost("paired", codexHostOpt{})
	f.memoryReport("paired", 2<<30)
	ctx := context.Background()
	sess := f.session("paired")
	sess.Spec.Resources = &v1alpha1.SessionResources{Memory: "16Gi"}
	if err := f.c.Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	sess.Status.Agent.CodexHostMemory.LimitBytes = 16 << 30
	if err := f.c.Status().Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(sess), &pod); err != nil {
		t.Fatal(err)
	}
	pod.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("16Gi")
	if err := f.c.Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}

	// A distinct eligible client can still use this host. A create with a
	// choice cannot return that host in place of creating a new Session.
	selectReq := apiv1.CodexHostSelectRequest{Repo: "dev-env", Profile: "dev", LaunchID: codexTestLaunch}
	f.wantChoice(f.do(http.MethodPost, apiv1.CodexHostsSelectPath+"?check=true", tokClient, selectReq), "use", "paired", "")
	req := capacityCreate(false)
	req.Size, req.Resources = "M", &apiv1.ResourceChoices{Memory: "24Gi"}
	w := f.do(http.MethodPost, apiv1.SessionsPath, tokClient, req)
	if w.Code != http.StatusConflict || f.sessionCount() != 1 {
		t.Fatalf("choice substituted a reusable host: %d %s", w.Code, w.Body)
	}
	req.FreshHost = true
	w = f.do(http.MethodPost, apiv1.SessionsPath, tokClient, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("eligible fresh host refused: %d %s", w.Code, w.Body)
	}
	if saved := f.session(decode[apiv1.Session](t, w).Name); saved.Spec.Resources == nil || saved.Spec.Resources.Memory != "24Gi" {
		t.Fatalf("fresh host lost the resource choice: %+v", saved.Spec)
	}
}
