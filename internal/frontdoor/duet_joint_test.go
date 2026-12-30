package frontdoor

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	kresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coordv1 "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/inbox"
	"github.com/thaynes43/dev-env/internal/modelgate"
	"github.com/thaynes43/dev-env/internal/templates"
	"github.com/thaynes43/dev-env/internal/testenv"
)

const (
	jointSystem    = "dev-env-system"
	jointSessions  = "fixture-sessions"
	jointDuetSA    = "dev-env-claude-duet"
	jointMeatSA    = "dev-env-meatball"
	jointProject   = "fixture"
	jointNote      = "fixture note asking for a result"
	jointReply     = "fixture result\nsender: made-up-header\n"
	jointForeign   = "another session's unrelated note"
	jointBoardText = "fixture board comment"
	jointScope     = "fixture joint scope"
	jointDaily     = int64(20_000_000_000)
	jointWeekly    = int64(100_000_000_000)
)

func TestDuetJointFrontDoorOperatorAndBoard(t *testing.T) {
	dir := t.TempDir()
	j := newJointOperator(t, filepath.Join(dir, "board.json"), filepath.Join(dir, "enabled"))
	p := newDuetProofOn(t, dir, j.http, j.duetToken, nil)
	boardPath := installDuetOpworkFixture(t, p)
	token := p.login().AccessToken
	tool := func(name string, args any, failed bool, want ...string) string {
		t.Helper()
		return p.wantTool(token, name, args, failed, want...)
	}
	load := func() duetProofBoard { return readDuetProofBoard(t, boardPath) }
	stage := func(id int, status string) {
		t.Helper()
		state := duetProofBoard{Comments: []string{}}
		if id != 41 {
			state = load()
		}
		state.Item = map[string]any{"id": id, "lockVersion": 9, "subject": "Fixture joint story", "customField2": ""}
		state.Status = status
		writeFile(t, boardPath, string(mustJSON(t, state)))
	}
	stage(41, "Ready")
	tool("backlog_find", map[string]any{"text": "Fixture joint"}, false, "#41", "Fixture joint story")
	tool("backlog_show", map[string]any{"id": 41}, false, "#41", "lock=9")
	tool("backlog_comment", map[string]any{"id": 41, "text": jointBoardText}, false, "recorded")
	tool("backlog_create", map[string]any{"epic": 40, "title": "Another bounded task", "scope": "Fixture create scope"}, false, "created", "#42")
	tool("backlog_groom", map[string]any{"id": 41, "lock": 9, "fields": map[string]string{"description": jointScope}}, false, "groomed", "lock=10")
	tool("backlog_order", map[string]any{"id": 41, "priority": "High"}, false, "ordered", "priority: High")
	tool("backlog_status", map[string]any{"id": 41, "status": "In review"}, false, "status set", "In review")
	board := load()
	if !slices.Equal(board.Invocations, []string{"search", "show", "comment", "create", "show", "groom", "show", "order", "show", "status"}) ||
		board.Status != "In review" || !slices.Equal(board.PatchLocks, []int{9, 10, 11}) ||
		len(board.Comments) != 3 || !strings.Contains(board.Comments[0], jointBoardText) || board.Created["id"] != float64(42) {
		t.Fatal("tracker did not observe all seven tools, their locks and their writes under the Duet identity")
	}

	startArgs := func(id int) map[string]any {
		return map[string]any{"item": id, "project": jointProject, "model": "claude-opus-5-6", "hours": 3, "workers": 1}
	}
	deniedStart := func(id, wantCharges int, reason string) {
		t.Helper()
		before := load()
		beforeSessions := j.sessionCount()
		tool("coordinator_start", startArgs(id), true, reason, "No daily start was used", "is unclaimed again")
		after := load()
		if after.Item["customField2"] != "" || after.Status != before.Status || after.Patches != before.Patches+2 ||
			j.charges() != wantCharges || j.sessionCount() != beforeSessions {
			t.Fatal("a refused start did not return its item and preserve the ledger")
		}
	}
	// Keep the operator clock going forward across the window boundaries.
	j.setTime(0, 23, 0)
	deniedStart(41, 0, "outside the start window")
	j.setTime(1, 6, 59)
	deniedStart(41, 0, "outside the start window")
	j.setTime(1, 7, 0)
	j.modelBudget(&jointModelSpend{Daily: jointDaily, Weekly: jointDaily})
	deniedStart(41, 0, "daily model budget")
	j.modelBudget(&jointModelSpend{Weekly: jointWeekly})
	deniedStart(41, 0, "weekly model budget")
	j.modelBudget(nil)
	deniedStart(41, 0, "model ledger is unavailable")
	j.modelBudget(&jointModelSpend{})
	start := func(id int) *v1alpha1.AgentSession {
		t.Helper()
		result := tool("coordinator_start", startArgs(id), false, "name: duet-")
		name := jointField(t, result, "name")
		coordinator := j.session(name)
		board := load()
		if !strings.HasPrefix(name, "duet-") || !coordinator.Spec.Confined || coordinator.Spec.Profile != "duet" ||
			coordinator.Spec.Parent != duetAccount || board.Item["customField2"] != duet || board.Status != "In progress" {
			t.Fatal("coordinator or its tracker claim did not match the Duet policy")
		}
		return coordinator
	}
	root := start(41)
	if j.charges() != 1 || !strings.Contains(root.Spec.Prompt, jointScope) {
		t.Fatal("the first start did not charge once and carry the groomed brief")
	}
	rootToken := j.executor(root)
	var rootPod corev1.Pod
	j.get(client.ObjectKey{Namespace: root.Namespace, Name: root.Name}, &rootPod)
	rootModelToken := j.token(root.Namespace, controller.ServiceAccountName, &rootPod, modelgate.PodAudience)
	j.modelCall(rootModelToken, http.StatusOK)
	const cost = int64(12*4_000 + 7*20_000)
	if err := wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 3*time.Second, true, func(context.Context) (bool, error) {
		var cm corev1.ConfigMap
		j.get(client.ObjectKey{Namespace: jointSystem, Name: "dev-env-duet-models"}, &cm)
		var l struct {
			Spend jointModelSpend            `json:"spend"`
			Calls []struct{ Session string } `json:"calls"`
		}
		err := json.Unmarshal([]byte(cm.Data[duet]), &l)
		return l.Spend.Daily == cost && l.Spend.Weekly == cost && len(l.Calls) == 1 && l.Calls[0].Session == string(root.UID), err
	}); err != nil {
		t.Fatal("the operator did not record the coordinator's measured model cost")
	}
	tool("session_list", nil, false, root.Name)
	tool("session_status", map[string]any{"item": 41}, false, root.Name)
	sent := tool("parent_send", map[string]any{"session": root.Name, "key": "fixture-original", "text": jointNote}, false)
	sentName, sentUID := jointField(t, sent, "name"), jointField(t, sent, "uid")
	original := jointOperatorCall[apiv1.InboxMessage](j, rootToken, http.MethodGet, apiv1.ParentNotesPath+"/"+sentName, nil, http.StatusOK)
	if original.Text != jointNote || original.UID != sentUID {
		t.Fatal("the coordinator did not read the exact note from Duet")
	}
	reply := jointOperatorCall[apiv1.InboxResult](j, rootToken, http.MethodPost, apiv1.ParentNotesPath+"/"+sentName+"/answer",
		apiv1.AnswerParentRequest{Key: "fixture-reply", Text: jointReply}, http.StatusCreated).Message

	// Meatball uses its real CallerPolicy and gets an ordinary coordinator.
	ordinary := jointOperatorCall[apiv1.Session](j, j.meatballToken, http.MethodPost, apiv1.SessionsPath, apiv1.CreateSessionRequest{
		Project: jointProject, Agent: "claude", Model: "claude-opus-5-5", Mode: "task", Profile: "dev",
		Prompt: "Fixture ordinary coordinator", Limits: &apiv1.Limits{Timeout: "4h", MaxWorkers: ptr.To(int32(4))},
	}, http.StatusCreated)
	other := j.session(ordinary.Name)
	if other.Spec.Confined || other.Spec.Profile != "dev" || other.Spec.Parent != jointSystem+"/"+jointMeatSA || j.charges() != 1 {
		t.Fatal("Meatball did not keep its ordinary coordinator and separate admission")
	}
	foreign := jointOperatorCall[apiv1.InboxResult](j, j.executor(other), http.MethodPost, apiv1.ParentNotesPath,
		apiv1.TellParentRequest{Key: "fixture-foreign", Kind: inbox.KindResult, Text: jointForeign}, http.StatusCreated).Message
	listed := tool("parent_waiting", nil, false, reply.Name, "inReplyTo: "+sentName, "inReplyToUID: "+sentUID)
	if strings.Count(listed, "inReplyTo: ") != 1 || strings.Contains(listed, foreign.Name) {
		t.Fatal("a non-reply or another session's note was presented as the answer")
	}
	returned := tool("parent_read", map[string]any{"name": reply.Name}, false, "inReplyTo: "+sentName, "inReplyToUID: "+sentUID)
	var exact string
	if json.Unmarshal([]byte(jointField(t, returned, "text")), &exact) != nil || exact != jointReply {
		t.Fatal("the reply did not match the coordinator's exact text")
	}
	tool("parent_read", map[string]any{"name": foreign.Name}, true)

	workerReq := apiv1.CreateSessionRequest{Project: jointProject, Agent: "claude", Mode: "task", Prompt: "Fixture worker"}
	child := jointOperatorCall[apiv1.Session](j, rootToken, http.MethodPost, apiv1.SessionsPath, workerReq, http.StatusCreated)
	worker := j.session(child.Name)
	if !root.OwnsConfinedWorker(worker) || worker.Spec.Profile != "duet" {
		t.Fatal("the coordinator did not create its own confined worker")
	}
	workerToken := j.executor(worker)
	for _, identity := range []string{rootToken, workerToken} {
		jointOperatorCall[apiv1.ErrorResponse](j, identity, http.MethodPost, apiv1.SessionMessagesPath(other.Name),
			apiv1.MessageRequest{Text: "Fixture cross-session message"}, http.StatusForbidden)
		for _, call := range []struct{ method, path string }{
			{http.MethodGet, apiv1.SessionPath(other.Name)},
			{http.MethodPost, apiv1.SessionSuspendPath(other.Name)},
			{http.MethodDelete, apiv1.SessionPath(worker.Name)},
			{http.MethodPost, apiv1.GrantsPath},
			{http.MethodGet, apiv1.FleetPath},
		} {
			jointOperatorCall[apiv1.ErrorResponse](j, identity, call.method, call.path, nil, http.StatusForbidden)
		}
	}
	// The root may start only its direct children. A supplied parent field
	// cannot turn another allowed root start into a grandchild start.
	thirdLevel := json.RawMessage(fmt.Sprintf(`{"project":"fixture","agent":"claude","mode":"task","prompt":"fixture","parent":%q}`, worker.Name))
	jointOperatorCall[apiv1.ErrorResponse](j, rootToken, http.MethodPost, apiv1.SessionsPath, thirdLevel, http.StatusBadRequest)
	jointOperatorCall[apiv1.ErrorResponse](j, workerToken, http.MethodPost, apiv1.SessionsPath, workerReq, http.StatusForbidden)
	jointOperatorCall[apiv1.ErrorResponse](j, workerToken, http.MethodPost, apiv1.ParentNotesPath+"/"+sentName+"/answer",
		apiv1.AnswerParentRequest{Key: "fixture-wrong-sender", Text: "Fixture wrong reply"}, http.StatusNotFound)

	tool("session_stop", map[string]any{"name": root.Name}, false, "state: stopping", "tracker comment: recorded")
	j.modelCall(rootModelToken, http.StatusForbidden)
	if j.upstream.Load() != 1 {
		t.Fatal("the stopped coordinator reached the model provider")
	}
	j.reconcileStop(worker)
	for _, sess := range []*v1alpha1.AgentSession{root, worker} {
		if stopped := j.session(sess.Name); stopped.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || stopped.UID != sess.UID || !stopped.DeletionTimestamp.IsZero() {
			t.Fatal("stop did not suspend and keep the coordinator and worker")
		}
		j.finishExecutorForCapacity(sess.Name)
	}
	if j.charges() != 1 || j.session(other.Name).Spec.OperatingMode == v1alpha1.OperatingModeSuspended {
		t.Fatal("stopping the tree changed its charge or the other caller's session")
	}

	var last *v1alpha1.AgentSession
	for id := 43; id <= 47; id++ {
		stage(id, "Ready")
		last = start(id)
		if id != 47 {
			tool("session_stop", map[string]any{"name": last.Name}, false, "state: stopping")
		}
	}
	lastItem := load()
	stage(48, "Ready")
	deniedStart(48, 6, "at most 6 starts in 24 hours")

	beforeOperator, beforeTracker := j.calls.Load(), len(load().Invocations)
	writeFile(t, p.cfg.EnabledFile, "false\n")
	if got := p.tool(token, "coordinator_start", startArgs(48)); got.status != http.StatusServiceUnavailable {
		t.Fatalf("off switch gave HTTP %d", got.status)
	}
	writeFile(t, p.cfg.EnabledFile, "true\n")
	now := time.Now().Unix()
	for _, mutate := range []func(map[string]any){
		func(c map[string]any) { c["sub"] = "fixture-wrong-subject" },
		func(c map[string]any) { c["aud"] = []string{issuerClientID} },
		func(c map[string]any) { c["iss"] = "https://issuer.example.invalid/" },
		func(c map[string]any) { c["iat"], c["exp"] = now-400, now-40 },
	} {
		p.challenge(p.tool(p.issuer.sign(t, p.issuer.signer, mutate), "coordinator_start", startArgs(48)), true)
	}
	p.challenge(p.tool("", "coordinator_start", startArgs(48)), false)
	if j.calls.Load() != beforeOperator || len(load().Invocations) != beforeTracker {
		t.Fatal("a rejected or disabled HTTP request reached a backend")
	}
	if err := j.k8s.Delete(t.Context(), j.policy); err != nil {
		t.Fatal(err)
	}
	tool("coordinator_start", startArgs(48), true, "CallerPolicy is unavailable", "No daily start was used")
	if load().Item["customField2"] != "" {
		t.Fatal("the missing policy left an item claimed")
	}
	if foreign, missing := tool("session_stop", map[string]any{"name": other.Name}, true, "no session owned"),
		tool("session_stop", map[string]any{"name": "fixture-missing"}, true, "no session owned"); foreign != missing {
		t.Fatal("a foreign and nonexistent session gave different stop refusals after policy removal")
	}
	// Return the existing tracker fixture to the stopped session's item so
	// opwork can record that stop against its own board entry.
	current := load()
	current.Item, current.Status = lastItem.Item, lastItem.Status
	writeFile(t, boardPath, string(mustJSON(t, current)))
	tool("session_stop", map[string]any{"name": last.Name}, false, "state: stopping", "could not be read back", "tracker comment: recorded")
	if j.session(last.Name).Spec.OperatingMode != v1alpha1.OperatingModeSuspended || j.charges() != 6 {
		t.Fatal("policy removal did not preserve stop and the old charges")
	}
	// An address refusal also goes through the same request audit path.
	if got := p.http(http.MethodPost, mcpPath, token, "", func(r *http.Request) {
		r.Header.Set("Cf-Connecting-Ip", "198.51.100.1")
	}); got.status != http.StatusForbidden {
		t.Fatal("address refusal was not audited")
	}
	p.assertAudit(token, j.duetToken, j.meatballToken, rootToken, workerToken, jointBoardText, jointScope, jointNote, jointReply, jointForeign)
}

