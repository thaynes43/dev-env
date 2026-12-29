package apiserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const loginStateQuery = "?claude-login-state=v1"

type sessionReadResponse struct {
	Status  int         `json:"status"`
	Headers http.Header `json:"headers"`
	Body    string      `json:"body"`
}

func sessionReadPaths(name string) map[string]string {
	show := apiv1.SessionPath(name)
	return map[string]string{
		"show":         show,
		"resize":       show + "?resize=v1",
		"login-state":  show + loginStateQuery,
		"auth-history": show + "?claude-auth-history=v1",
		"dispatch":     show + "?dispatch=v1",
		"all-opt-ins":  show + "?resize=v1&claude-login-state=v1&claude-auth-history=v1&dispatch=v1",
		"list":         apiv1.SessionsPath,
	}
}

func recordSessionRead(w *httptest.ResponseRecorder) sessionReadResponse {
	return sessionReadResponse{Status: w.Code, Headers: w.Result().Header, Body: w.Body.String()}
}

// The fixture records e0dfaa21's mux responses to the same requests and objects,
// with the three status fields added after that revision left out.
func TestRestrictedSessionReadsMatchDeployedOperator(t *testing.T) {
	raw, err := os.ReadFile("testdata/session-reads-restricted-e0dfaa21.json")
	if err != nil {
		t.Fatal(err)
	}
	var deployed map[callerKind]map[string]sessionReadResponse
	if err := json.Unmarshal(raw, &deployed); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []callerKind{kindPolicy, kindSummon, kindCoordinator} {
		t.Run(string(kind), func(t *testing.T) {
			f, sess, token := sessionReadFixture(t, kind)
			seedLoginObservation(t, f, sess)
			for name, path := range sessionReadPaths(sess.Name) {
				t.Run(name, func(t *testing.T) {
					want := deployed[kind][name]
					if want.Status != http.StatusOK {
						t.Fatalf("missing successful deployed example for %s", path)
					}
					got := recordSessionRead(f.do(http.MethodGet, path, token, nil))
					if !reflect.DeepEqual(got, want) {
						t.Errorf("GET %s\n got: %d %v %s\nwant: %d %v %s",
							path, got.Status, got.Headers, got.Body, want.Status, want.Headers, want.Body)
					}
				})
			}
		})
	}
}

func TestTrustedSessionReadsIncludeClaudeLoginState(t *testing.T) {
	for _, kind := range []callerKind{kindHuman, kindClient, kindSession} {
		t.Run(string(kind), func(t *testing.T) {
			f, sess, token := sessionReadFixture(t, kind)
			seedLoginObservation(t, f, sess)
			w := f.do(http.MethodGet, apiv1.SessionPath(sess.Name)+loginStateQuery, token, nil)
			got := decode[apiv1.Session](t, w).ClaudeLoginState
			if w.Code != http.StatusOK || !reflect.DeepEqual(got, sess.Status.ClaudeLoginState) {
				t.Fatalf("expected Claude login observation, got %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestUnclassifiedSessionReadsOmitClaudeLoginState(t *testing.T) {
	for _, kind := range []callerKind{kindPortalLaunch, "future-caller"} {
		t.Run(string(kind), func(t *testing.T) {
			f, sess, _ := sessionReadFixture(t, kindHuman)
			seedLoginObservation(t, f, sess)
			// Today's mux never resolves these identities into these kinds.
			// Exercise the handler in case a route admits either kind later.
			read := func(query string) sessionReadResponse {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, apiv1.SessionPath(sess.Name)+query, nil)
				r.SetPathValue("name", sess.Name)
				status, body, err := f.srv.getSession(r.Context(), w, r, &caller{kind: kind})
				if err != nil || status != http.StatusOK {
					t.Fatalf("show handler status %d, error %v", status, err)
				}
				writeJSON(w, status, body)
				return recordSessionRead(w)
			}
			if want, got := read(""), read(loginStateQuery); !reflect.DeepEqual(got, want) {
				t.Errorf("login opt-in changed the response: got %+v, want %+v", got, want)
			}
		})
	}
}

func sessionReadFixture(t *testing.T, kind callerKind) (*fixture, *v1alpha1.AgentSession, string) {
	t.Helper()
	policy, summon := meatballPolicy(), summonTestPolicy()
	var f *fixture
	if kind == kindCoordinator {
		f = coordinatorFixture(t)
	} else {
		f = newFixture(t, policy, summon)
	}
	example := "recorded"
	if kind == kindSummon {
		example = "bare"
	}
	sess, pod, claim := legacyResizeObjects(f, example)
	sess.Status.ClaudeAuthHistory = &protocol.ClaudeAuthHistory{
		Version: 1, ObservationTiming: protocol.ClaudeAuthObservationTiming, ClockSkewUnknown: true,
	}
	at := metav1.NewTime(f.now)
	sess.Status.ClaudeAuthHistoryReportedAt = &at
	token := tokHuman
	switch kind {
	case kindClient:
		token, sess.Spec.Parent = tokClient, clientSA
	case kindSession:
		token = "tok-session-diagnostics-fixture"
		id := saIdentity(sessionNS + "/" + pod.Spec.ServiceAccountName)
		id.PodName, id.PodUID = pod.Name, string(pod.UID)
		f.auth[token] = id
	case kindPolicy:
		token, sess.Spec.Parent = tokMeatball, policy.Spec.ServiceAccount
		f.auth[token] = saIdentity(sess.Spec.Parent)
	case kindSummon:
		token, sess.Spec.Parent, sess.Spec.Caller = tokStranger, summon.Spec.Summon.ServiceAccount, summon.Name
	case kindCoordinator:
		token, sess.Spec.Parent = tokCoordinator, coordinatorSA
	}
	for _, obj := range []client.Object{sess, pod, claim} {
		if err := f.c.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	c, err := f.srv.resolveCaller(t.Context(), f.auth[token])
	if err != nil || c.kind != kind {
		t.Fatalf("fixture does not resolve as %s: %v", kind, err)
	}
	return f, sess, token
}

func seedLoginObservation(t *testing.T, f *fixture, sess *v1alpha1.AgentSession) {
	t.Helper()
	sess.Status.ClaudeLoginState = &protocol.ClaudeLoginState{Wake: &protocol.ClaudeLoginWake{
		ObservedAt: protocol.ClaudeAuthTimestamp(f.now.Format(time.RFC3339Nano)),
		State:      protocol.ClaudeWakeWaitingForLogin,
	}}
	if !sess.Status.ClaudeLoginState.Valid() {
		t.Fatal("fixture has an invalid login observation")
	}
	if err := f.c.Status().Update(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
}
