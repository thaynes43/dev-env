package apiserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/asks"
	"github.com/thaynes43/dev-env/internal/inbox"
)

const (
	approvalsIssuer = "https://issuer.example/application/o/approvals/"
	approvalsToken  = "tok-approval-app"
	homePortalToken = "tok-home-portal"
)

type portalApprovalsFixture struct {
	*fixture
	pod        *corev1.Pod
	storeReads int
}

func newPortalApprovalsFixture(t *testing.T) *portalApprovalsFixture {
	t.Helper()
	approvalPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "approval-app", Namespace: PortalApprovalsNamespace, UID: "approval-pod-uid"},
		Spec:       corev1.PodSpec{ServiceAccountName: portalApprovalsAccount},
	}
	homePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "home-portal", Namespace: portalReaderNamespace, UID: "home-pod-uid"},
		Spec:       corev1.PodSpec{ServiceAccountName: portalReaderAccount},
	}
	f := &portalApprovalsFixture{fixture: newFixture(t, approvalPod, homePod), pod: approvalPod}
	for token, pod := range map[string]*corev1.Pod{approvalsToken: approvalPod, homePortalToken: homePod} {
		id := saIdentity(pod.Namespace + "/" + pod.Spec.ServiceAccountName)
		id.PodName, id.PodUID = pod.Name, string(pod.UID)
		f.auth[token] = id
	}
	storeClient := fake.NewClientBuilder().WithScheme(testScheme).WithStatusSubresource(&coord.Ask{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				f.storeReads++
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				f.storeReads++
				return c.List(ctx, list, opts...)
			},
		}).Build()
	f.srv.Asks = &asks.KubeStore{Client: storeClient, Live: storeClient, Namespace: asks.Namespace}
	f.srv.Policy.PortalApprovalsIssuer = approvalsIssuer
	f.srv.Policy.PortalReaderEnabled = true
	f.h = f.srv.Handler()
	return f
}