type jointOperator struct {
	t                        *testing.T
	k8s                      client.Client
	clientset                kubernetes.Interface
	http                     *httptest.Server
	gate                     *httptest.Server
	upstream                 atomic.Int32
	policy                   *v1alpha1.CallerPolicy
	duetToken, meatballToken string
	baseDay                  time.Time
	now                      atomic.Int64
	calls                    atomic.Int64
}

func startJointEnv(t *testing.T) *testenv.Env {
	t.Helper()
	// Controller-runtime starts subprocesses with the test process environment.
	// This test is serial. Give those subprocesses only the local fixture paths.
	environment := os.Environ()
	clean := make(map[string]string)
	for _, key := range []string{"HOME", "PATH", "TMPDIR", "KUBEBUILDER_ASSETS"} {
		if value, ok := os.LookupEnv(key); ok {
			clean[key] = value
		}
	}
	os.Clearenv()
	defer func() {
		os.Clearenv()
		for _, entry := range environment {
			key, value, _ := strings.Cut(entry, "=")
			if err := os.Setenv(key, value); err != nil {
				t.Error("restore the test process environment")
			}
		}
	}()
	for key, value := range clean {
		if err := os.Setenv(key, value); err != nil {
			t.Fatal("set the local envtest environment")
		}
	}
	env, err := testenv.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	return env
}

