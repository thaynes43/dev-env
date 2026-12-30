package approvalpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func pushB64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func rfcValue(t *testing.T, encoded string) []byte {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal("invalid RFC 8291 fixture")
	}
	return raw
}

func TestRFC8291AppendixA(t *testing.T) {
	// Published example keys and ciphertext, solely to verify RFC interoperability.
	as, err := ecdh.P256().NewPrivateKey(rfcValue(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	ua, err := ecdh.P256().NewPublicKey(rfcValue(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"))
	if err != nil {
		t.Fatal(err)
	}
	salt := rfcValue(t, "DGv6ra1nlYgDCS1FRnbzlw")
	auth := rfcValue(t, "BTBZMqHH6r4Tts7J_aSIgg")
	plain := rfcValue(t, "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24")
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	got, err := encryptPush(as, ua, auth, salt, plain)
	if err != nil || !bytes.Equal(got, rfcValue(t, want)) {
		t.Fatal("RFC 8291 example encryption differs")
	}
}

func newPushFixture(t *testing.T) (*ecdh.PrivateKey, []byte, apiv1.ApprovalPushSubscription) {
	t.Helper()
	phone, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return phone, auth, apiv1.ApprovalPushSubscription{
		Endpoint: pushAudience + "/fixture-subscription", P256DH: pushB64(phone.PublicKey().Bytes()), Auth: pushB64(auth),
	}
}

func TestSenderAgainstLocalAppleStandIn(t *testing.T) {
	phone, auth, sub := newPushFixture(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	const owner = "https://portal.example"
	now := time.Now().UTC().Truncate(time.Second)
	payload := []byte(`{"web_push":8030,"notification":{"title":"Fixture","navigate":"https://portal.example/asks"}}`)
	for _, tc := range []struct {
		name       string
		codes      []int
		retryAfter string
		want       int
		timeLeft   time.Duration
		ttl        string
	}{
		{"deadline below minimum", []int{201}, "", 201, 3 * time.Minute, "300"},
		{"deadline between bounds", []int{201}, "", 201, 47 * time.Minute, "2820"},
		{"deadline above maximum", []int{201}, "", 201, 48 * time.Hour, "86400"},
		{"no deadline", []int{201}, "", 201, 0, "86400"},
		{"not found", []int{404}, "", 404, 5 * time.Minute, "300"},
		{"gone", []int{410}, "", 410, 5 * time.Minute, "300"},
		{"rate limit then accepted", []int{429, 201}, "0", 201, 5 * time.Minute, "300"},
		{"server error then accepted", []int{503, 201}, "0", 201, 5 * time.Minute, "300"},
		{"retry bounded", []int{500, 502}, "0", 502, 5 * time.Minute, "300"},
		{"long retry deferred", []int{429}, "120", 429, 5 * time.Minute, "300"},
		{"other refusal", []int{403}, "", 403, 5 * time.Minute, "300"},
		{"timeout", []int{0}, "", 0, 5 * time.Minute, "300"},
		{"redirect to GET", []int{302}, "", 302, 5 * time.Minute, "300"},
		{"redirect repeating POST", []int{307}, "", 307, 5 * time.Minute, "300"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := int(calls.Add(1))
				if call > len(tc.codes) || r.URL.Path != "/fixture-subscription" || r.Host != apiv1.ApprovalPushHost {
					t.Error("unexpected destination, redirect or retry")
					w.WriteHeader(400)
					return
				}
				verifyPushRequest(t, r, key, phone, auth, payload, owner, now, tc.ttl)
				code := tc.codes[call-1]
				if code == 0 {
					<-r.Context().Done()
					return
				}
				if code == 302 || code == 307 {
					w.Header().Set("Location", pushAudience+"/not-the-subscription")
				}
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(code)
			}))
			defer srv.Close()

			sender, err := NewSender(key, owner)
			if err != nil {
				t.Fatal(err)
			}
			transport := sender.client.Transport.(*http.Transport)
			transport.TLSClientConfig.ServerName = srv.Certificate().DNSNames[0]
			roots := x509.NewCertPool()
			roots.AddCert(srv.Certificate())
			transport.TLSClientConfig.RootCAs = roots
			transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != apiv1.ApprovalPushHost+":443" {
					t.Error("unexpected outbound host")
					return nil, ErrUnavailable
				}
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}
			defer sender.client.CloseIdleConnections()
			sender.now = func() time.Time { return now }
			deadline := time.Time{}
			if tc.timeLeft != 0 {
				deadline = now.Add(tc.timeLeft)
			}
			got := sender.Send(t.Context(), sub, payload, deadline)
			if got.Status != tc.want || int(calls.Load()) != len(tc.codes) {
				t.Fatalf("status %d, %d calls, want %d and %d", got.Status, calls.Load(), tc.want, len(tc.codes))
			}
		})
	}
}

