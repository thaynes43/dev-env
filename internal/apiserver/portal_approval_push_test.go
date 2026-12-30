package apiserver

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
)

func TestPortalApprovalPushRegistration(t *testing.T) {
	f := newPortalApprovalsFixture(t)
	const endpoint = "https://web.push.apple.com/fixture-one"
	const issuer, subject = "https://home-issuer.example/application/", "fixture-person"
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := hpke.NewDHKEMPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	opener, err := hpke.NewDHKEMPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := func(n byte) string {
		raw := make([]byte, 16)
		raw[0] = n
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	encoded := base64.RawURLEncoding
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	input := apiv1.ApprovalPushRequest{
		PhoneID: id(1), Issuer: issuer, Subject: subject,
		Subscription: &apiv1.ApprovalPushSubscription{Endpoint: endpoint, P256DH: encoded.EncodeToString(phone.PublicKey().Bytes()), Auth: encoded.EncodeToString(auth)},
	}
	path := apiv1.PortalApprovalPushPath
	off := f.do(http.MethodPost, path, homePortalToken, input)
	if off.Code != http.StatusNotFound || !strings.Contains(off.Body.String(), "no route POST "+path) {
		t.Fatal("the operator route was not absent by default")
	}

	// The existing Ask read has the same bytes before and after registration.
	sample := apiv1.PortalAsksPath + "?state=open"
	before := f.do(http.MethodGet, sample, homePortalToken, nil)
	f.srv.ApprovalPush = &PortalApprovalPush{Key: pub, Principal: approvalpush.Principal{Issuer: issuer, SubjectSHA256: approvalpush.SubjectSHA256(subject)}, Namespace: sessionNS}
	if err := f.srv.Client.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: approvalpush.ConfigMapName, Namespace: sessionNS},
	}); err != nil {
		t.Fatal(err)
	}
	f.h = f.srv.Handler()
	after := f.do(http.MethodGet, sample, homePortalToken, nil)
	if before.Code != after.Code || before.Body.String() != after.Body.String() {
		t.Fatal("existing Ask read changed with the new operator route")
	}
	variants := []struct {
		name, route, token string
		input              any
		want               int
	}{
		{"anonymous", path, "", input, 401},
		{"phone app", path, approvalsToken, input, 403},
		{"home pod token without live evidence", path, "without-pod", input, 403},
		{"query", path + "?write=1", homePortalToken, input, 400},
		{"encoded path", "/v1/portal/approval%2dpush", homePortalToken, input, 400},
		{"missing subscription field", path, homePortalToken, `{"phoneId":"` + id(1) + `","issuer":"` + issuer + `","subject":"` + subject + `"}`, 400},
		{"duplicate key", path, homePortalToken, `{"phoneId":"` + id(1) + `","issuer":"` + issuer + `","subject":"` + subject + `","subscription":null,"subscription":null}`, 400},
		{"oversized", path, homePortalToken, `{"oversized":"` + strings.Repeat("x", apiv1.ApprovalPushBodyLimit) + `"}`, 413},
	}
	f.auth["without-pod"] = saIdentity(portalReaderRef)
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.do(http.MethodPost, tc.route, tc.token, tc.input); got.Code != tc.want {
				t.Fatalf("HTTP %d, want %d", got.Code, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		edit func(*apiv1.ApprovalPushRequest)
		want int
	}{
		{"wrong person", func(r *apiv1.ApprovalPushRequest) { r.Subject = "somebody-else" }, 403},
		{"wrong issuer", func(r *apiv1.ApprovalPushRequest) { r.Issuer = "https://other-issuer.example" }, 403},
		{"wrong scheme for issuer", func(r *apiv1.ApprovalPushRequest) { r.Issuer = "http://home-issuer.example" }, 400},
		{"empty actor", func(r *apiv1.ApprovalPushRequest) { r.Subject = "" }, 400},
		{"control in subject", func(r *apiv1.ApprovalPushRequest) { r.Subject = "one\ntwo" }, 400},
		{"missing phone ID", func(r *apiv1.ApprovalPushRequest) { r.PhoneID = "" }, 400},
		{"wrong phone ID length", func(r *apiv1.ApprovalPushRequest) { r.PhoneID = "short" }, 400},
		{"http", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Endpoint = "http://web.push.apple.com/fixture" }, 400},
		{"subdomain", func(r *apiv1.ApprovalPushRequest) {
			r.Subscription.Endpoint = "https://fake.web.push.apple.com/fixture"
		}, 400},
		{"different host", func(r *apiv1.ApprovalPushRequest) {
			r.Subscription.Endpoint = "https://web.push.apple.com.example/fixture"
		}, 400},
		{"credentials", func(r *apiv1.ApprovalPushRequest) {
			r.Subscription.Endpoint = "https://user@web.push.apple.com/fixture"
		}, 400},
		{"wrong port", func(r *apiv1.ApprovalPushRequest) {
			r.Subscription.Endpoint = "https://web.push.apple.com:8443/fixture"
		}, 400},
		{"empty port", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Endpoint = "https://web.push.apple.com:/fixture" }, 400},
		{"fragment", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Endpoint = endpoint + "#" }, 400},
		{"empty endpoint", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Endpoint = "" }, 400},
		{"long endpoint", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Endpoint = endpoint + strings.Repeat("x", 2048) }, 400},
		{"bad curve point", func(r *apiv1.ApprovalPushRequest) {
			r.Subscription.P256DH = encoded.EncodeToString(append([]byte{4}, make([]byte, 64)...))
		}, 400},
		{"short public key", func(r *apiv1.ApprovalPushRequest) { r.Subscription.P256DH = "a" }, 400},
		{"wrong auth length", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Auth = encoded.EncodeToString(make([]byte, 15)) }, 400},
		{"bad auth base64", func(r *apiv1.ApprovalPushRequest) { r.Subscription.Auth = strings.Repeat("!", 22) }, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, sub := input, *input.Subscription
			r.Subscription = &sub
			tc.edit(&r)
			if got := f.do(http.MethodPost, path, homePortalToken, r); got.Code != tc.want {
				t.Fatalf("HTTP %d, want %d", got.Code, tc.want)
			}
		})
	}
	store := approvalpush.Store{Reader: f.srv.Live, Writer: f.srv.Client, Namespace: sessionNS}
	if slots, err := store.Slots(t.Context()); err != nil || len(slots) != 0 {
		t.Fatal("a refused request altered storage")
	}
	for n := byte(1); n <= 4; n++ {
		input.PhoneID = id(n)
		want := http.StatusNoContent
		if n == 4 {
			want = http.StatusConflict
		}
		if got := f.do(http.MethodPost, path, homePortalToken, input); got.Code != want {
			t.Fatalf("phone %d HTTP %d, want %d", n, got.Code, want)
		}
	}
	input.PhoneID, input.Subscription.Endpoint = id(1), "https://web.push.apple.com:443/fixture-replaced"
	if got := f.do(http.MethodPost, path, homePortalToken, input); got.Code != http.StatusNoContent {
		t.Fatalf("replacement HTTP %d", got.Code)
	}
	slots, err := store.Slots(t.Context())
	if err != nil || len(slots) != 3 {
		t.Fatal("replacement should leave three slots")
	}
	record, err := approvalpush.Open(opener, id(1), slots[id(1)])
	if err != nil || record.Subject != input.Subject || *record.Subscription != *input.Subscription {
		t.Fatal("replacement did not store the new subscription")
	}
	raw, err := json.Marshal(slots)
	if err != nil || strings.Contains(string(raw), input.Subscription.Endpoint) ||
		strings.Contains(string(raw), input.Subject) || strings.Contains(string(raw), input.Subscription.Auth) {
		t.Fatal("plaintext signup data visible in slots")
	}
	input.Subscription = nil
	if got := f.do(http.MethodPost, path, homePortalToken, input); got.Code != http.StatusNoContent {
		t.Fatalf("removal HTTP %d", got.Code)
	}
	slots, err = store.Slots(t.Context())
	if err != nil || len(slots) != 2 || slots[id(1)] != "" {
		t.Fatal("removal did not clear just the current phone")
	}
}