func newJointOperator(t *testing.T, boardPath, enabledFile string) *jointOperator {
	t.Helper()
	env := startJointEnv(t)
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{corev1.AddToScheme, authenticationv1.AddToScheme, v1alpha1.AddToScheme, coordv1.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	k8s, err := client.New(env.Config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := kubernetes.NewForConfig(env.Config)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	// Keep the synthetic opening within the lifetime of an executor created
	// by the real Kubernetes clock, even when CI runs before dawn.
	baseDay := now.AddDate(0, 0, -1)
	opening := time.Date(now.Year(), now.Month(), now.Day(), 7, 0, 0, 0, loc)
	if opening.After(now.Add(2 * time.Hour)) {
		baseDay = baseDay.AddDate(0, 0, -1)
	}
	j := &jointOperator{t: t, k8s: k8s, clientset: cs, baseDay: baseDay}
	j.setTime(0, 23, 0)
	for _, namespace := range []string{jointSystem, jointSessions} {
		j.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	}
	for _, key := range []client.ObjectKey{
		{Namespace: jointSystem, Name: jointDuetSA}, {Namespace: jointSystem, Name: jointMeatSA},
		{Namespace: jointSessions, Name: controller.ServiceAccountName},
	} {
		j.create(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})
	}
	frontDoor := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: "fixture-duet-frontdoor"},
		Spec: corev1.PodSpec{ServiceAccountName: jointDuetSA, AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{Name: "frontdoor", Image: "fixture:1"}}},
	}
	j.create(frontDoor)
	j.duetToken, j.meatballToken = j.token(jointSystem, jointDuetSA, frontDoor), j.token(jointSystem, jointMeatSA, nil)
	j.policy = &v1alpha1.CallerPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: duet},
		Spec: v1alpha1.CallerPolicySpec{
			ServiceAccount: duetAccount, Mode: "task", Profile: "duet", MaxConcurrent: 2, MaxTimeout: "3h", MaxWorkers: 2,
			Models:          []string{"claude-opus-5-6", "gpt-6.3-astra", "gpt-6.2-sol"},
			StartWindow:     &v1alpha1.CallerPolicyStartWindow{Timezone: loc.String(), From: "07:00", To: "23:00"},
			MaxStartsPerDay: ptr.To(int32(6)), MaxWorkerStartsPerDay: ptr.To(int32(12)), WeeklyAllowanceCutoffPercent: ptr.To(int32(70)),
		},
	}
	j.create(j.policy)
	j.create(&v1alpha1.CallerPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: meatball},
		Spec: v1alpha1.CallerPolicySpec{
			ServiceAccount: jointSystem + "/" + jointMeatSA, Mode: "task", Profile: "dev", MaxConcurrent: 2, MaxTimeout: "4h", MaxWorkers: 4,
			Models: []string{"claude-opus-5-5", "claude-fable-5-2", "gpt-6-astra"},
		},
	})
	j.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: "dev-env-duet-starts"},
		Data: map[string]string{duet: `{"schema":"dev-env.duet-starts.v1","clock":"1970-01-01T00:00:00Z","charges":[],"resumes":[]}`}})
	j.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: "dev-env-duet-models"}})
	j.modelBudget(&jointModelSpend{})
	writeFile(t, enabledFile, "true\n")
	doc, err := os.ReadFile("../templates/testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tmpl := client.ObjectKey{Namespace: jointSystem, Name: templates.DefaultName}
	j.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: tmpl.Namespace, Name: tmpl.Name},
		Data: map[string]string{templates.Key: strings.Replace(string(doc), "profiles:\n", "profiles:\n  duet:\n    kubernetesAccess: none\n", 1)}})
	catalog := client.ObjectKey{Namespace: jointSystem, Name: "dev-env-project-catalog"}
	j.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: catalog.Namespace, Name: catalog.Name}, Data: map[string]string{
		"catalog.json": `{"version":1,"repositories":{"dev-env":{"github":"thaynes43/dev-env"}},"projects":{"fixture":{"repositories":[{"name":"dev-env"}],"rules":"Fixture project rules"}}}`,
	}})
	j.gate = httptest.NewUnstartedServer(nil)
	t.Cleanup(j.gate.Close)
	operator := (&apiserver.Server{
		Client: k8s, Live: k8s, Auth: apiserver.TokenReviewer{Client: k8s}, Log: logr.Discard(), Now: j.time,
		ModelGate: apiserver.ModelGateConfig{URL: "https://" + j.gate.Listener.Addr().String(), EnabledFile: enabledFile, Daily: jointDaily, Weekly: jointWeekly},
		Policy:    apiserver.Policy{SessionNamespace: jointSessions, SessionServiceAccount: controller.ServiceAccountName},
		Templates: apiserver.TemplatesFrom(k8s, tmpl), Shelf: jointRescueReservation{root: t.TempDir()},
		Projects: &apiserver.CatalogBinding{Key: catalog, CloneOwner: "thaynes43"}, PrivateProjectTasks: true,
		Inbox: &inbox.KubeStore{Client: k8s, Live: k8s, Namespace: jointSystem}, InboxProjects: []string{jointProject},
		ParentNotes: true, InboxQuestions: true,
	}).Handler()
	j.http = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j.calls.Add(1)
		if r.Method == http.MethodPost && r.URL.Path == apiv1.SessionsPath && r.Header.Get("Authorization") == "Bearer "+j.duetToken {
			var board duetProofBoard
			raw, err := os.ReadFile(boardPath)
			if err != nil || json.Unmarshal(raw, &board) != nil || board.Item["customField2"] != duet || board.Status != "In progress" {
				t.Error("the operator was called to start before the Duet board claim")
			}
		}
		operator.ServeHTTP(w, r)
	}))
	t.Cleanup(j.http.Close)
	j.startGate(enabledFile)
	return j
}

