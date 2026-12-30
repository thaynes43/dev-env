package frontdoor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coordv1 "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/inbox"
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
)

func TestDuetJointFrontDoorOperatorAndBoard(t *testing.T) {
	dir := t.TempDir()
	j := newJointOperator(t, filepath.Join(dir, "board.json"))
	p := newDuetProofOn(t, dir, j.http, j.duetToken)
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
		return map[string]any{"item": id, "project": jointProject, "model": "claude-opus-5-5", "hours": 4, "workers": 4}
	}
	start := func(id int) *v1alpha1.AgentSession {
		t.Helper()
		result := tool("coordinator_start", startArgs(id), false, "name:")
		coordinator := j.session(jointField(t, result, "name"))
		board := load()
		if coordinator.Spec.Profile != "dev" || coordinator.Spec.Parent != duetAccount ||
			board.Item["customField2"] != duet || board.Status != "In progress" {
			t.Fatal("coordinator or its tracker claim did not match the Duet policy")
		}
		return coordinator
	}
	root := start(41)
	if !strings.Contains(root.Spec.Prompt, jointScope) {
		t.Fatal("the first start did not carry the groomed brief")
	}
	rootPod := j.executor(root)
	rootToken := j.token(root.Namespace, rootPod.Spec.ServiceAccountName, rootPod)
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

	// Send the same launch options through Meatball's request builder and the
	// real operator, then compare both stored Sessions and built executor pods.
	req, err := agentrun.PrepareCoordinatorStart(agentrun.CoordinatorStartInput{
		Item: 41, Project: jointProject, Model: "claude-opus-5-5", Hours: 4, Workers: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	ordinary := jointOperatorCall[apiv1.Session](j, j.meatballToken, http.MethodPost, apiv1.SessionsPath, req, http.StatusCreated)
	other := j.session(ordinary.Name)
	otherPod := j.executor(other)
	otherToken := j.token(other.Namespace, otherPod.Spec.ServiceAccountName, otherPod)
	assertJointCoordinatorParity(t, root, other, rootPod, otherPod, req.IdempotencyKey)
	foreign := jointOperatorCall[apiv1.InboxResult](j, otherToken, http.MethodPost, apiv1.ParentNotesPath,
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

	for _, boundary := range []struct {
		token, foreignSession, foreignNote, stopMethod, stopPath, ownSession string
	}{
		{j.duetToken, other.Name, foreign.Name, http.MethodPost, apiv1.SessionSuspendPath(other.Name), root.Name},
		{j.meatballToken, root.Name, reply.Name, http.MethodDelete, apiv1.SessionPath(root.Name), other.Name},
	} {
		sessions := jointOperatorCall[apiv1.SessionList](j, boundary.token, http.MethodGet, apiv1.SessionsPath, nil, http.StatusOK)
		if len(sessions.Sessions) != 1 || sessions.Sessions[0].Name != boundary.ownSession {
			t.Fatal("caller list included another caller's session")
		}
		jointOperatorCall[apiv1.ErrorResponse](j, boundary.token, http.MethodGet, apiv1.SessionPath(boundary.foreignSession), nil, http.StatusForbidden)
		jointOperatorCall[apiv1.ErrorResponse](j, boundary.token, boundary.stopMethod, boundary.stopPath, nil, http.StatusForbidden)
		jointOperatorCall[apiv1.ErrorResponse](j, boundary.token, http.MethodPost, apiv1.ParentNotesPath,
			apiv1.TellParentRequest{Session: boundary.foreignSession, Key: "cross-send", Text: jointNote}, http.StatusNotFound)
		jointOperatorCall[apiv1.ErrorResponse](j, boundary.token, http.MethodGet, apiv1.ParentNotesPath+"/"+boundary.foreignNote, nil, http.StatusNotFound)
		jointOperatorCall[apiv1.ErrorResponse](j, boundary.token, http.MethodPost, apiv1.ParentNotesPath+"/"+boundary.foreignNote+"/answer",
			apiv1.AnswerParentRequest{Key: "cross-answer", Text: jointNote}, http.StatusNotFound)
	}
	jointOperatorCall[apiv1.ErrorResponse](j, j.duetToken, http.MethodDelete, apiv1.SessionPath(root.Name), nil, http.StatusForbidden)

	workerReq := apiv1.CreateSessionRequest{Project: jointProject, Agent: "claude", Mode: "task", Model: "claude-sonnet-5-5", Prompt: "Fixture worker"}
	child := jointOperatorCall[apiv1.Session](j, rootToken, http.MethodPost, apiv1.SessionsPath, workerReq, http.StatusCreated)
	if worker := j.session(child.Name); worker.Spec.Parent != root.Name || worker.Spec.Profile != "dev" {
		t.Fatal("the coordinator did not dispatch an ordinary worker")
	}
	tool("session_stop", map[string]any{"name": root.Name}, false, "state: stopping", "tracker comment: recorded")
	if stopped := j.session(root.Name); stopped.Spec.OperatingMode != v1alpha1.OperatingModeSuspended ||
		stopped.UID != root.UID || !stopped.DeletionTimestamp.IsZero() {
		t.Fatal("stop did not acknowledge suspension and retain the coordinator")
	}
	var home corev1.PersistentVolumeClaim
	j.get(client.ObjectKey{Namespace: root.Namespace, Name: controller.HomeClaimName(root.Name)}, &home)
	if !home.DeletionTimestamp.IsZero() || j.session(other.Name).Spec.OperatingMode == v1alpha1.OperatingModeSuspended {
		t.Fatal("stop deleted HOME or changed the other caller's session")
	}

	owner := jointTransfer(t, p, root.Name, 41, int(load().Item["lockVersion"].(float64)))
	if load().Item["customField2"] != owner {
		t.Fatal("the coordinator did not take over the board claim")
	}
	closeArgs := map[string]any{"id": 41, "evidence": "Fixture task and workers finished."}
	tool("backlog_close", closeArgs, true, "task is not proven finished")
	j.markFinished(root.Name, true)
	tool("backlog_close", closeArgs, false, "completed (read back)")
	closed := load()
	if closed.Status != "Accepted" || closed.Item["customField2"] != duet ||
		!strings.Contains(strings.Join(closed.Comments, "\n"), "finished coordinator "+root.Name) {
		t.Fatal("Duet did not complete through a lock-checked takeover")
	}

	stage(45, "Ready")
	beforeDirect := load()
	neverTransferred := start(45)
	j.markFinished(neverTransferred.Name, false)
	tool("backlog_close", map[string]any{"id": 45, "evidence": "Fixture task finished before taking the claim."}, false, "completed (read back)")
	if direct := load(); direct.Status != "Accepted" || direct.Item["customField2"] != duet ||
		len(direct.PatchLocks) != len(beforeDirect.PatchLocks)+2 {
		t.Fatal("Duet did not complete directly when it still held the original claim")
	}

	for id := 43; id <= 44; id++ {
		stage(id, "Ready")
		start(id)
	}
	stage(48, "Ready")
	before := load()
	tool("coordinator_start", startArgs(48), true, "at most 2 unfinished sessions", "is unclaimed again")
	if after := load(); after.Item["customField2"] != "" || after.Status != before.Status || after.Patches != before.Patches+2 {
		t.Fatal("the refused start did not restore its claim")
	}
	// Inject a transfer after the claim, before the operator's refusal arrives.
	// Every board write still goes through the real opwork command and lock.
	stage(49, "Ready")
	beforeTransfer := load()
	j.transfer.Store(true)
	tool("coordinator_start", startArgs(49), true, "changed after the claim")
	if after := load(); after.Item["customField2"] != "agent | worktree fixture-transferred | branch agent/fixture-transferred" ||
		after.Status != "In progress" || !slices.Equal(after.PatchLocks, append(beforeTransfer.PatchLocks, 9, 10)) {
		t.Fatal("the refused start overwrote the coordinator's transferred claim")
	}
	stage(48, "Ready")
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
	tool("coordinator_start", startArgs(48), true, "CallerPolicy is unavailable")
	tool("session_stop", map[string]any{"name": root.Name}, true, "no session owned")
	if load().Item["customField2"] != "" {
		t.Fatal("the missing policy left an item claimed")
	}
	if foreign, missing := tool("session_stop", map[string]any{"name": other.Name}, true, "no session owned"),
		tool("session_stop", map[string]any{"name": "fixture-missing"}, true, "no session owned"); foreign != missing {
		t.Fatal("a foreign and nonexistent session gave different stop refusals after policy removal")
	}
	// An address refusal also goes through the same request audit path.
	if got := p.http(http.MethodPost, mcpPath, token, "", func(r *http.Request) {
		r.Header.Set("Cf-Connecting-Ip", "198.51.100.1")
	}); got.status != http.StatusForbidden {
		t.Fatal("address refusal was not audited")
	}
	p.assertAudit(token, j.duetToken, j.meatballToken, rootToken, otherToken, jointBoardText, jointScope, jointNote, jointReply, jointForeign)
}

type jointOperator struct {
	t                        *testing.T
	k8s                      client.Client
	clientset                kubernetes.Interface
	http                     *httptest.Server
	policy                   *v1alpha1.CallerPolicy
	duetToken, meatballToken string
	templates                client.ObjectKey
	transfer                 atomic.Bool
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

func newJointOperator(t *testing.T, boardPath string) *jointOperator {
	t.Helper()
	env := startJointEnv(t)
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{corev1.AddToScheme, authenticationv1.AddToScheme, schedulingv1.AddToScheme, v1alpha1.AddToScheme, coordv1.AddToScheme} {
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
	j := &jointOperator{t: t, k8s: k8s, clientset: cs}
	for _, namespace := range []string{jointSystem, jointSessions} {
		j.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	}
	for _, key := range []client.ObjectKey{
		{Namespace: jointSystem, Name: jointDuetSA}, {Namespace: jointSystem, Name: jointMeatSA},
		{Namespace: jointSessions, Name: controller.ServiceAccountName},
	} {
		j.create(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})
	}
	j.create(&schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: controller.PriorityClassName}, Value: -10})
	frontDoor := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: "fixture-duet-frontdoor"},
		Spec: corev1.PodSpec{ServiceAccountName: jointDuetSA, AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{Name: "frontdoor", Image: "fixture:1"}}},
	}
	j.create(frontDoor)
	j.duetToken, j.meatballToken = j.token(jointSystem, jointDuetSA, frontDoor), j.token(jointSystem, jointMeatSA, nil)
	policy := v1alpha1.CallerPolicySpec{
		ServiceAccount: apiv1.MeatballServiceAccount, Mode: "task", Profile: "dev", MaxConcurrent: 2,
		MaxTimeout: "4h", MaxWorkers: 4, Models: []string{"claude-opus-5-5", "claude-fable-5-2", "gpt-6-astra"},
	}
	j.create(&v1alpha1.CallerPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: meatball}, Spec: policy})
	policy.ServiceAccount = duetAccount
	j.policy = &v1alpha1.CallerPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: jointSystem, Name: duet}, Spec: policy}
	j.create(j.policy)
	doc, err := os.ReadFile("../templates/testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	j.templates = client.ObjectKey{Namespace: jointSystem, Name: templates.DefaultName}
	j.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: j.templates.Namespace, Name: j.templates.Name},
		Data: map[string]string{templates.Key: string(doc)}})
	catalog := client.ObjectKey{Namespace: jointSystem, Name: "dev-env-project-catalog"}
	j.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: catalog.Namespace, Name: catalog.Name}, Data: map[string]string{
		"catalog.json": `{"version":1,"repositories":{"dev-env":{"github":"thaynes43/dev-env"}},"projects":{"fixture":{"repositories":[{"name":"dev-env"}],"rules":"Fixture project rules"}}}`,
	}})
	operator := (&apiserver.Server{
		Client: k8s, Live: k8s, Auth: apiserver.TokenReviewer{Client: k8s}, Log: logr.Discard(),
		Policy:    apiserver.Policy{SessionNamespace: jointSessions, SessionServiceAccount: controller.ServiceAccountName},
		Templates: apiserver.TemplatesFrom(k8s, j.templates),
		Projects:  &apiserver.CatalogBinding{Key: catalog, CloneOwner: "thaynes43"}, PrivateProjectTasks: true,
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
			if j.transfer.Swap(false) {
				// Inject the other actor through the same helper before the
				// front door receives a definite pre-create refusal.
				runJointClaim(t, filepath.Join(filepath.Dir(boardPath), "opwork"), filepath.Join(filepath.Dir(boardPath), "tracker"),
					"fixture-transferred", 49, 10)
				writeJSON(w, http.StatusUnprocessableEntity, apiv1.ErrorResponse{Error: apiv1.Error{
					Code: apiv1.CodeInvalid, Message: "fixture confirmed refusal",
				}})
				return
			}
		}
		operator.ServeHTTP(w, r)
	}))
	t.Cleanup(j.http.Close)
	return j
}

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