func (f *portalApprovalsFixture) seedAsk(requestID string) apiv1.Ask {
	f.t.Helper()
	ask, _, err := f.srv.Asks.Create(f.t.Context(), asks.Requester{
		Namespace: asks.Namespace, Name: "requesting-session", UID: "requesting-session-uid",
	}, askInfo(requestID), f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return ask
}

type routeInventory map[string]http.Handler

func (m routeInventory) Handle(pattern string, handler http.Handler) {
	m[pattern] = handler
}

// Each mux registration has its own call site. Count them from the source so
// adding a route behind a new default-off option cannot hide it from the test.
func routeRegistrationSites(t *testing.T) int {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	count := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for node := range ast.Preorder(file) {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 {
				continue
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if ok && (sel.Sel.Name == "Handle" || sel.Sel.Name == "HandleFunc") {
				count++
			}
		}
	}
	return count
}

func enableOptionalApprovalTestRoutes(s *Server) {
	// Enable every conditional registration, including both provider slots
	// and the aggregate publisher method, with stand-ins for dependencies.
	s.ApprovalPush = &PortalApprovalPush{}
	s.PortalConversationTargets = map[string]string{"session-uid": "session"}
	s.PortalMessageTargets = map[string]string{"session": "session-uid"}
	s.PortalLaunchRepos = map[string]struct{}{"dev-env": {}}
	s.PortalTaskClaims = PortalTaskClaimsConfig{Enabled: true, Projects: []string{"dev-env"}}
	s.PortalQuestionAudit, s.InboxQuestions, s.ParentNotes = true, true, true
	s.Inbox = &inbox.KubeStore{}
	s.InboxProjects, s.PortalQuestionProjects = []string{"dev-env"}, []string{"dev-env"}
	s.CodexRCEnabled = true
	s.CodexHosts = &CodexHostConfig{}
	s.ThreadTitles = true
	s.Reminders = &ReminderConfig{}
	s.ScheduledWork = &ScheduledWorkConfig{Namespace: sessionNS}
	s.HistoryReads = true
	s.ReservedDecisionClasses = []string{"rd4-hardware"}
	s.MaintenanceEnabled, s.GrantAttestation = true, true
	s.GrantDelegates = []string{"other/fixture-delegate"}
	s.Policy.CoordinatorEnabled = true
	s.ProviderSourceReports = &ProviderSourceReports{
		Enabled: true, Store: &memorySource{}, Live: s.Live, SessionNamespace: sessionNS,
		PublisherSessionUID: "publisher-uid", PublisherServiceAccount: "publisher",
		PortalNamespace: portalReaderNamespace, PortalServiceAccount: portalReaderAccount,
	}
	s.AggregateAllowanceReports = &AggregateAllowanceReports{
		Enabled: true, Store: &slotDouble{}, Live: s.Live, SessionNamespace: sessionNS,
		PublisherSessionUID: "publisher-uid", PublisherServiceAccount: "publisher",
		PortalNamespace: portalReaderNamespace, PortalServiceAccount: portalReaderAccount,
	}
}

func TestPortalApprovalsEveryRegisteredRoute(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	enableOptionalApprovalTestRoutes(f.srv)
	seedPhoneNoticeConfigMap(t, f)
	f.h = f.srv.Handler()
	open := f.seedAsk("route-test")
	answer := askChoice("a")
	answer.Actor.Issuer = approvalsIssuer
	want := map[string]bool{
		http.MethodGet + " " + apiv1.PortalAsksPath + "?state=open": true,
		http.MethodGet + " " + apiv1.PortalAskPath(open.ID):         true,
		http.MethodPost + " " + apiv1.PortalAskAnswerPath(open.ID):  true,
		http.MethodPost + " " + apiv1.PortalPhoneAddedPath:          true,
	}

	registered := make(routeInventory)
	f.srv.registerRoutes(registered)
	if sites := routeRegistrationSites(t); sites != len(registered) {
		t.Fatalf("fixture reaches %d routes, source has %d registrations; review new routes and enable their options in the fixture", len(registered), sites)
	}
	var inventory []string
	wildcard := regexp.MustCompile(`\{[^{}]+\}`)
	for _, pattern := range slices.Sorted(maps.Keys(registered)) {
		target := wildcard.ReplaceAllString(pattern, open.ID)
		if pattern == apiv1.PortalAsksPath {
			target += "?state=open"
		}

		// The production dispatcher's unsupported method response supplies
		// the registered verbs. Probe them and the ordinary HTTP methods so
		// a 405, a redirect or the catch-all 404 cannot pass for a refusal.
		probe := httptest.NewRecorder()
		registered[pattern].ServeHTTP(probe, httptest.NewRequest("ROUTE-INVENTORY", target, nil))
		allow := probe.Header().Get("Allow")
		inventory = append(inventory, pattern+" "+allow)
		methods := []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
			http.MethodDelete, http.MethodOptions, http.MethodTrace, http.MethodConnect, "ROUTE-INVENTORY"}
		for method := range strings.SplitSeq(allow, ", ") {
			if method != "" && !slices.Contains(methods, method) {
				methods = append(methods, method)
			}
		}
		for _, method := range methods {
			key := method + " " + target
			t.Run(key, func(t *testing.T) {
				readsBefore := f.storeReads
				var body any = answer
				if target == apiv1.PortalPhoneAddedPath {
					body = phoneAddedRequest(f.now, 1)
				}
				got := f.do(method, target, approvalsToken, body)
				if want[key] {
					if got.Code != http.StatusOK {
						t.Fatalf("status %d, want 200: %s", got.Code, got.Body)
					}
					delete(want, key)
					return
				}
				refusal := wantError(t, got, http.StatusForbidden, apiv1.CodeForbidden)
				if refusal.Message != "the approval app may only list open asks, read an ask, answer an ask, and report a new phone" {
					t.Fatal("forbidden route was not refused before dispatch")
				}
				if f.storeReads != readsBefore {
					t.Fatal("forbidden route reached the Ask store")
				}
			})
		}
	}
	if len(want) != 0 {
		t.Fatalf("allowed requests missing from the registered routes: %v", want)
	}

	// Pin the reviewed registrations, including verbs. Even a newly denied
	// route needs review before the inventory expectation can change.
	slices.Sort(inventory)
	const reviewedInventory = "5fb2c1351217f32f768f87653cf2946b9c4d25e640c324db0fa7d5a8c9cdac45"
	if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(inventory, "\n")))); sum != reviewedInventory {
		t.Fatalf("reviewed inventory changed (%d routes, digest %s):\n%s", len(inventory), sum, strings.Join(inventory, "\n"))
	}
}

func TestPortalApprovalsNeedsCurrentPodEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Identity, *corev1.Pod)
	}{
		{"pod deleted", func(_ *Identity, pod *corev1.Pod) { pod.Name = "missing" }},
		{"pod deleting", func(_ *Identity, pod *corev1.Pod) {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			pod.Finalizers = []string{"test.keep"}
		}},
		{"pod in session namespace", func(_ *Identity, pod *corev1.Pod) { pod.Namespace = sessionNS }},
		{"pod replaced", func(_ *Identity, pod *corev1.Pod) { pod.UID = "new-pod-uid" }},
		{"unbound token", func(id *Identity, _ *corev1.Pod) { id.PodName, id.PodUID = "", "" }},
		{"no pod UID", func(id *Identity, _ *corev1.Pod) { id.PodUID = "" }},
		{"different token account", func(id *Identity, _ *corev1.Pod) {
			id.Username, id.ServiceAccount = serviceAccountPrefix+PortalApprovalsNamespace+":different", "different"
		}},
		{"different pod account", func(_ *Identity, pod *corev1.Pod) { pod.Spec.ServiceAccountName = portalReaderAccount }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPortalApprovalsFixture(t)
			id, pod := f.auth[approvalsToken], f.pod.DeepCopy()
			tc.change(&id, pod)
			f.auth[approvalsToken] = id
			f.srv.Live = fake.NewClientBuilder().WithScheme(testScheme).WithObjects(pod).Build()
			wantError(t, f.do(http.MethodGet, apiv1.PortalAsksPath+"?state=open", approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
			if f.storeReads != 0 {
				t.Fatal("invalid pod evidence reached the Ask store")
			}
		})
	}
	t.Run("unreadable pod", func(t *testing.T) {
		f := newPortalApprovalsFixture(t)
		f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				if _, ok := obj.(*corev1.Pod); !ok || key != client.ObjectKeyFromObject(f.pod) {
					t.Fatalf("expected an API read of the approval pod, got %v (%T)", key, obj)
				}
				return errors.New("pod read denied")
			},
		})
		refused := wantError(t, f.do(http.MethodGet, apiv1.PortalAsksPath+"?state=open", approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
		if refused.Message != "the approval app's pod evidence is unavailable" || f.storeReads != 0 {
			t.Fatalf("unreadable pod reached the Ask store or got the wrong refusal: %s", refused.Message)
		}
	})
}

