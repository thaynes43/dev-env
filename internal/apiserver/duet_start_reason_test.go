package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/projectcanary"
)

func wantDuetStartReason(t *testing.T, reply *httptest.ResponseRecorder, status int, reason string) apiv1.Error {
	t.Helper()
	wantStatus(t, reply, status)
	e := decode[apiv1.ErrorResponse](t, reply).Error
	if e.Reason != reason {
		t.Fatalf("start reason %q, want %q in %s", e.Reason, reason, reply.Body.String())
	}
	return e
}

func TestDuetStartReasonsForEarlyAndAdmissionRefusals(t *testing.T) {
	notCharged := apiv1.ReasonStartNotCharged
	for _, tc := range []struct {
		name   string
		status int
		raw    string
	}{
		{"empty body", 400, ""},
		{"invalid JSON", 400, "{"},
		{"trailing JSON", 400, "{} {}"},
		{"wrong JSON type", 400, "[]"},
		{"unknown field", 400, `{"confined":true}`},
		{"duplicate resource object", 422, `{"resources":{},"resources":{}}`},
		{"effort present even if null", 422, `{"effort":null}`},
		{"canary", 403, `{"canaryID":"fixture"}`},
		{"body too large", 413, `{"prompt":"` + strings.Repeat("a", maxCreateBody) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, tc.raw), tc.status, notCharged)
			_, ledger := currentDuetLedger(t, f)
			if len(ledger.Charges) != 0 {
				t.Fatal("the request body was rejected after a charge")
			}
		})
	}

	for _, tc := range []struct {
		name   string
		status int
		setup  func(*testing.T, *fixture, *apiv1.CreateSessionRequest)
	}{
		{"policy missing", 403, func(t *testing.T, f *fixture, _ *apiv1.CreateSessionRequest) {
			if err := f.c.Delete(t.Context(), duetPolicy()); err != nil {
				t.Fatal(err)
			}
		}},
		{"policy read failed", 503, func(_ *testing.T, f *fixture, _ *apiv1.CreateSessionRequest) {
			f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return context.DeadlineExceeded
				},
			})
		}},
		{"mode", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Mode = "local" }},
		{"profile", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Profile = "dev" }},
		{"model", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Model = "claude-fable-5-2" }},
		{"agent", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Agent = "codex" }},
		{"timeout", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Limits.Timeout = "4h" }},
		{"worker cap", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Limits.MaxWorkers = ptr.To(int32(3)) }},
		{"restore", 403, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Restore = "fixture" }},
		{"sealed pilot", 403, func(_ *testing.T, f *fixture, r *apiv1.CreateSessionRequest) {
			f.srv.PrivatePilot, r.Project = &projectcanary.PilotPolicy{}, "fixture"
		}},
		{"templates missing", 503, func(_ *testing.T, f *fixture, _ *apiv1.CreateSessionRequest) { f.tmplOK = false }},
		{"wrong repository", 422, func(_ *testing.T, _ *fixture, r *apiv1.CreateSessionRequest) { r.Repo = "../fixture" }},
		{"live sessions list failed", 503, func(_ *testing.T, f *fixture, _ *apiv1.CreateSessionRequest) {
			f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return context.DeadlineExceeded
				},
			})
		}},
		{"ledger conflict retry exhaustion", 503, func(_ *testing.T, f *fixture, _ *apiv1.CreateSessionRequest) {
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, duetLedgerName, errors.New("fixture conflict"))
				},
			})
		}},
		{"coordinator already at capacity", 429, func(t *testing.T, f *fixture, _ *apiv1.CreateSessionRequest) {
			createDuet(t, f, duetRequest())
			createDuet(t, f, duetRequest())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			req := duetRequest()
			tc.setup(t, f, &req)
			wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, req), tc.status, notCharged)
		})
	}

	t.Run("media type and ordinary wire compatibility", func(t *testing.T) {
		f := readyDuetFixture(t, duetPolicy())
		f.auth[tokMeatball] = saIdentity(meatballAccount)
		if err := f.c.Create(t.Context(), meatballPolicy()); err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{tokDuet, tokMeatball, tokHuman} {
			r := httptest.NewRequest(http.MethodPost, apiv1.SessionsPath, strings.NewReader("{}"))
			r.Header.Set("Content-Type", "text/plain")
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			f.h.ServeHTTP(w, r)
			if token == tokDuet {
				wantDuetStartReason(t, w, 415, notCharged)
			} else {
				wantStatus(t, w, 415)
				if got, want := w.Body.String(), `{"error":{"code":"unsupported_media_type","message":"the body must be application/json, not \"text/plain\""}}`+"\n"; got != want {
					t.Fatalf("ordinary create body changed: %q", got)
				}
			}
		}
	})
}

func TestDuetStartReasonsFromSessionCreate(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		status       int
		injected     error
	}{
		{"schema rejected", apiv1.ReasonStartCharged, 422, apierrors.NewInvalid(schema.GroupKind{Kind: "AgentSession"}, "fixture", field.ErrorList{field.Invalid(field.NewPath("spec", "model"), "fixture", "invalid")})},
		{"name taken", apiv1.ReasonStartCharged, 409, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "agentsessions"}, "fixture")},
		{"API throttled", apiv1.ReasonStartCharged, 503, apierrors.NewTooManyRequests("fixture", 0)},
		{"create acknowledgement lost", apiv1.ReasonStartUnknown, 503, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := readyDuetFixture(t, duetPolicy())
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return tc.injected
				},
			})
			wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), tc.status, tc.reason)
			_, ledger := currentDuetLedger(t, f)
			if len(ledger.Charges) != 1 {
				t.Fatal("missing charge after the Session write boundary")
			}
		})
	}
}

