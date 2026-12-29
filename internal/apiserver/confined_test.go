package apiserver

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/asks"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/inbox"
	"github.com/thaynes43/dev-env/internal/providerallowance"
)

func confinedFixture(t *testing.T) (*fixture, apiv1.Session, string) {
	t.Helper()
	f := readyDuetFixture(t, duetPolicy())
	bindCatalogFixture(t, f)
	enableInbox(f)
	f.srv.PrivateProjectTasks, f.srv.ParentNotes, f.srv.InboxQuestions = true, true, true
	req := duetRequest()
	req.Repo, req.Project = "alias", "sample"
	root := createDuet(t, f, req)
	return f, root, bindDuetSessionPod(t, f, root.Name)
}

func duetWorkerRequest() apiv1.CreateSessionRequest {
	return apiv1.CreateSessionRequest{
		Agent: "claude", Mode: "task",
		Prompt: "Read the fixture.",
	}
}

func createConfinedWorker(t *testing.T, f *fixture, token string) apiv1.Session {
	t.Helper()
	res := f.do(http.MethodPost, apiv1.SessionsPath, token, duetWorkerRequest())
	wantStatus(t, res, http.StatusCreated)
	return decode[apiv1.Session](t, res)
}

func TestConfinedMarkAndAdmission(t *testing.T) {
	f, root, rootToken := confinedFixture(t)
	if !root.Confined || !f.session(root.Name).Spec.Confined {
		t.Fatal("Duet create did not persist and show the confined mark")
	}
	for _, token := range []string{tokDuet, tokHuman, rootToken} {
		for _, value := range []any{true, false, nil} {
			reply := f.do(http.MethodPost, apiv1.SessionsPath, token, map[string]any{"confined": value})
			if !strings.Contains(wantError(t, reply, http.StatusBadRequest, apiv1.CodeBadRequest).Message, "unknown field") {
				t.Fatal(reply.Body.String())
			}
		}
	}
	for _, mode := range []string{"interactive", "remote", "local"} {
		req := duetWorkerRequest()
		req.Mode = mode
		wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, rootToken, req), 403, apiv1.CodeForbidden)
		direct := duetRequest()
		direct.Mode = mode
		wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, direct), 422, apiv1.CodeInvalid)
	}
	host := duetWorkerRequest()
	host.Agent, host.Mode, host.FreshHost = "codex", "remote", true
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, rootToken, host), 403, apiv1.CodeForbidden)
	fable := duetWorkerRequest()
	fable.Model = "claude-fable-5-2"
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, rootToken, fable), 422, apiv1.CodeInvalid)
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, apiv1.CreateSessionRequest{
		Repo: "dev-env", Agent: "claude", Model: "claude-fable-5-2", Mode: "task", Profile: "duet",
	}), 422, apiv1.CodeInvalid)
	profile := f.tmpl.Profiles[duetProfile]
	withToken := profile
	withToken.KubernetesAccess = ""
	f.tmpl.Profiles[duetProfile] = withToken
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), 403, apiv1.CodeForbidden)
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, rootToken, duetWorkerRequest()), 403, apiv1.CodeForbidden)
	f.tmpl.Profiles[duetProfile] = profile

	req := duetWorkerRequest()
	req.Profile = "workbench"
	req.IdempotencyKey = "worker-key"
	res := f.do(http.MethodPost, apiv1.SessionsPath, rootToken, req)
	wantStatus(t, res, 201)
	child := decode[apiv1.Session](t, res)
	worker := f.session(child.Name)
	if !child.Confined || !worker.Spec.Confined || worker.Spec.Profile != "duet" ||
		worker.Annotations[callerParentUID] != root.UID {
		t.Fatalf("worker did not inherit the fence and parent UID: %+v", worker.Spec)
	}
	workerToken := bindDuetSessionPod(t, f, child.Name)
	worker.Labels[v1alpha1.LabelDepth] = "0"
	worker.Spec.Limits.MaxWorkers = ptr.To(int32(4))
	f.mustUpdate(worker)
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, workerToken, req), 403, apiv1.CodeForbidden)
	second := createConfinedWorker(t, f, rootToken)
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, rootToken, duetWorkerRequest()), 429, apiv1.CodeLimitExceeded)
	replay := f.do(http.MethodPost, apiv1.SessionsPath, rootToken, req)
	wantStatus(t, replay, 200)
	if decode[apiv1.Session](t, replay).UID != child.UID {
		t.Fatal("worker replay lost its original UID")
	}
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(second.Name), rootToken, nil), 202)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(second.Name), rootToken, nil), 202)

	if err := f.c.Delete(t.Context(), duetPolicy()); err != nil {
		t.Fatal(err)
	}
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), 403, apiv1.CodeForbidden)
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, rootToken, req), 403, apiv1.CodeForbidden)
	wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, workerToken, req), 403, apiv1.CodeForbidden)
	wantStatus(t, f.do(http.MethodGet, apiv1.SessionPath(root.Name), rootToken, nil), 200)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionPath(child.Name)+"/heartbeat", workerToken, protocol.Status{Session: child.Name}), 200)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionOutcomePath(root.Name), rootToken, apiv1.ReportOutcomeRequest{State: "done", Note: "fixture passed"}), 200)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(child.Name), rootToken, nil), 202)
}

