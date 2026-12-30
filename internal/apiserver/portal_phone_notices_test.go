package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/keeper"
)

func phoneAddedRequest(at time.Time, n int) apiv1.PhoneAddedRequest {
	return apiv1.PhoneAddedRequest{ID: fmt.Sprintf("%064x", n), AddedAt: at.UTC().Format(time.RFC3339Nano)}
}

func seedPhoneNoticeConfigMap(t *testing.T, f *portalApprovalsFixture) *corev1.ConfigMap {
	t.Helper()
	f.srv.PhoneNoticeNamespace = "operator-own-namespace"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.srv.PhoneNoticeNamespace, Name: keeper.PhoneNoticeConfigMap},
		Data:       map[string]string{"notices.json": "{}"},
	}
	if err := f.c.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

func TestPhoneAddedCallerAndDefaultOff(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	seedPhoneNoticeConfigMap(t, f)
	c := interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				t.Fatal("disabled or unauthorized route read a ConfigMap")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			t.Fatal("disabled or unauthorized route attempted an update")
			return nil
		},
	})
	f.srv.Live, f.srv.Client = c, c
	body := phoneAddedRequest(f.now, 1)
	for _, token := range []string{homePortalToken, tokHuman, tokStranger, "", "invalid"} {
		wantError(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, token, body), http.StatusForbidden, apiv1.CodeForbidden)
	}
	for _, target := range []string{apiv1.PortalPhoneAddedPath + "/", "/v1/portal/approvals/%70hone-added", "/v1/portal/approvals//phone-added"} {
		wantError(t, f.do(http.MethodPost, target, approvalsToken, body), http.StatusForbidden, apiv1.CodeForbidden)
	}
	id := f.auth[approvalsToken]
	id.PodUID = "old-uid"
	f.auth[approvalsToken] = id
	wantError(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, body), http.StatusForbidden, apiv1.CodeForbidden)

	f.srv.Policy.PortalApprovalsIssuer = ""
	f.h = f.srv.Handler()
	wantStatus(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, body), http.StatusNotFound)
	registered := make(routeInventory)
	f.srv.registerRoutes(registered)
	if _, ok := registered[apiv1.PortalPhoneAddedPath]; ok {
		t.Fatal("phone notice route registered with approval flags off")
	}

	f.srv.Policy.PortalApprovalsIssuer = approvalsIssuer
	f.srv.Asks = nil
	f.h = f.srv.Handler()
	wantStatus(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, homePortalToken, body), http.StatusNotFound)
}

func TestPhoneAddedStrictBodyAndTime(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	cm := seedPhoneNoticeConfigMap(t, f)
	id := phoneAddedRequest(f.now, 1).ID
	at := f.now.UTC().Format(time.RFC3339Nano)
	wire := func(id, at string) string {
		return fmt.Sprintf(`{"id":%q,"addedAt":%q}`, id, at)
	}
	for name, body := range map[string]string{
		"unknown field":   fmt.Sprintf(`{"id":%q,"addedAt":%q,"text":"extra"}`, id, at),
		"duplicate field": fmt.Sprintf(`{"id":%q,"id":%q,"addedAt":%q}`, id, id, at),
		"wrong case":      fmt.Sprintf(`{"ID":%q,"addedAt":%q}`, id, at),
		"trailing JSON":   wire(id, at) + "{}",
		"missing field":   fmt.Sprintf(`{"id":%q}`, id),
		"null":            "null",
		"null timestamp":  fmt.Sprintf(`{"id":%q,"addedAt":null}`, id),
		"short id":        wire(id[1:], at),
		"uppercase id":    wire("A"+id[1:], at),
		"non-hex id":      wire("g"+id[1:], at),
		"no zone":         wire(id, "2026-12-30T00:00:00"),
		"wrong zone":      wire(id, "2026-12-30T00:00:00-05:00"),
		"invalid date":    wire(id, "2026-02-30T00:00:00Z"),
		"bad syntax":      wire(id, "2026-12-30T0:00:00Z"),
		"too old":         wire(id, f.now.Add(-apiv1.PhoneNoticeMaxAge-time.Nanosecond).UTC().Format(time.RFC3339Nano)),
		"too new":         wire(id, f.now.Add(apiv1.PhoneNoticeClockSkew+time.Nanosecond).UTC().Format(time.RFC3339Nano)),
	} {
		t.Run(name, func(t *testing.T) {
			wantError(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, body), http.StatusBadRequest, apiv1.CodeBadRequest)
		})
	}
	wantError(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath+"?text=extra", approvalsToken, wire(id, at)), http.StatusBadRequest, apiv1.CodeBadRequest)
	wantError(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, wire(id, at)+strings.Repeat(" ", 512)), http.StatusRequestEntityTooLarge, apiv1.CodeTooLarge)
	var after corev1.ConfigMap
	if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(cm), &after); err != nil || after.ResourceVersion != cm.ResourceVersion {
		t.Fatalf("invalid requests changed the ConfigMap: %v", err)
	}
	for i, at := range []time.Time{f.now.Add(-apiv1.PhoneNoticeMaxAge), f.now.Add(apiv1.PhoneNoticeClockSkew)} {
		req := phoneAddedRequest(at, i+1)
		req.AddedAt = strings.Replace(req.AddedAt, "Z", "+00:00", 1)
		wantStatus(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, req), http.StatusOK)
	}
}

