package apiserver

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/modelgate"
)

func TestDuetResumeRefusalReleasesHoldWithWallClock(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	name := createDuet(t, f, duetRequest()).Name
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil), http.StatusAccepted)
	// Preserve the fixture's start window and keep the resume inside the
	// charge window while giving it a live clock.
	offset := time.Until(f.now)
	f.srv.Now = func() time.Time { return time.Now().Add(offset) }
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewBadRequest("fixture refused the resume")
		},
	})
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil), http.StatusInternalServerError)
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.Resumes) != 0 || len(ledger.Charges) != 1 {
		t.Fatalf("refused resume should release its hold and retain the start charge: %+v", ledger)
	}
	f.srv.Client = f.c
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil), http.StatusAccepted)
}

func TestDuetStartAndResumeUseTheSelectedModelsTypicalCost(t *testing.T) {
	policy := duetPolicy()
	const sonnet = "claude-sonnet-5-6"
	policy.Spec.Models = append(slices.Clone(policy.Spec.Models), sonnet)
	f := readyDuetFixture(t, policy)
	opus := createDuet(t, f, duetRequest()).Name
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(opus), tokDuet, nil), 202)
	sonnetPrice, _ := modelgate.TypicalCost(sonnet)
	spend := f.srv.ModelGate.Daily - sonnetPrice
	spendDuetBudget(t, f, spend, spend)
	before, _ := currentDuetLedger(t, f)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(opus), tokHuman, nil), 429)
	after, _ := currentDuetLedger(t, f)
	if before.ResourceVersion != after.ResourceVersion {
		t.Fatal("refusing an unfunded resume took a start ledger hold")
	}
	req := duetRequest()
	req.Model = sonnet
	child := createDuet(t, f, req).Name
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(child), tokDuet, nil), 202)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(child), tokHuman, nil), 202)
}