func TestConfinedSessionTargetsHideForeignNames(t *testing.T) {
	f, root, rootToken := confinedFixture(t)
	child := createConfinedWorker(t, f, rootToken)
	workerToken := bindDuetSessionPod(t, f, child.Name)
	sibling := createDuet(t, f, duetRequest())
	otherToken := bindDuetSessionPod(t, f, sibling.Name)
	otherChild := createConfinedWorker(t, f, otherToken)
	claimSession(t, f, "meatball-child", meatballAccount)
	claimSession(t, f, "tom-child", humanSA)
	claimSession(t, f, "grandchild", child.Name)
	grandchild := f.session("grandchild")
	grandchild.Spec.Confined = true
	grandchild.Annotations[callerParentUID] = child.UID
	f.mustUpdate(grandchild)

	exec := &fakeExec{out: "fixture log"}
	f.srv.Exec = exec
	f.runPod(child.Name)
	wantStatus(t, f.do(http.MethodGet, apiv1.SessionLogPath(child.Name), rootToken, nil), 200)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionMessagesPath(child.Name), rootToken, apiv1.MessageRequest{Text: "fixture"}), 202)
	wantStatus(t, f.do(http.MethodGet, apiv1.SessionPath(child.Name), rootToken, nil), 200)
	if len(exec.cmds) != 2 {
		t.Fatalf("expected the two child commands: %+v", exec.cmds)
	}
	for _, cmd := range exec.cmds {
		if !strings.Contains(cmd, "--expected-pod-uid") || !strings.Contains(cmd, "--expected-session-uid "+child.UID) {
			t.Fatal(cmd)
		}
	}
	for _, token := range []string{tokDuet, rootToken, workerToken} {
		foreign := []string{"meatball-child", "tom-child", otherChild.Name, grandchild.Name}
		if token != tokDuet {
			foreign = append(foreign, sibling.Name)
		}
		if token == workerToken {
			// The worker's recorded parent is reachable only by parent notes.
			foreign = append(foreign, root.Name)
		}
		for _, route := range []struct {
			method string
			path   func(string) string
			body   any
		}{
			{http.MethodGet, apiv1.SessionPath, nil},
			{http.MethodGet, apiv1.SessionLogPath, nil},
			{http.MethodPost, apiv1.SessionMessagesPath, apiv1.MessageRequest{Text: "fixture"}},
			{http.MethodPost, apiv1.SessionSuspendPath, nil},
			{http.MethodPost, apiv1.SessionResumePath, nil},
			{http.MethodDelete, apiv1.SessionPath, nil},
			{http.MethodPut, apiv1.SessionTitlePath, struct{}{}},
			{http.MethodPost, apiv1.SessionResizePath, struct{}{}},
			{http.MethodGet, apiv1.SessionRaisePath, nil},
			{http.MethodPost, apiv1.SessionOutcomePath, apiv1.ReportOutcomeRequest{State: "done"}},
		} {
			missing := f.do(route.method, route.path("missing"), token, route.body)
			wantError(t, missing, http.StatusForbidden, apiv1.CodeForbidden)
			for _, target := range foreign {
				reply := f.do(route.method, route.path(target), token, route.body)
				if reply.Code != missing.Code || reply.Body.String() != missing.Body.String() {
					t.Fatalf("%s %s inferred existence: %d %s, want %d %s", route.method, route.path(target), reply.Code, reply.Body.String(), missing.Code, missing.Body.String())
				}
			}
		}
	}
	if len(exec.cmds) != 2 {
		t.Fatalf("a refused command reached exec: %+v", exec.cmds)
	}
	workers := decode[apiv1.SessionList](t, f.do(http.MethodGet, apiv1.SessionsPath, rootToken, nil)).Sessions
	if len(workers) != 1 || workers[0].UID != child.UID {
		t.Fatalf("coordinator list escaped its children: %+v", workers)
	}
	// Same-name children with another parent's UID remain foreign.
	worker := f.session(child.Name)
	worker.Annotations[callerParentUID] = sibling.UID
	f.mustUpdate(worker)
	wantError(t, f.do(http.MethodGet, apiv1.SessionPath(child.Name), rootToken, nil), 403, apiv1.CodeForbidden)
}