func TestPhoneAddedStoresBeforeAckAndUsesRollingLimit(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	cm := seedPhoneNoticeConfigMap(t, f)
	key := client.ObjectKeyFromObject(cm)
	f.h = f.srv.Handler()
	post := func(at time.Time, id int) *httptest.ResponseRecorder {
		return f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, phoneAddedRequest(at, id))
	}
	for n := 1; n <= 5; n++ {
		wantStatus(t, post(f.now.Add(-9*time.Minute), n), http.StatusOK)
	}
	var full corev1.ConfigMap
	if err := f.c.Get(t.Context(), key, &full); err != nil {
		t.Fatal(err)
	}
	var entries map[string]struct{ AddedAt, StoredAt time.Time }
	if err := json.Unmarshal([]byte(full.Data["notices.json"]), &entries); err != nil || len(entries) != 5 {
		t.Fatalf("five acknowledgements must correspond to five durable notices: %d entries, %v", len(entries), err)
	}
	original := entries[phoneAddedRequest(f.now, 1).ID]
	if !original.AddedAt.Equal(f.now.Add(-9*time.Minute)) || !original.StoredAt.Equal(f.now) {
		t.Fatalf("unexpected timestamps: %+v", original)
	}
	wantStatus(t, post(f.now, 1), http.StatusOK)
	wantError(t, post(f.now, 6), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
	var unchanged corev1.ConfigMap
	if err := f.c.Get(t.Context(), key, &unchanged); err != nil || unchanged.ResourceVersion != full.ResourceVersion {
		t.Fatalf("duplicates and rate refusals must perform no update: %v", err)
	}
	justBefore := f.now.Add(24*time.Hour - time.Nanosecond)
	f.srv.Now = func() time.Time { return justBefore }
	wantError(t, post(justBefore, 6), http.StatusTooManyRequests, apiv1.CodeLimitExceeded)
	boundary := justBefore.Add(time.Nanosecond)
	f.srv.Now = func() time.Time { return boundary }
	wantStatus(t, post(boundary, 6), http.StatusOK)
}

func TestPhoneAddedMissingMalformedAndFailedUpdate(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	f.srv.PhoneNoticeNamespace = "operator-own-namespace"
	req := phoneAddedRequest(f.now, 1)
	post := func() {
		t.Helper()
		wantError(t, f.do(http.MethodPost, apiv1.PortalPhoneAddedPath, approvalsToken, req), http.StatusServiceUnavailable, apiv1.CodeUnavailable)
	}
	post()
	cm := seedPhoneNoticeConfigMap(t, f)
	key := client.ObjectKeyFromObject(cm)
	for _, raw := range []string{`null`, `{"invalid":{}}`, `{}{}`, `{`, `{"invalid":{},"invalid":{}}`} {
		cm.Data["notices.json"] = raw
		if err := f.c.Update(t.Context(), cm); err != nil {
			t.Fatal(err)
		}
		post()
		var got corev1.ConfigMap
		if err := f.c.Get(t.Context(), key, &got); err != nil || got.ResourceVersion != cm.ResourceVersion {
			t.Fatalf("malformed ledger was changed: %v", err)
		}
	}
	cm.Data["notices.json"] = "{}"
	if err := f.c.Update(t.Context(), cm); err != nil {
		t.Fatal(err)
	}
	f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			if client.ObjectKeyFromObject(obj) != key || obj.GetResourceVersion() != cm.ResourceVersion {
				t.Fatalf("unexpected update of %s with resourceVersion %q", client.ObjectKeyFromObject(obj), obj.GetResourceVersion())
			}
			return errors.New("synthetic update failure")
		},
	})
	post()
	var after corev1.ConfigMap
	if err := f.c.Get(t.Context(), key, &after); err != nil || after.ResourceVersion != cm.ResourceVersion {
		t.Fatalf("failed update changed the ledger: %v", err)
	}
}
