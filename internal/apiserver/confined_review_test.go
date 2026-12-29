package apiserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestConfinedModelGateAndForbiddenMountsRefuseBeforeCharging(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	ready, gate := f.srv.ConfinedModelReady, f.srv.ModelGate
	f.srv.ConfinedModelReady, f.srv.ModelGate = nil, ModelGateConfig{}
	req := duetRequest()
	for _, provider := range []string{"claude", "codex"} {
		if provider == "codex" {
			req.Agent, req.Model = "codex", "gpt-6.2-sol"
		}
		reply := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req)
		want := wantError(t, reply, 403, apiv1.CodeForbidden)
		if want.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(want.Message, "model gate is not ready") {
			t.Fatalf("wrong model gate refusal: %+v", want)
		}
	}
	f.srv.ConfinedModelReady, f.srv.ModelGate = ready, gate
	profile := f.tmpl.Profiles[duetProfile]
	for _, name := range []string{"gh-token", "codex-access"} {
		profile.Mounts = []templates.Mount{{Name: name, Path: "/creds", Secret: "fixture"}}
		f.tmpl.Profiles[duetProfile] = profile
		reply := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest())
		want := wantError(t, reply, 403, apiv1.CodeForbidden)
		if want.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(want.Message, name) {
			t.Fatalf("wrong mount refusal: %+v", want)
		}
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.Charges) != 0 {
		t.Fatalf("a missing or forbidden credential used a start charge: %+v", ledger.Charges)
	}
}

func TestConfinedWorkerInheritsRepositoryAndAcceptsSonnet(t *testing.T) {
	f, root, token := confinedFixture(t)
	p := duetPolicy()
	p.Spec.Models = []string{"claude-opus-5-6", "claude-sonnet-5-6"}
	var live v1alpha1.CallerPolicy
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(p), &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Models = p.Spec.Models
	f.mustUpdate(&live)
	req := duetWorkerRequest()
	req.Repo, req.Project, req.Model = "second", "sample", "claude-sonnet-5-6"
	r := f.do(http.MethodPost, apiv1.SessionsPath, token, req)
	want := wantError(t, r, 403, apiv1.CodeForbidden)
	if want.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(want.Message, "coordinator's repository") {
		t.Fatalf("worker repository refusal: %+v", want)
	}
	req.Repo = ""
	var catalog corev1.ConfigMap
	if err := f.c.Get(t.Context(), f.srv.Projects.Key, &catalog); err != nil {
		t.Fatal(err)
	}
	catalog.Data["catalog.json"] = strings.Replace(apiProjectCatalog, "thaynes43/actual-source", "thaynes43/reassigned-source", 1)
	f.mustUpdate(&catalog)
	r = f.do(http.MethodPost, apiv1.SessionsPath, token, req)
	want = wantError(t, r, 403, apiv1.CodeForbidden)
	if want.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(want.Message, "coordinator's repository") {
		t.Fatalf("reassigned catalog alias did not refuse the worker: %+v", want)
	}
	catalog.Data["catalog.json"] = apiProjectCatalog
	f.mustUpdate(&catalog)
	r = f.do(http.MethodPost, apiv1.SessionsPath, token, req)
	wantStatus(t, r, http.StatusCreated)
	child := f.session(decode[apiv1.Session](t, r).Name)
	if child.Spec.Repo != f.session(root.Name).Spec.Repo ||
		child.Spec.Model != "claude-sonnet-5-6" || child.Spec.Effort != "high" {
		t.Fatalf("worker did not inherit repository and preset: %+v", child.Spec)
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.WorkerCharges) != 1 {
		t.Fatalf("a rejected worker used a charge: %+v", ledger.WorkerCharges)
	}
}

func TestDuetKeptHomeLimitIsUnchargedAndUsesLiveClaims(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	var claims []*corev1.PersistentVolumeClaim
	for i := range 4 {
		key := fmt.Sprintf("kept-%d", i)
		uid := types.UID(key + "-uid")
		sess := &v1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: key, Namespace: sessionNS, UID: uid},
			Spec:       v1alpha1.AgentSessionSpec{Confined: true, OperatingMode: v1alpha1.OperatingModeSuspended},
			Status:     v1alpha1.AgentSessionStatus{Rescue: &v1alpha1.RescueStatus{Result: v1alpha1.RescueFailed}},
		}
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: controller.HomeClaimName(key), Namespace: sessionNS,
			Labels:          map[string]string{v1alpha1.LabelProfile: duetProfile},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sess, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		}}
		if err := f.c.Create(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Create(t.Context(), claim); err != nil {
			t.Fatal(err)
		}
		claims = append(claims, claim)
	}
	reply := f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest())
	want := wantError(t, reply, 429, apiv1.CodeLimitExceeded)
	if want.Reason != apiv1.ReasonStartNotCharged || !strings.Contains(want.Message, "Clear a kept HOME") {
		t.Fatalf("kept HOME refusal: %+v", want)
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.Charges) != 0 {
		t.Fatalf("the refusal spent a start: %+v", ledger.Charges)
	}
	if err := f.c.Delete(t.Context(), claims[0]); err != nil {
		t.Fatal(err)
	}
	createDuet(t, f, duetRequest())
}