func TestConfinedInboxAndParentNotes(t *testing.T) {
	f, root, rootToken := confinedFixture(t)
	child := createConfinedWorker(t, f, rootToken)
	workerToken := bindDuetSessionPod(t, f, child.Name)
	outsideToken := claimSession(t, f, "other-tree", humanSA)
	send := f.do(http.MethodPost, apiv1.InboxPath, rootToken, inboxRequest(f, child.Name, "to-worker"))
	wantStatus(t, send, 201)
	note := decode[apiv1.InboxResult](t, send).Message
	wantStatus(t, f.do(http.MethodGet, inboxPath(note), workerToken, nil), 200)
	wantStatus(t, f.do(http.MethodPost, ackPath(note), workerToken, struct{}{}), 201)
	wantError(t, f.do(http.MethodPost, apiv1.InboxPath, workerToken, inboxRequest(f, root.Name, "to-root")), 404, apiv1.CodeNotFound)
	wantError(t, f.do(http.MethodPost, apiv1.InboxPath, rootToken, inboxRequest(f, "other-tree", "to-foreign")), 404, apiv1.CodeNotFound)
	trap := f.do(http.MethodPost, apiv1.InboxPath, outsideToken, inboxRequest(f, child.Name, "foreign-to-worker"))
	wantStatus(t, trap, 201)
	foreign := decode[apiv1.InboxResult](t, trap).Message
	wantError(t, f.do(http.MethodGet, inboxPath(foreign), workerToken, nil), 404, apiv1.CodeNotFound)
	items := decode[apiv1.InboxList](t, f.do(http.MethodGet, apiv1.InboxPath+"?project=sample", workerToken, nil)).Items
	if len(items) != 1 || items[0].Name != note.Name {
		t.Fatalf("inbox showed a foreign message: %+v", items)
	}

	sent := tellParentNote(t, f, workerToken, apiv1.TellParentRequest{Key: "my-result", Text: "fixture result", Kind: inbox.KindResult}, 201)
	if sent.Recipient.UID != root.UID {
		t.Fatal("worker note did not bind its exact parent")
	}
	wantStatus(t, f.do(http.MethodGet, apiv1.ParentNotesPath+"/"+sent.Name, rootToken, nil), 200)
	answerParentTest(t, f, rootToken, sent.Name, "answer-result", "received", 201)
	sentUp := tellParentNote(t, f, rootToken, apiv1.TellParentRequest{Key: "up-result", Text: "root fixture result", Kind: inbox.KindResult}, 201)
	wantStatus(t, f.do(http.MethodGet, apiv1.ParentNotesPath+"/"+sentUp.Name, tokDuet, nil), 200)
	wantError(t, f.do(http.MethodGet, apiv1.ParentNotesPath+"/"+sentUp.Name, workerToken, nil), 404, apiv1.CodeNotFound)
}