func TestPortalApprovalsCallerClassOverlaps(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Policy)
	}{
		{"human", func(p *Policy) { p.Human = PortalApprovalsServiceAccount }},
		{"client", func(p *Policy) { p.Clients = []string{PortalApprovalsServiceAccount} }},
		{"session", func(p *Policy) {
			p.SessionNamespace, p.SessionServiceAccount = PortalApprovalsNamespace, portalApprovalsAccount
		}},
		{"workbench", func(p *Policy) {
			p.SessionNamespace, p.WorkbenchServiceAccount = PortalApprovalsNamespace, portalApprovalsAccount
		}},
		{"coordinator", func(p *Policy) { p.Coordinators = []CoordinatorHost{{ServiceAccount: PortalApprovalsServiceAccount}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPortalApprovalsFixture(t)
			tc.change(&f.srv.Policy)
			if err := ValidatePortalApprovalsCaller(f.srv.Policy); err == nil {
				t.Fatal("overlap passed startup validation")
			}
			for _, issuer := range []string{approvalsIssuer, ""} {
				f.srv.Policy.PortalApprovalsIssuer = issuer
				f.h = f.srv.Handler()
				wantError(t, f.do(http.MethodGet, apiv1.PortalAsksPath+"?state=open", approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
			}
		})
	}
}

func TestPortalApprovalsCallerPolicies(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	if err := f.c.Create(t.Context(), summonTestPolicy()); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePortalApprovalsCallerPolicies(t.Context(), f.srv.Live); err != nil {
		t.Fatalf("unrelated CallerPolicy blocked startup: %v", err)
	}
	for _, account := range []string{PortalApprovalsServiceAccount, PortalApprovalsNamespace + "/other-caller"} {
		t.Run(account, func(t *testing.T) {
			f := newPortalApprovalsFixture(t)
			p := summonTestPolicy()
			p.Name, p.Spec.Summon.ServiceAccount = strings.ReplaceAll(account, "/", "."), account
			if err := f.c.Create(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			if err := ValidatePortalApprovalsCallerPolicies(t.Context(), f.srv.Live); err == nil || !strings.Contains(err.Error(), p.Name) {
				t.Fatalf("startup check accepted CallerPolicy %s: %v", p.Name, err)
			}
			if account == PortalApprovalsServiceAccount {
				c, err := f.srv.resolveCaller(t.Context(), f.auth[approvalsToken])
				if err != nil || c.kind != kindPortalApprovals {
					t.Fatalf("enabled account did not resolve as approval-only: %v, %v", c, err)
				}
				f.srv.Policy.PortalApprovalsIssuer = ""
				f.h = f.srv.Handler()
			} else {
				f.auth[approvalsToken] = saIdentity(account)
			}
			refused := wantError(t, f.do(http.MethodGet, apiv1.SessionsPath, approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
			if refused.Message != unknownCaller(account).body.Message {
				t.Fatalf("CallerPolicy did not get the unknown-account refusal: %s", refused.Message)
			}
		})
	}
	t.Run("unreadable policies", func(t *testing.T) {
		readErr := errors.New("CallerPolicy list denied")
		live := interceptor.NewClient(f.c, interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				lo := (&client.ListOptions{}).ApplyOptions(opts)
				if _, ok := list.(*v1alpha1.CallerPolicyList); !ok || lo.Namespace != callerPolicyNamespace {
					t.Fatalf("expected a CallerPolicy list in %s, got %T in %s", callerPolicyNamespace, list, lo.Namespace)
				}
				return readErr
			},
		})
		if err := ValidatePortalApprovalsCallerPolicies(t.Context(), live); !errors.Is(err, readErr) {
			t.Fatalf("startup check did not refuse unreadable policies: %v", err)
		}
	})
}

func TestPortalApprovalsSameAccountNameInOtherNamespaces(t *testing.T) {
	for _, namespace := range []string{"dev-agents", "other"} {
		t.Run(namespace, func(t *testing.T) {
			f := newPortalApprovalsFixture(t)
			account := namespace + "/" + portalApprovalsAccount
			pod := f.pod.DeepCopy()
			pod.Namespace, pod.UID, pod.ResourceVersion = namespace, "other-pod-uid", ""
			if err := f.c.Create(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			id := saIdentity(account)
			id.PodName, id.PodUID = pod.Name, string(pod.UID)
			f.auth[approvalsToken] = id
			refused := wantError(t, f.do(http.MethodGet, apiv1.PortalAsksPath+"?state=open", approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
			if refused.Message != unknownCaller(account).body.Message || f.storeReads != 0 {
				t.Fatalf("same-name account was not refused as unknown: %s", refused.Message)
			}
		})
	}
}

func TestPortalApprovalsListStateAndPath(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	for _, target := range []string{
		apiv1.PortalAsksPath,
		apiv1.PortalAsksPath + "?state=all",
		apiv1.PortalAsksPath + "?state=open&state=all",
		apiv1.PortalAsksPath + "?state=open&state=%zz",
		apiv1.PortalAsksPath + "/",
		apiv1.PortalAsksPath + "/../asks?state=open",
		"/v1/portal/%61sks?state=open",
		apiv1.PortalAsksPath + "/ask%2Fforeign",
		apiv1.PortalAsksPath + "/some/unknown-route",
		"/unknown",
	} {
		t.Run(target, func(t *testing.T) {
			wantError(t, f.do(http.MethodGet, target, approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
		})
	}
	if f.storeReads != 0 {
		t.Fatal("forbidden listing or path reached the Ask store")
	}
	open := f.seedAsk("open-route-test")
	answered := f.seedAsk("answered-route-test")
	if _, err := f.srv.Asks.Answer(t.Context(), answered.ID, askChoice("a"), f.now); err != nil {
		t.Fatal(err)
	}
	got := decode[apiv1.AskList](t, f.do(http.MethodGet, apiv1.PortalAsksPath+"?state=open&limit=10", approvalsToken, nil))
	if len(got.Asks) != 1 || got.Asks[0].ID != open.ID {
		t.Fatalf("open list = %+v, want only %s", got.Asks, open.ID)
	}
	gotAsk := decode[apiv1.Ask](t, f.do(http.MethodGet, apiv1.PortalAskPath(answered.ID), approvalsToken, nil))
	if gotAsk.State != apiv1.AskStateAnswered {
		t.Fatalf("read answered ask state = %s", gotAsk.State)
	}
}

func TestPortalApprovalsAnswerIssuerSeparation(t *testing.T) {
	for _, tc := range []struct {
		name, token, config, issuer string
		status                      int
	}{
		{"approval app exact issuer", approvalsToken, approvalsIssuer, approvalsIssuer, http.StatusOK},
		{"approval app home issuer", approvalsToken, approvalsIssuer, "https://issuer.example/application/o/home/", http.StatusForbidden},
		{"approval app missing issuer", approvalsToken, approvalsIssuer, "", http.StatusForbidden},
		{"approval app changed spelling", approvalsToken, approvalsIssuer, strings.TrimSuffix(approvalsIssuer, "/"), http.StatusForbidden},
		{"home portal reserved issuer", homePortalToken, approvalsIssuer, approvalsIssuer, http.StatusForbidden},
		{"home portal own issuer", homePortalToken, approvalsIssuer, "https://issuer.example/application/o/home/", http.StatusOK},
		{"home portal issuer unreserved when off", homePortalToken, "", approvalsIssuer, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPortalApprovalsFixture(t)
			f.srv.Policy.PortalApprovalsIssuer = tc.config
			f.h = f.srv.Handler()
			open := f.seedAsk("issuer-fence-test")
			answer := askChoice("a")
			answer.Actor.Issuer = tc.issuer
			reads := f.storeReads
			got := f.do(http.MethodPost, apiv1.PortalAskAnswerPath(open.ID), tc.token, answer)
			if tc.status == http.StatusForbidden {
				wantError(t, got, http.StatusForbidden, apiv1.CodeForbidden)
				if f.storeReads != reads {
					t.Fatal("refused issuer reached the Ask store")
				}
				return
			}
			if got.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", got.Code, tc.status, got.Body)
			}
			stored := decode[apiv1.Ask](t, got)
			if stored.Answer == nil || stored.Answer.AnsweredBy.Issuer != tc.issuer {
				t.Fatal("answer did not record the exact issuer")
			}
		})
	}
}

func TestPortalApprovalsOffAndHomePortalResponses(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	f.srv.Policy.PortalApprovalsIssuer = ""
	f.h = f.srv.Handler()

	// Match the ordinary unknown-caller refusal with an otherwise valid token.
	refused := wantError(t, f.do(http.MethodGet, apiv1.PortalAsksPath+"?state=open", approvalsToken, nil), http.StatusForbidden, apiv1.CodeForbidden)
	if refused.Message != unknownCaller(PortalApprovalsServiceAccount).body.Message {
		t.Fatalf("disabled account was classified: %s", refused.Message)
	}

	for _, route := range []struct{ method, target string }{
		{http.MethodGet, apiv1.PortalAsksPath + "?state=all"},
		{http.MethodGet, apiv1.PortalAsksPath},
		{http.MethodDelete, apiv1.PortalAsksPath},
		{http.MethodGet, "/unknown"},
		{http.MethodGet, apiv1.SessionsPath + "/../sessions"},
	} {
		t.Run(route.method+" "+route.target, func(t *testing.T) {
			f.srv.Policy.PortalApprovalsIssuer = ""
			f.h = f.srv.Handler()
			before := f.do(route.method, route.target, homePortalToken, nil)
			f.srv.Policy.PortalApprovalsIssuer = approvalsIssuer
			f.h = f.srv.Handler()
			after := f.do(route.method, route.target, homePortalToken, nil)
			if before.Code != after.Code || before.Body.String() != after.Body.String() ||
				before.Header().Get("Allow") != after.Header().Get("Allow") ||
				before.Header().Get("Location") != after.Header().Get("Location") {
				t.Fatalf("home portal response changed from %d %s to %d %s", before.Code, before.Body, after.Code, after.Body)
			}
		})
	}
}