func TestConfinedStopWinsInterleavedStatusAndLimitsHeartbeatWrites(t *testing.T) {
	f, root, token := confinedFixture(t)
	other := secondDuetReplica(f)
	path := apiv1.SessionPath(root.Name) + "/heartbeat"
	body := protocol.Status{Session: root.Name}
	f.now = f.now.Add(750 * time.Millisecond)
	body.Boot = protocol.BootBooting
	wantStatus(t, f.do(http.MethodPost, path, token, body), 200)
	f.now = f.now.Add(protocol.ConfinedHeartbeatInterval)
	wantStatus(t, f.do(http.MethodPost, path, token, body), 200)
	body.Boot = protocol.BootReady
	wantStatus(t, f.do(http.MethodPost, path, token, body), 200)
	body.Agent.State = protocol.AgentExited
	wantStatus(t, f.do(http.MethodPost, path, token, body), 200)
	// The shutdown snapshot can follow the exit immediately.
	body.Agent.Error = "fixture final status"
	wantStatus(t, f.do(http.MethodPost, path, token, body), 200)
	if got := f.session(root.Name).Status.Agent.Message; got != "fixture final status" {
		t.Fatalf("the final heartbeat was lost: %q", got)
	}
	for range 4 {
		wantStatus(t, other.do(http.MethodPost, path, token, body), 204)
	}
	before := f.session(root.Name).ResourceVersion
	wantStatus(t, f.do(http.MethodPost, path, token, body), 429)
	wantStatus(t, other.do(http.MethodPost, path, token, body), 429)
	if f.session(root.Name).ResourceVersion != before {
		t.Fatal("rate-limited heartbeat made a status write")
	}
	interleaved := false
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == root.Name {
				interleaved = true
				fresh := f.session(root.Name)
				fresh.Status.Agent.Status = protocol.AgentBusy
				if err := c.Status().Update(ctx, fresh); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 202)
	after := f.session(root.Name)
	if !interleaved || after.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || after.Status.Agent.Status != protocol.AgentBusy {
		t.Fatalf("the stop lost or overwrote the interleaved heartbeat: %+v", after)
	}
}

func TestConfinedSuspendRetriesWithinTheOrdinaryConflictBound(t *testing.T) {
	for _, conflicts := range []int{1, 5} {
		t.Run(fmt.Sprintf("%d conflicts", conflicts), func(t *testing.T) {
			f, root, _ := confinedFixture(t)
			patches := 0
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					if patches <= conflicts {
						return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("agentsessions").GroupResource(), obj.GetName(), fmt.Errorf("fixture conflict"))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			res := f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil)
			if conflicts == 1 {
				wantStatus(t, res, http.StatusAccepted)
				if patches != 2 || f.session(root.Name).Spec.OperatingMode != v1alpha1.OperatingModeSuspended {
					t.Fatalf("suspend did not recover after one conflict: %d patches", patches)
				}
			} else {
				wantStatus(t, res, http.StatusConflict)
				if patches != 5 || f.session(root.Name).Spec.OperatingMode == v1alpha1.OperatingModeSuspended {
					t.Fatalf("suspend did not stop after five conflicts: %d patches", patches)
				}
			}
		})
	}
}

func TestConfinedRefusedCreatesOutcomesAndNotesAreBounded(t *testing.T) {
	f, root, token := confinedFixture(t)
	for _, path := range []string{apiv1.SessionsPath, apiv1.SessionOutcomePath(root.Name), apiv1.ParentNotesPath} {
		var limited bool
		for range 20 {
			reply := f.do(http.MethodPost, path, token, map[string]any{"unknown": true})
			if reply.Code == 429 {
				limited = true
				break
			}
			if reply.Code < 400 {
				t.Fatalf("fixture accepted invalid data on %s", path)
			}
		}
		if !limited {
			t.Fatalf("unbounded requests on %s", path)
		}
	}
}