func TestConfinedEmptyInboxPageHidesCursor(t *testing.T) {
	f, _, rootToken := confinedFixture(t)
	child := createConfinedWorker(t, f, rootToken)
	worker := bindDuetSessionPod(t, f, child.Name)
	outside := claimSession(t, f, "outside-fixture-tree", humanSA)
	msg := decode[apiv1.InboxResult](t,
		f.do(http.MethodPost, apiv1.InboxPath, outside, inboxRequest(f, child.Name, "hidden-fixture"))).Message
	f.srv.Inbox.Live = interceptor.NewClient(f.c, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, obj, opts...); err != nil {
				return err
			}
			options := (&client.ListOptions{}).ApplyOptions(opts)
			if list, ok := obj.(*coord.InboxMessageList); ok && len(list.Items) == 1 && list.Items[0].Name == msg.Name {
				if options.Continue == "fixture-cursor" {
					list.Items = nil
				} else {
					list.Continue = "fixture-cursor"
				}
			}
			return nil
		},
	})
	path := apiv1.InboxPath + "?project=sample&limit=1"
	rep := f.do(http.MethodGet, path, worker, nil)
	wantStatus(t, rep, 200)
	if page := decode[apiv1.InboxList](t, rep); len(page.Items) != 0 || strings.Contains(rep.Body.String(), "continue") {
		t.Fatalf("the filtered inbox exposed a continuation: %+v", page)
	}
	rep = f.do(http.MethodGet, path+"&box=sent", outside, nil)
	wantStatus(t, rep, 200)
	if page := decode[apiv1.InboxList](t, rep); len(page.Items) != 1 || page.Continue != "fixture-cursor" {
		t.Fatalf("the ordinary inbox changed: %+v", page)
	}
}

func TestReservedConfinedNamesRefusedAtCreate(t *testing.T) {
	const name = "duet-0123456789abcdef0123456789abcdef"
	f := newFixture(t)
	req := task()
	req.Name = name
	err := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokHuman, req), http.StatusForbidden, apiv1.CodeForbidden)
	if !strings.Contains(err.Message, "reserved for Claude Duet") || f.sessionCount() != 0 {
		t.Fatalf("ordinary create result: %+v", err)
	}
	f = summonFixture(t)
	body := `{"name":"` + name + `","mode":"task","lane":"remediation","data":{"alert":"fixture"}}`
	err = wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, tokStranger, body), http.StatusForbidden, apiv1.CodeForbidden)
	if !strings.Contains(err.Message, "reserved for Claude Duet") || f.sessionCount() != 0 {
		t.Fatalf("summon create result: %+v", err)
	}
}

func (*duetFixtureShelf) CheckConfinedRescueMount(context.Context) error { return nil }

func TestConfinedResumeNeedsTheDedicatedShelfMount(t *testing.T) {
	f, root, _ := confinedFixture(t)
	sess := f.session(root.Name)
	if err := f.srv.checkConfinedResume(t.Context(), sess); err != nil {
		t.Fatalf("resume admission should pass with the fixture mount: %v", err)
	}
	f.srv.Shelf = &fakeShelf{}
	if err := f.srv.checkConfinedResume(t.Context(), sess); err == nil ||
		!strings.Contains(err.Error(), protocol.ConfinedRescueClaim) {
		t.Fatalf("resume should require the confined rescue mount: %v", err)
	}
}

type recordingAPIMux struct {
	*http.ServeMux
	patterns []string
}

func (m *recordingAPIMux) Handle(pattern string, h protectedRoute) {
	m.patterns = append(m.patterns, pattern)
	m.ServeMux.Handle(pattern, h)
}