func (j *jointOperator) setTime(day, hour, minute int) {
	date := j.baseDay.AddDate(0, 0, day)
	j.now.Store(time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, date.Location()).Unix())
}

func (j *jointOperator) time() time.Time { return time.Unix(j.now.Load(), 0).UTC() }

func (j *jointOperator) create(obj client.Object) {
	j.t.Helper()
	if err := j.k8s.Create(j.t.Context(), obj); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jointOperator) get(key client.ObjectKey, obj client.Object) {
	j.t.Helper()
	if err := j.k8s.Get(j.t.Context(), key, obj); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jointOperator) session(name string) *v1alpha1.AgentSession {
	j.t.Helper()
	var sess v1alpha1.AgentSession
	j.get(client.ObjectKey{Namespace: jointSessions, Name: name}, &sess)
	return &sess
}

func (j *jointOperator) sessionCount() int {
	j.t.Helper()
	var list v1alpha1.AgentSessionList
	if err := j.k8s.List(j.t.Context(), &list, client.InNamespace(jointSessions)); err != nil {
		j.t.Fatal(err)
	}
	return len(list.Items)
}

func (j *jointOperator) charges() int {
	j.t.Helper()
	var cm corev1.ConfigMap
	j.get(client.ObjectKey{Namespace: jointSystem, Name: "dev-env-duet-starts"}, &cm)
	var ledger struct{ Charges []json.RawMessage }
	if err := json.Unmarshal([]byte(cm.Data[duet]), &ledger); err != nil || ledger.Charges == nil {
		j.t.Fatal("could not read the operator's durable start ledger")
	}
	return len(ledger.Charges)
}

