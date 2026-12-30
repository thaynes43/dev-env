package session

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type phoneCookieDBProbe struct{ acquires int }

func (p *phoneCookieDBProbe) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	p.acquires++
	return ctx
}

func (*phoneCookieDBProbe) TraceAcquireEnd(*pgxpool.Pool, pgxpool.TraceAcquireEndData) {}
func (*phoneCookieDBProbe) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (*phoneCookieDBProbe) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestPhoneSessionCookiesShareHandlesAcrossCopies(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, mode := range []phoneRuntimeMode{privatePhoneMode, publicPhoneMode} {
		copies := [2]*phoneSessionCookies{
			newPhoneSessionCookies(key, strings.Repeat("g", 32), mode),
			newPhoneSessionCookies(key, strings.Repeat("g", 32), mode),
		}
		for i, copy := range copies {
			for _, name := range []string{phoneAuthCookie, phoneSetupCookie} {
				value, handle, err := copy.newHandle(name)
				if err != nil {
					t.Fatal("mint cookie")
				}
				plain, _, _ := strings.Cut(value, ".")
				if handle != sha256.Sum256([]byte(plain)) {
					t.Fatal("tag changed the stored handle")
				}
				r := httptest.NewRequest("GET", testPhoneOrigin, nil)
				r.AddCookie(&http.Cookie{Name: name, Value: value})
				verified, err := copies[1-i].requestHandle(r, name)
				if err != nil || verified != handle {
					t.Fatalf("mode %t: copy %d refused copy %d's %s cookie", mode, 1-i, i, name)
				}
			}
		}
	}
}

func TestPhoneFalseSessionCookiesHaveNoDownstreamCalls(t *testing.T) {
	db := fixtureStore(t)
	probe := &phoneCookieDBProbe{}
	config, err := pgxpool.ParseConfig("postgres://disposable:unused@127.0.0.1/disposable?sslmode=disable")
	if err != nil {
		t.Fatal("construct database probe")
	}
	config.ConnConfig.Tracer = probe
	config.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("database probe refuses every dial")
	}
	db.pool, err = pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal("construct database probe pool")
	}
	t.Cleanup(db.Close)

	identity, provider := newPhoneProviderFixture(t, db.now)
	var notices int
	operator := &phoneOperatorFixture{onNotice: func(context.Context, time.Time) int {
		notices++
		return http.StatusServiceUnavailable
	}}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	allow := newPhoneAllowFiles(t.TempDir(), key, db.generation)
	phoneID := phoneHandleText(Handle{1})
	ask := AsksPath + "/ask-0123456789abcdef"
	routes := []struct {
		method, path, cookie, body string
	}{
		{"GET", AsksPath, phoneAuthCookie, ""},
		{"GET", ask, phoneAuthCookie, ""},
		{"GET", phoneSettingsPath, phoneAuthCookie, ""},
		{"POST", ask + "/challenge", phoneAuthCookie, `{"digest":"synthetic"}`},
		{"POST", ask + "/answer", phoneAuthCookie, `{"decision":"deny","digest":"synthetic"}`},
		{"POST", ask + "/answer", phoneAuthCookie, `{"decision":"approve","digest":"synthetic","challenge":"x","credential":{}}`},
		{"POST", "/auth/logout", phoneAuthCookie, `{"unused":false}`},
		{"POST", "/phone/remove", phoneAuthCookie, `{}`},
		{"POST", "/phone/remove", phoneSetupCookie, `{"phone":"` + phoneID + `"}`},
		{"GET", "/phone/setup", phoneSetupCookie, ""},
		{"POST", "/phone/setup/begin", phoneSetupCookie, ""},
		{"POST", "/phone/setup/finish", phoneSetupCookie, `{"challenge":"x","phone":"` + phoneID + `","credential":{}}`},
	}
	for _, mode := range []struct {
		name string
		mode phoneRuntimeMode
	}{{"private", privatePhoneMode}, {"public", publicPhoneMode}} {
		t.Run(mode.name, func(t *testing.T) {
			signer := newPhoneSessionCookies(key, db.generation, mode.mode)
			otherMode := newPhoneSessionCookies(key, db.generation, !mode.mode)
			oldGeneration := newPhoneSessionCookies(key, strings.Repeat("o", 32), mode.mode)
			h, err := newPhoneHTTP(phoneStore{db: db, person: testPhonePerson, removalPool: db.pool, allow: allow, cookies: signer}, provider,
				&TokenVerifier{issuer: testPhoneIssuer, clientID: provider.oauth.ClientID}, operator, testPhoneOrigin)
			if err != nil {
				t.Fatal("construct approval app")
			}
			mint := func(s *phoneSessionCookies, name string) string {
				t.Helper()
				value, _, err := s.newHandle(name)
				if err != nil {
					t.Fatal("mint cookie")
				}
				return value
			}
			values := map[string][]struct{ label, value string }{}
			for name, other := range map[string]string{phoneAuthCookie: phoneSetupCookie, phoneSetupCookie: phoneAuthCookie} {
				valid := mint(signer, name)
				plain, tag, _ := strings.Cut(valid, ".")
				unissued, _, _ := strings.Cut(mint(signer, name), ".")
				first := "A"
				if tag[0] == 'A' {
					first = "B"
				}
				values[name] = []struct{ label, value string }{
					{"missing", ""}, {"untagged", plain}, {"short-tag", valid[:len(valid)-1]},
					{"invalid-encoding", plain + ".!" + tag[1:]}, {"wrong-tag", plain + "." + first + tag[1:]},
					{"swapped-handle", unissued + "." + tag},
					{"other-purpose", mint(signer, other)}, {"other-mode", mint(otherMode, name)},
					{"old-generation", mint(oldGeneration, name)}, {"duplicate", valid},
				}
			}
			for _, route := range routes {
				for _, value := range values[route.cookie] {
					t.Run(route.method+" "+route.path+"/"+route.cookie+"/"+value.label, func(t *testing.T) {
						for _, accept := range []string{"application/json", "text/html"} {
							r := httptest.NewRequest(route.method, testPhoneOrigin+route.path, strings.NewReader(route.body))
							r.Header.Set("Accept", accept)
							r.Header.Set("Origin", testPhoneOrigin)
							r.Header.Set("Content-Type", "application/json")
							r.Header.Set(phoneCSRFHeader, strings.Repeat("a", 43))
							if value.value != "" {
								r.AddCookie(&http.Cookie{Name: route.cookie, Value: value.value})
							}
							if value.label == "duplicate" {
								r.AddCookie(&http.Cookie{Name: route.cookie, Value: "synthetic"})
							}
							w := httptest.NewRecorder()
							h.ServeHTTP(w, r)
							unlock := route.method == "GET" && (route.path == phoneSettingsPath || (accept == "text/html" && route.cookie == phoneAuthCookie))
							if unlock {
								if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Open with Face ID") {
									t.Error("expected the unlock page")
								}
							} else if w.Code != http.StatusForbidden {
								t.Errorf("expected a refusal, got HTTP %d", w.Code)
							}
							if probe.acquires != 0 || len(identity.calls) != 0 || operator.reads != 0 || operator.writes != 0 || notices != 0 {
								t.Fatalf("false cookie reached PostgreSQL (%d), Authentik (%d), or the operator (%d)",
									probe.acquires, len(identity.calls), operator.reads+operator.writes+notices)
							}
						}
					})
				}
			}
		})
	}
}