func TestConfinedDefaultDenyWalksTheMux(t *testing.T) {
	f, root, coordinator := confinedFixture(t)
	worker := bindDuetSessionPod(t, f, createConfinedWorker(t, f, coordinator).Name)
	s := f.srv
	s.PortalConversationTargets = map[string]string{"fixture-id": root.Name}
	s.PortalMessageTargets = map[string]string{root.Name: root.UID}
	s.PortalLaunchRepos = map[string]struct{}{"fixture-repo": {}}
	s.PortalQuestionAudit, s.Policy.PortalReaderEnabled = true, true
	s.PortalQuestionProjects = []string{"sample"}
	s.PortalTaskClaims = PortalTaskClaimsConfig{Enabled: true, Projects: []string{"sample"}}
	s.CodexRCEnabled, s.HistoryReads, s.MaintenanceEnabled, s.GrantAttestation = true, true, true, true
	s.Reminders, s.ScheduledWork = &ReminderConfig{}, &ScheduledWorkConfig{Namespace: sessionNS}
	s.Asks, s.CodexHosts = &asks.KubeStore{}, &CodexHostConfig{}
	s.GrantDelegates, s.ReservedDecisionClasses = []string{"fixture/delegate"}, []string{"rd4-hardware"}
	s.ProviderSourceReports = &ProviderSourceReports{
		Enabled: true, Live: f.c, SessionNamespace: sessionNS, PublisherSessionUID: "fixture-id", PublisherServiceAccount: "fixture-account",
		PortalNamespace: portalReaderNamespace, PortalServiceAccount: portalReaderAccount,
		Store: &ProviderSourceReportStore{Writer: f.c, Live: f.c, Namespace: sessionNS, Name: "fixture", DataKey: "report",
			Selection: providerallowance.CurrentSourceSelection{PublisherRef: "fixture-account", ProducerIncarnation: "fixture", SourceGeneration: 1}},
	}
	s.AggregateAllowanceReports = &AggregateAllowanceReports{
		Enabled: true, Live: f.c, SessionNamespace: sessionNS, PublisherSessionUID: "fixture-id", PublisherServiceAccount: "fixture-account",
		PortalNamespace: portalReaderNamespace, PortalServiceAccount: portalReaderAccount,
		Store: &AggregateAllowanceReportStore{Writer: f.c, Live: f.c, Namespace: sessionNS, Name: "fixture", DataKey: "report", MaxAge: time.Minute,
			Registry: providerallowance.NewStaticRegistry(providerallowance.RegistryParts{})},
	}

	mux := &recordingAPIMux{ServeMux: http.NewServeMux()}
	s.registerRoutes(mux)
	// Exercise a registered route absent from the production list. It must
	// be blocked without changing any code in the authorizer.
	mux.Handle("/v1/future", s.serve(route{methods: map[string]handler{http.MethodPost: s.createSession}}))
	f.h = mux
	// Enumerate grants independently of confinedCallerAllowed.
	confined := map[string]string{
		apiv1.SessionsPath: "GET, POST", apiv1.SessionsPath + "/{name}": "GET",
		apiv1.SessionPublishPattern:              "GET, POST",
		apiv1.SessionsPath + "/{name}/heartbeat": "POST", apiv1.SessionsPath + "/{name}/outcome": "POST",
		apiv1.SessionsPath + "/{name}/log": "GET", apiv1.SessionsPath + "/{name}/messages": "POST",
		apiv1.SessionsPath + "/{name}/suspend": "POST", apiv1.SessionsPath + "/{name}/resume": "POST",
		apiv1.InboxPath: "GET, POST", apiv1.InboxPath + "/{message}": "GET", apiv1.InboxPath + "/{message}/ack": "GET, POST",
		apiv1.ParentNotesPath: "GET, POST", apiv1.ParentNotesPath + "/{message}": "GET",
		apiv1.ParentNotesPath + "/{message}/answer": "POST", apiv1.ParentNotesPath + "/{message}/wait": "GET", apiv1.ParentNotesWaitAnyPath: "GET",
	}
	direct := map[string]string{
		apiv1.SessionsPath: "GET, POST", apiv1.SessionsPath + "/{name}": "GET",
		apiv1.SessionsPath + "/{name}/suspend": "POST", apiv1.ParentNotesPath: "GET, POST",
		apiv1.ParentNotesPath + "/{message}": "GET", apiv1.ParentNotesPath + "/{message}/answer": "POST",
	}
	for _, path := range []string{
		ProviderSourceReportPath, ProviderAllowanceReportsPath, apiv1.ScheduledWorkPath, apiv1.RemindersPath,
		apiv1.PortalQuestionAuditPath, apiv1.PortalTaskClaimsPath, apiv1.AsksPath, apiv1.CodexHostsSelectPath,
		apiv1.SessionsPath + "/{name}/codex-thread", apiv1.GrantsPath + "/{name}/decision", "/v1/future",
	} {
		if !slices.Contains(mux.patterns, path) {
			t.Fatalf("proof did not mount optional route %s", path)
		}
	}
	for _, pattern := range mux.patterns {
		path := strings.NewReplacer("{name}", root.Name, "{session}", root.Name, "{message}", missingParentNoteName,
			"{id}", "fixture-id", "{uid}", "fixture-uid", "{context}", "fixture-context",
			"{directory}", "fixture-dir", "{claim}", "fixture-claim", "{thread}", "fixture-thread",
			"{provider}", "claude", "{key}", "fixture-key").Replace(pattern)
		if pattern == apiv1.CanariesPath+"/{id}/result" {
			path += "?sessionUID=11111111-2222-4333-8444-555555555555&context=" + apiv1.ContextName(root.UID, "handoff", "fixture")
		}
		probe := f.do("PROBE", path, coordinator, nil)
		wantStatus(t, probe, 405)
		methods := strings.Split(probe.Header().Get("Allow"), ", ")
		for _, method := range methods {
			for _, caller := range []struct {
				token string
				rules map[string]string
			}{{tokDuet, direct}, {coordinator, confined}, {worker, confined}} {
				workerCreate := caller.token == worker && pattern == apiv1.SessionsPath && method == http.MethodPost
				if slices.Contains(strings.Split(caller.rules[pattern], ", "), method) && !workerCreate {
					continue
				}
				t.Run(method+" "+pattern+" "+caller.token, func(t *testing.T) {
					wantError(t, f.do(method, path, caller.token, struct{}{}), 403, apiv1.CodeForbidden)
				})
			}
		}
	}
}