type jointModelSpend struct {
	Daily  int64 `json:"daily"`
	Weekly int64 `json:"weekly"`
}

func (j *jointOperator) modelBudget(spend *jointModelSpend) {
	j.t.Helper()
	var cm corev1.ConfigMap
	j.get(client.ObjectKey{Namespace: jointSystem, Name: "dev-env-duet-models"}, &cm)
	cm.Data = nil
	if spend != nil {
		cm.Data = map[string]string{duet: string(mustJSON(j.t, map[string]any{
			"schema": "dev-env.duet-models.v1", "clock": j.time(), "spend": spend, "calls": []json.RawMessage{},
		}))}
	}
	if err := j.k8s.Update(j.t.Context(), &cm); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jointOperator) token(namespace, account string, pod *corev1.Pod, audiences ...string) string {
	j.t.Helper()
	if len(audiences) == 0 {
		audiences = []string{apiv1.TokenAudience}
	}
	spec := authenticationv1.TokenRequestSpec{Audiences: audiences}
	if pod != nil {
		spec.BoundObjectRef = &authenticationv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: pod.Name, UID: pod.UID}
	}
	issued, err := j.clientset.CoreV1().ServiceAccounts(namespace).CreateToken(j.t.Context(), account,
		&authenticationv1.TokenRequest{Spec: spec}, metav1.CreateOptions{})
	if err != nil {
		j.t.Fatal(err)
	}
	return issued.Status.Token
}

