package apiserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestDuetResumeRefusalReleasesHoldWithWallClock(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	name := createDuet(t, f, duetRequest()).Name
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokDuet, nil), http.StatusAccepted)
	// Preserve the fixture's start window and keep the resume inside the
	// charge window while giving it a live clock.
	offset := f.now.Sub(time.Now())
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