func TestSenderTransportFailuresAreUnconfirmed(t *testing.T) {
	_, _, sub := newPushFixture(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"DNS", &net.DNSError{IsNotFound: true}},
		{"dial", &net.OpError{Op: "dial", Err: ErrUnavailable}},
		{"TLS", tls.RecordHeaderError{Msg: "fixture TLS failure"}},
		{"timeout", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender, err := NewSender(key, "https://portal.example")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			sender.client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
				calls.Add(1)
				return nil, tc.err
			}
			result := sender.Send(t.Context(), sub, []byte("{}"), time.Time{})
			if result.Status != 0 || calls.Load() != 1 {
				t.Fatalf("transport failure returned status %d and %d attempts", result.Status, calls.Load())
			}
		})
	}
}

func verifyPushRequest(t *testing.T, r *http.Request, key *ecdsa.PrivateKey, phone *ecdh.PrivateKey, auth, payload []byte, owner string, now time.Time, ttl string) {
	t.Helper()
	if r.Method != http.MethodPost || r.Header.Get("Content-Encoding") != "aes128gcm" ||
		r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("TTL") != ttl ||
		r.Header.Get("Urgency") != "high" {
		t.Error("missing HTTP Web Push headers")
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "vapid t=")
	token, public, found := strings.Cut(bearer, ", k=")
	if !ok || !found {
		t.Error("missing VAPID authorization")
		return
	}
	expected, err := key.PublicKey.ECDH()
	if err != nil || public != pushB64(expected.Bytes()) {
		t.Error("wrong VAPID public key")
		return
	}
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	var claims jwt.Claims
	if err != nil || parsed.Claims(&key.PublicKey, &claims) != nil {
		t.Error("VAPID signature not verifiable")
		return
	}
	if len(parsed.Headers) != 1 || parsed.Headers[0].ExtraHeaders[jose.HeaderType] != "JWT" ||
		len(claims.Audience) != 1 || claims.Audience[0] != pushAudience ||
		claims.Expiry == nil || !claims.Expiry.Time().Equal(now.Add(time.Hour)) || claims.Subject != owner {
		t.Error("unexpected VAPID claims")
	}

	wire, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil || len(wire) < 103 || len(wire) > 4096 || binary.BigEndian.Uint32(wire[16:20]) != 4096 || wire[20] != 65 {
		t.Error("invalid RFC 8188 envelope")
		return
	}
	ephemeral, err := ecdh.P256().NewPublicKey(wire[21:86])
	if err != nil || bytes.Equal(expected.Bytes(), wire[21:86]) {
		t.Error("invalid or reused VAPID key for payload encryption")
		return
	}
	shared, err := phone.ECDH(ephemeral)
	if err != nil {
		t.Error("phone cannot derive shared secret")
		return
	}
	info := "WebPush: info\x00" + string(phone.PublicKey().Bytes()) + string(wire[21:86])
	material, err := hkdf.Key(sha256.New, shared, auth, info, 32)
	if err != nil {
		t.Error("invalid key material")
		return
	}
	cek, err := hkdf.Key(sha256.New, material, wire[:16], "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		t.Error("invalid content encryption key")
		return
	}
	nonce, err := hkdf.Key(sha256.New, material, wire[:16], "Content-Encoding: nonce\x00", 12)
	if err != nil {
		t.Error("invalid nonce")
		return
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Error("invalid AES key")
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Error("invalid GCM parameters")
		return
	}
	plain, err := gcm.Open(nil, nonce, wire[86:], nil)
	if err != nil || !bytes.Equal(plain, append(bytes.Clone(payload), 2)) {
		t.Error("phone failed to decrypt the expected payload")
	}
}