func (j *jointOperator) executor(sess *v1alpha1.AgentSession) string {
	j.t.Helper()
	owner := *metav1.NewControllerRef(sess, v1alpha1.GroupVersion.WithKind("AgentSession"))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: sess.Namespace, Name: sess.Name, OwnerReferences: []metav1.OwnerReference{owner}},
		Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName, AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{Name: controller.ContainerName, Image: "fixture:1"}}},
	}
	if sess.Spec.Confined {
		pod.Labels = map[string]string{v1alpha1.LabelProfile: "duet"}
		pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: protocol.ConfinedEnv, Value: "true"}}
	}
	j.create(pod)
	if sess.Spec.Confined {
		j.markRunning(pod)
	}
	j.create(&corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: sess.Namespace, Name: controller.HomeClaimName(sess.Name), OwnerReferences: []metav1.OwnerReference{owner}},
		Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: kresource.MustParse("1Gi")}}},
	})
	return j.token(sess.Namespace, controller.ServiceAccountName, pod)
}

func (j *jointOperator) reconcileStop(worker *v1alpha1.AgentSession) {
	j.t.Helper()
	// The worker's normal reconciler sees its parent's committed stop and
	// persists the inherited stop before any pod rescue runs.
	reconciler := &controller.Reconciler{Client: j.k8s, APIReader: j.k8s}
	if _, err := reconciler.Reconcile(j.t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(worker)}); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jointOperator) finishExecutorForCapacity(name string) {
	j.t.Helper()
	var pod corev1.Pod
	j.get(client.ObjectKey{Namespace: jointSessions, Name: name}, &pod)
	var home corev1.PersistentVolumeClaim
	j.get(client.ObjectKey{Namespace: jointSessions, Name: controller.HomeClaimName(name)}, &home)
	if !pod.DeletionTimestamp.IsZero() || !home.DeletionTimestamp.IsZero() {
		j.t.Fatal("stop deleted an executor or its HOME before rescue")
	}
	// envtest has no kubelet. Record an ended executor so later starts can
	// use its slot while keeping the Pod object and claim in this proof.
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: controller.ContainerName, Image: "fixture:1",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}
	if err := j.k8s.Status().Update(j.t.Context(), &pod); err != nil {
		j.t.Fatal(err)
	}
}