func (j *jointOperator) token(namespace, account string, pod *corev1.Pod) string {
	j.t.Helper()
	spec := authenticationv1.TokenRequestSpec{Audiences: []string{apiv1.TokenAudience}}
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

func jointTransfer(t *testing.T, p *duetProof, name string, id, lock int) string {
	t.Helper()
	return runJointClaim(t, p.cfg.Opwork, p.cfg.TrackerFile, name, id, lock)
}

func runJointClaim(t *testing.T, helper, tokenFile, name string, id, lock int) string {
	t.Helper()
	owner := fmt.Sprintf("agent | worktree %s | branch agent/%s", name, name)
	cmd := exec.CommandContext(t.Context(), helper, "--project=haynes-engineering", "claim",
		fmt.Sprint(id), "--force", fmt.Sprintf("--expect-lock=%d", lock))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "OPWORK_SESSION=" + owner, "OPWORK_AGENT=agent",
		"OPWORK_WRITE_ORIGIN=agent", "OPWORK_TOKEN_FILE=" + tokenFile}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("fixture transfer failed: %v\n%s", err, output)
	}
	return owner
}

func (j *jointOperator) markFinished(name string, reclaimed bool) {
	j.t.Helper()
	s := j.session(name)
	now := metav1.Now()
	s.Status.Phase = v1alpha1.PhaseSuspended
	s.Status.Agent = &v1alpha1.AgentStatus{
		Status: "exited", Task: &v1alpha1.TaskStatus{FinishedAt: now, Subtype: "success", NumTurns: 1},
	}
	if reclaimed {
		// envtest has no kubelet. Model the controller's durable status
		// after reclaim so the front door reads it through the real API.
		s.Status.Conditions = []metav1.Condition{{
			Type: conditionTerminalTaskReclaim, Status: metav1.ConditionTrue, Reason: "Reclaimed",
			LastTransitionTime: now, Message: "fixture executor and workers stopped",
		}}
	}
	if err := j.k8s.Status().Update(j.t.Context(), s); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jointOperator) executor(sess *v1alpha1.AgentSession) *corev1.Pod {
	j.t.Helper()
	reconciler := &controller.Reconciler{Client: j.k8s, APIReader: j.k8s, Templates: j.templates, APIURL: j.http.URL}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sess)}
	// The first reconcile may add the finalizer before constructing the pod.
	for range 2 {
		if _, err := reconciler.Reconcile(j.t.Context(), request); err != nil {
			j.t.Fatal(err)
		}
	}
	var pod corev1.Pod
	j.get(request.NamespacedName, &pod)
	return &pod
}