func TestConfinedWorkerConcurrentAdmissionUsesLedger(t *testing.T) {
	f := liveDuetFixture(t, duetPolicy())
	req := duetRequest()
	req.Limits.MaxWorkers = ptr.To(int32(1))
	root := createDuet(t, f, req)
	bindCatalogFixture(t, f)
	t.Cleanup(func() {
		key := f.srv.Projects.Key
		if err := f.c.Delete(context.Background(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		}); err != nil {
			t.Error(err)
		}
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: root.Name, Namespace: f.srv.Policy.SessionNamespace,
			OwnerReferences: []metav1.OwnerReference{{Name: root.Name, UID: types.UID(root.UID), Kind: "AgentSession",
				APIVersion: v1alpha1.GroupVersion.String(), Controller: ptr.To(true)}}},
		Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName,
			Containers: []corev1.Container{{Name: "fixture", Image: "fixture:1"}}},
	}
	if err := f.c.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	id := saIdentity(pod.Namespace + "/" + controller.ServiceAccountName)
	id.PodName, id.PodUID = pod.Name, string(pod.UID)
	f.auth["fixture-root"] = id
	other := secondDuetReplica(f)
	other.srv.Projects, other.srv.PrivateProjectTasks = f.srv.Projects, true

	both := make(chan struct{})
	var writes, conflicts atomic.Int32
	writer := interceptor.NewClient(f.c, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == duetLedgerName {
				switch writes.Add(1) {
				case 1:
					select {
					case <-both:
					case <-time.After(5 * time.Second):
						return context.DeadlineExceeded
					}
				case 2:
					close(both)
				}
			}
			err := c.Update(ctx, obj, opts...)
			if apierrors.IsConflict(err) {
				conflicts.Add(1)
			}
			return err
		},
	})
	f.srv.Client, other.srv.Client = writer, writer
	status := make(chan int, 2)
	for _, replica := range []*fixture{f, other} {
		go func() {
			res := replica.do(http.MethodPost, apiv1.SessionsPath, "fixture-root", duetWorkerRequest())
			if res.Code != 201 && res.Code != 429 {
				t.Errorf("worker admission: %d %s", res.Code, res.Body.String())
			}
			status <- res.Code
		}()
	}
	results := []int{<-status, <-status}
	slices.Sort(results)
	if !slices.Equal(results, []int{201, 429}) || conflicts.Load() != 1 {
		t.Fatalf("both replicas raced for one slot: statuses %v, conflicts %d", results, conflicts.Load())
	}
	var sessions v1alpha1.AgentSessionList
	if err := f.c.List(t.Context(), &sessions, client.InNamespace(pod.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(sessions.Items) != 2 {
		t.Fatalf("expected the root and one worker, found %d sessions", len(sessions.Items))
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.Charges) != 1 || len(ledger.Workers) != 0 {
		t.Fatalf("worker added a coordinator charge or kept a settled hold: %+v", ledger)
	}
}

func TestConfinedSlotsRequireObservedPodStop(t *testing.T) {
	for _, worker := range []bool{false, true} {
		name := "coordinator"
		if worker {
			name = "worker"
		}
		t.Run(name, func(t *testing.T) {
			policy := duetPolicy()
			policy.Spec.MaxConcurrent = 1
			f := readyDuetFixture(t, policy)
			rootReq := duetRequest()
			rootReq.Limits.MaxWorkers = ptr.To(int32(1))
			root := createDuet(t, f, rootReq)
			target := root
			creator := tokDuet
			var next any = duetRequest()
			if worker {
				bindCatalogFixture(t, f)
				creator = bindDuetSessionPod(t, f, root.Name)
				target = createConfinedWorker(t, f, creator)
				next = duetWorkerRequest()
			}
			token := bindDuetSessionPod(t, f, target.Name)
			var pod corev1.Pod
			if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: sessionNS, Name: target.Name}, &pod); err != nil {
				t.Fatal(err)
			}
			pod.Spec.Containers = []corev1.Container{{Name: controller.ContainerName}, {Name: "sidecar"}}
			f.mustUpdate(&pod)
			f.runPod(target.Name)
			status := protocol.Status{Session: target.Name}
			status.Agent.State = protocol.AgentExited
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionPath(target.Name)+"/heartbeat", token, status), 200)
			if f.session(target.Name).Status.Agent.Status != protocol.AgentExited {
				t.Fatal("the fixture did not store the terminal-looking heartbeat")
			}
			wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, creator, next), 429, apiv1.CodeLimitExceeded)
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(target.Name), creator, nil), 202)
			wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, creator, next), 429, apiv1.CodeLimitExceeded)
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(&pod), &pod); err != nil {
				t.Fatal(err)
			}
			pod.Status.Phase = corev1.PodFailed
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{
				{Name: controller.ContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
				{Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			}
			f.mustStatus(&pod)
			wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, creator, next), 429, apiv1.CodeLimitExceeded)
			pod.Status.ContainerStatuses[1].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
			f.mustStatus(&pod)
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, creator, next), 201)
		})
	}
}