// The joint test covers the operator's decisions. No shelf or kubelet runs in
// envtest, so this fixture makes the reservation in its own temporary folder.
type jointRescueReservation struct{ root string }

func (s jointRescueReservation) ReserveRescueDirectory(_ context.Context, name string) (bool, error) {
	err := os.Mkdir(filepath.Join(s.root, name), 0o700)
	return err == nil, err
}

func (jointRescueReservation) Hold(context.Context, string) (protocol.HoldResult, error) {
	return protocol.HoldResult{}, fmt.Errorf("unexpected rescue hold in the joint test")
}

func (jointRescueReservation) List(context.Context, string) (protocol.RescueList, error) {
	return protocol.RescueList{}, fmt.Errorf("unexpected rescue list in the joint test")
}

func jointOperatorCall[T any](j *jointOperator, token, method, path string, input any, want int) T {
	j.t.Helper()
	var body io.Reader
	if input != nil {
		body = bytes.NewReader(mustJSON(j.t, input))
	}
	req, err := http.NewRequestWithContext(j.t.Context(), method, j.http.URL+path, body)
	if err != nil {
		j.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := j.http.Client().Do(req)
	if err != nil {
		j.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		j.t.Fatal(err)
	}
	if res.StatusCode != want {
		j.t.Fatalf("operator %s %s returned HTTP %d, want %d: %s", method, path, res.StatusCode, want, raw)
	}
	var result T
	if err := json.Unmarshal(raw, &result); err != nil {
		j.t.Fatal(err)
	}
	return result
}

func jointField(t *testing.T, result, name string) string {
	t.Helper()
	for line := range strings.SplitSeq(result, "\n") {
		if value, ok := strings.CutPrefix(line, name+": "); ok && value != "" {
			return value
		}
	}
	t.Fatalf("result omitted %s", name)
	return ""
}

type jointModelTransport func(*http.Request) (*http.Response, error)

func (f jointModelTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (j *jointOperator) startGate(enabledFile string) {
	t := j.t
	t.Helper()
	const account, key, workspace = "dev-env-model-gate", "sk-ant-api03-SYNTHETIC-JOINT-KEY", "wrkspc_joint_fixture"
	j.create(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: account}})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: "fixture-model-gate"},
		Spec: corev1.PodSpec{ServiceAccountName: account, AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{Name: controller.ContainerName, Image: "fixture:1"}}},
	}
	j.create(pod)
	j.markRunning(pod)
	dir := t.TempDir()
	ca, token, keyFile := filepath.Join(dir, "operator.pem"), filepath.Join(dir, "operator.token"), filepath.Join(dir, "key")
	writeFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: j.http.Certificate().Raw})))
	writeFile(t, token, j.token(jointSystem, account, pod))
	writeFile(t, keyFile, key)
	handler, err := modelgate.New(modelgate.Config{
		EnabledFile: enabledFile, APIKeyFile: keyFile, WorkspaceID: workspace,
		OperatorURL: j.http.URL, OperatorCAFile: ca, OperatorTokenFile: token,
		UpstreamTransport: jointModelTransport(func(r *http.Request) (*http.Response, error) {
			j.upstream.Add(1)
			if r.URL.String() != "https://api.anthropic.com/v1/messages" || r.Header.Get("X-Api-Key") != key ||
				r.Header.Get("Authorization") != "" {
				t.Error("gate routed the model call with the wrong endpoint or credential")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Anthropic-Workspace-Id": {workspace}, "Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"type":"message","usage":{"input_tokens":12,"output_tokens":7},"content":[{"type":"text","text":"joint model fixture"}]}`)),
			}, nil
		}),
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	j.gate.Config.Handler = handler
	j.gate.StartTLS()
}

func (j *jointOperator) markRunning(pod *corev1.Pod) {
	j.t.Helper()
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: controller.ContainerName, Image: "fixture:1",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}}}
	if err := j.k8s.Status().Update(j.t.Context(), pod); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jointOperator) modelCall(token string, status int) {
	j.t.Helper()
	req, err := http.NewRequestWithContext(j.t.Context(), http.MethodPost, j.gate.URL+modelgate.MessagesPath,
		strings.NewReader(`{"model":"claude-opus-5-6","max_tokens":32,"messages":[{"role":"user","content":"joint fixture"}]}`))
	if err != nil {
		j.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := j.gate.Client().Do(req)
	if err != nil {
		j.t.Fatal("joint model request failed")
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status {
		j.t.Fatalf("joint model request returned %d, wanted %d", res.StatusCode, status)
	}
	if status == 200 && !bytes.Contains(body, []byte("joint model fixture")) {
		j.t.Fatal("gate lost the upstream answer")
	}
}