func assertJointCoordinatorParity(t *testing.T, duetSession, meatballSession *v1alpha1.AgentSession, duetPod, meatballPod *corev1.Pod, meatballKey string) {
	t.Helper()
	if duetSession.Spec.Parent != duetAccount || meatballSession.Spec.Parent != apiv1.MeatballServiceAccount ||
		duetSession.Spec.Prompt == meatballSession.Spec.Prompt ||
		duetSession.Labels[v1alpha1.LabelIdempotencyKey] != "coordinator-41-claim-13" ||
		meatballSession.Labels[v1alpha1.LabelIdempotencyKey] != meatballKey {
		t.Fatal("the created sessions did not carry distinct caller, brief and claim identity")
	}
	left, right := duetSession.Spec, meatballSession.Spec
	left.Parent, left.Prompt = right.Parent, right.Prompt
	if !bytes.Equal(mustJSON(t, right), mustJSON(t, left)) {
		t.Fatal("session specs differ beyond the parent and brief")
	}

	normalize := func(pod *corev1.Pod, sess *v1alpha1.AgentSession) []byte {
		t.Helper()
		obj := pod.DeepCopy()
		if obj.Name != sess.Name || obj.Labels[v1alpha1.LabelSession] != sess.Name ||
			len(obj.OwnerReferences) != 1 || obj.OwnerReferences[0].Name != sess.Name ||
			obj.OwnerReferences[0].UID != sess.UID || obj.Spec.ServiceAccountName != controller.ServiceAccountName {
			t.Fatal("the pod is not an ordinary executor bound to its Session")
		}
		obj.Labels[v1alpha1.LabelSession] = "fixture-session"
		obj.OwnerReferences[0].Name, obj.OwnerReferences[0].UID = "fixture-session", "fixture-session-uid"
		obj.ObjectMeta = metav1.ObjectMeta{
			Namespace: obj.Namespace, Labels: obj.Labels, Annotations: obj.Annotations,
			OwnerReferences: obj.OwnerReferences, Finalizers: obj.Finalizers,
		}
		spec := &obj.Spec
		for i := range spec.Volumes {
			if pvc := spec.Volumes[i].PersistentVolumeClaim; pvc != nil && pvc.ClaimName == controller.HomeClaimName(sess.Name) {
				pvc.ClaimName = "fixture-home"
			}
		}
		for i := range spec.Containers {
			for j, e := range spec.Containers[i].Env {
				if e.Name != protocol.SessionEnv {
					continue
				}
				var doc protocol.Session
				if err := json.Unmarshal([]byte(e.Value), &doc); err != nil || doc.Name != sess.Name ||
					doc.SessionUID != string(sess.UID) || doc.Prompt != sess.Spec.Prompt {
					t.Fatal("executor identity or brief does not match its Session")
				}
				doc.Name, doc.SessionUID, doc.Prompt = "", "", ""
				spec.Containers[i].Env[j].Value = string(mustJSON(t, doc))
			}
		}
		obj.Status = corev1.PodStatus{}
		return mustJSON(t, obj)
	}
	if !bytes.Equal(normalize(meatballPod, meatballSession), normalize(duetPod, duetSession)) {
		t.Fatal("executor pods differ beyond the session name, UID and brief")
	}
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