func TestConfinedPagingSkipsHiddenRowsAndSealsCursorAcrossReplicas(t *testing.T) {
	key := filepath.Join(t.TempDir(), "tls.key")
	if err := os.WriteFile(key, []byte("fictional TLS key material for tests"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)
	a := &Server{Now: func() time.Time { return now }, ConfinedPageTLSKeyFile: key}
	b := &Server{Now: a.Now, ConfinedPageTLSKeyFile: key}
	message := func(name string) coord.InboxMessage {
		return coord.InboxMessage{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	const hidden, visible1, visible2 = "hidden-object-name", "first-visible", "second-visible"
	read := func(_ context.Context, limit int64, cursor string) ([]coord.InboxMessage, string, error) {
		if limit != 1 {
			t.Fatalf("read passed the visible limit: %d", limit)
		}
		switch cursor {
		case "":
			return []coord.InboxMessage{message(hidden)}, "raw-one-" + hidden, nil
		case "raw-one-" + hidden:
			return []coord.InboxMessage{message(visible1)}, "raw-two-" + hidden, nil
		case "raw-two-" + hidden:
			return []coord.InboxMessage{message(hidden)}, "raw-three-" + hidden, nil
		case "raw-three-" + hidden:
			return []coord.InboxMessage{message(visible2)}, "", nil
		default:
			t.Fatalf("unknown store cursor %q", cursor)
			return nil, "", nil
		}
	}
	show := func(m *coord.InboxMessage) bool { return m.Name != hidden }
	one, cursor, err := a.confinedInboxPage(t.Context(), "inbox-for-one", "", 1, read, show)
	if err != nil || len(one) != 1 || one[0].Name != visible1 || cursor == "" || strings.Contains(cursor, hidden) {
		t.Fatalf("hidden row blocked or leaked through the first page: %+v %q %v", one, cursor, err)
	}
	two, next, err := b.confinedInboxPage(t.Context(), "inbox-for-one", cursor, 1, read, show)
	if err != nil || len(two) != 1 || two[0].Name != visible2 || next != "" {
		t.Fatalf("the other replica could not read the next visible row: %+v %q %v", two, next, err)
	}
	for _, scope := range []string{"inbox-for-another", "parent-notes-for-one"} {
		if _, _, err := b.confinedInboxPage(t.Context(), scope, cursor, 1, read, show); err == nil {
			t.Fatalf("cursor left its scope: %s", scope)
		}
	}
	if err := os.WriteFile(key, []byte("replacement fictional TLS key material"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.confinedInboxPage(t.Context(), "inbox-for-one", cursor, 1, read, show); err == nil || !strings.Contains(err.Error(), "Start the list again") {
		t.Fatalf("cursor key rotation did not explain how to continue: %v", err)
	}
}

func TestConfinedListsReadEachPeerOnceAndLimitRequests(t *testing.T) {
	f, _, rootToken := confinedFixture(t)
	child := createConfinedWorker(t, f, rootToken)
	worker := bindDuetSessionPod(t, f, child.Name)
	const foreignName = "outside-fixture-tree"
	outside := claimSession(t, f, foreignName, humanSA)
	for _, key := range []string{"hidden-1", "hidden-2", "hidden-3"} {
		wantStatus(t, f.do(http.MethodPost, apiv1.InboxPath, outside, inboxRequest(f, child.Name, key)), 201)
	}
	peerReads := 0
	f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.AgentSession); ok && key.Name == foreignName {
				peerReads++
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	path := apiv1.InboxPath + "?project=sample"
	for i := 1; i <= 4; i++ {
		resp := f.do(http.MethodGet, path, worker, nil)
		wantStatus(t, resp, 200)
		if page := decode[apiv1.InboxList](t, resp); len(page.Items) != 0 || peerReads != i {
			t.Fatalf("list %d disclosed a foreign message or made extra peer reads: %d reads", i, peerReads)
		}
	}
	wantStatus(t, f.do(http.MethodGet, path, worker, nil), 429)
	wantStatus(t, f.do(http.MethodGet, apiv1.ParentNotesPath, worker, nil), 429)
	if peerReads != 4 {
		t.Fatal("a rate-limited list reached the peer lookup")
	}
}

func TestDuetDoesNotCountAHOMEAfterItsFailedRescueWasSuperseded(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	sessions := duetSessions{sessions: make(map[string]*v1alpha1.AgentSession)}
	for i := range 4 {
		key := fmt.Sprintf("kept-fixture-%d", i)
		sess := &v1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: key, Namespace: sessionNS, UID: types.UID(key)},
			Spec:       v1alpha1.AgentSessionSpec{Confined: true, OperatingMode: v1alpha1.OperatingModeSuspended},
			Status:     v1alpha1.AgentSessionStatus{Rescue: &v1alpha1.RescueStatus{Result: v1alpha1.RescueFailed}},
		}
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: controller.HomeClaimName(key), Namespace: sessionNS,
			Labels:          map[string]string{v1alpha1.LabelProfile: duetProfile},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sess, v1alpha1.GroupVersion.WithKind("AgentSession"))},
		}}
		if err := f.c.Create(t.Context(), claim); err != nil {
			t.Fatal(err)
		}
		sessions.sessions[key] = sess
	}
	if err := f.srv.checkDuetKeptHomes(t.Context(), sessions); err == nil {
		t.Fatal("four unresolved kept HOMEs did not pause new starts")
	}
	sessions.sessions["kept-fixture-0"].Spec.OperatingMode = v1alpha1.OperatingModeRunning
	sessions.sessions["kept-fixture-0"].Status.Rescue.Superseded = true
	if err := f.srv.checkDuetKeptHomes(t.Context(), sessions); err != nil {
		t.Fatalf("an active HOME counts as kept after a failed rescue: %v", err)
	}
}