func TestDuetStartReasonWhenLedgerAcknowledgementIsLost(t *testing.T) {
	for _, worker := range []bool{false, true} {
		for _, tc := range []struct {
			name, want                string
			commit, failRead, advance bool
		}{
			{"read proves it landed", apiv1.ReasonStartCharged, true, false, false},
			{"fresh read fails", apiv1.ReasonStartUnknown, true, true, false},
			{"same version cannot fence late arrival", apiv1.ReasonStartUnknown, false, false, false},
			{"advanced version proves it did not land", apiv1.ReasonStartNotCharged, false, false, true},
		} {
			kind := "coordinator"
			if worker {
				kind = "worker"
			}
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := readyDuetFixture(t, duetPolicy())
				token, request := tokDuet, duetRequest()
				before := 0
				if worker {
					bindCatalogFixture(t, f)
					root := createDuet(t, f, duetRequest())
					token, request = bindDuetSessionPod(t, f, root.Name), duetWorkerRequest()
					before = 1
				}
				injected := false
				f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if obj.GetName() != duetLedgerName || injected {
							return c.Update(ctx, obj, opts...)
						}
						injected = true
						if tc.commit {
							if err := c.Update(ctx, obj, opts...); err != nil {
								return err
							}
						} else if tc.advance {
							var live corev1.ConfigMap
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &live); err != nil {
								return err
							}
							live.Data["fixture"] = "changed"
							if err := c.Update(ctx, &live, opts...); err != nil {
								return err
							}
						}
						return context.DeadlineExceeded
					},
				})
				f.srv.Live = interceptor.NewClient(f.c, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if injected && key.Name == duetLedgerName && tc.failRead {
							return context.DeadlineExceeded
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
				e := wantDuetStartReason(t, f.do(http.MethodPost, apiv1.SessionsPath, token, request), 503, tc.want)
				if !strings.Contains(e.Message, "no session was started") || len(sessionsIn(t, f)) != before {
					t.Fatalf("a lost ledger acknowledgement could start a session: %+v", e)
				}
				f.srv.Live = f.c
				_, ledger := currentDuetLedger(t, f)
				coordinatorCount, workerCount := before, 0
				if tc.commit && worker {
					workerCount++
				} else if tc.commit {
					coordinatorCount++
				}
				if len(ledger.Charges) != coordinatorCount || len(ledger.WorkerCharges) != workerCount {
					t.Fatalf("lost acknowledgement changed the count: %+v", ledger)
				}
			})
		}
	}
}

func TestDuetStartReasonWhileMatchingKeyIsPending(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	other := secondDuetReplica(f)
	request := duetRequest()
	request.IdempotencyKey = "fixture-same-key"
	shelf := &duetFixtureShelf{reserve: func(_ context.Context, _ string) (bool, error) {
		// The ledger CAS has landed. The Session Create has yet to run.
		wantDuetStartReason(t, other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, request), 503, apiv1.ReasonStartUnknown)
		changed := request
		changed.Prompt += " changed"
		wantDuetStartReason(t, other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, changed), 409, apiv1.ReasonStartUnknown)
		return true, nil
	}}
	f.srv.Shelf = shelf
	createDuet(t, f, request)
	request.Prompt = "different start"
	wantDuetStartReason(t, other.do(http.MethodPost, apiv1.SessionsPath, tokDuet, request), 409, apiv1.ReasonStartUnknown)
}

// Pin the stored format against its byte cap with both budgets filled, two
// coordinator resume holds, and all four worker slots held for operations.
func TestDuetLedgerFitsBothDailyBudgetsAndHolds(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	cm, ledger := currentDuetLedger(t, f)
	ledger.Clock = f.now
	for i := range 6 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		ledger.Charges = append(ledger.Charges, duetCharge{ID: id, Attempt: id, At: f.now, Key: strings.Repeat("a", 64),
			Hash: strings.Repeat("b", 64), Name: protocol.ConfinedSessionName(id), State: duetCreated})
	}
	for i := range 12 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+7)
		ledger.WorkerCharges = append(ledger.WorkerCharges, duetWorkerCharge{Attempt: id, At: f.now})
		if i < 4 {
			ledger.Workers = append(ledger.Workers, duetWorkerHold{Attempt: id, Name: protocol.ConfinedSessionName(id),
				ParentUID: "fixture-parent-uid", At: f.now, Key: strings.Repeat("k", 63)})
		}
	}
	for i := range 2 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+19)
		ledger.Resumes = append(ledger.Resumes, duetResume{Name: protocol.ConfinedSessionName(id), UID: "fixture-session-uid", RV: "123456", At: f.now})
	}
	if err := f.srv.writeDuetLedger(t.Context(), cm, ledger); err != nil {
		t.Fatal(err)
	}
	_, stored := currentDuetLedger(t, f)
	if len(stored.Charges) != 6 || len(stored.WorkerCharges) != 12 || len(stored.Workers) != 4 || len(stored.Resumes) != 2 {
		t.Fatalf("stored ledger lost a daily charge or hold: %+v", stored)
	}
}