func TestConfinedCreateRequiresAFreeRescueDirectory(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	var reserved []string
	f.srv.Shelf = &duetFixtureShelf{reserve: func(_ context.Context, name string) (bool, error) {
		reserved = append(reserved, name)
		return len(reserved) > 1, nil
	}}
	req := duetRequest()
	req.IdempotencyKey = "coordinator-1"
	wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), 409, apiv1.ReasonStartCharged)
	if len(sessionsIn(t, f)) != 0 {
		t.Fatal("a Session was created over an existing rescue path")
	}
	started := createDuet(t, f, req)
	if len(reserved) != 2 || reserved[0] == reserved[1] || reserved[1] != started.Name {
		t.Fatalf("retry did not reserve a fresh name: %v", reserved)
	}
	f.srv.Shelf = nil
	wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), 503, apiv1.ReasonStartCharged)
	if len(sessionsIn(t, f)) != 1 {
		t.Fatal("a Session was created with no usable shelf")
	}
}

func TestConfinedCreateRechecksPolicyAfterTheShelfReservation(t *testing.T) {
	for _, worker := range []bool{false, true} {
		name := "coordinator"
		if worker {
			name = "worker"
		}
		t.Run(name, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			token := tokDuet
			var req any = duetRequest()
			sessions := 0
			if worker {
				root := createDuet(t, f, duetRequest())
				bindCatalogFixture(t, f)
				token, req, sessions = bindDuetSessionPod(t, f, root.Name), duetWorkerRequest(), 1
			}
			reserved := false
			f.srv.Shelf = &duetFixtureShelf{reserve: func(ctx context.Context, _ string) (bool, error) {
				reserved = true
				return true, f.c.Delete(ctx, duetPolicy())
			}}
			wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, token, req), 403, apiv1.ReasonStartCharged)
			if !reserved || len(sessionsIn(t, f)) != sessions {
				t.Fatal("a Session started after the shelf reservation removed the policy")
			}
		})
	}
}
