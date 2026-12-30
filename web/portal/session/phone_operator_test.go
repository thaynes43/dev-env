package session

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

type phoneNoticeRegistration struct {
	auth phoneTestSession
	id   Handle
	body map[string]any
}

func preparePhoneNoticeRegistration(t *testing.T, h *phoneHTTP, refresh string) phoneNoticeRegistration {
	t.Helper()
	text, err := h.newSession(t.Context(), phoneSession{
		Created: h.now(), Refresh: refresh, SetupAccess: testPhoneAccess,
	}, true)
	if err != nil {
		t.Fatal("seed a disposable setup session")
	}
	auth := phoneTestSession{text: text}
	w := phoneTestRequest(h, http.MethodGet, "/phone/setup", phoneSetupCookie, auth, testPhoneOrigin, nil)
	var status map[string]string
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &status) != nil || status["csrf"] == "" {
		t.Fatal("setup session lacked its CSRF token")
	}
	auth.csrf = status["csrf"]
	start := phoneTestRequest(h, http.MethodPost, "/phone/setup/begin", phoneSetupCookie, auth, testPhoneOrigin, nil)
	reg := phoneOptions(t, start)
	id, ok := phoneHandle(json.RawMessage(strconv.Quote(reg.Options.PublicKey.User.ID)))
	if !ok {
		t.Fatal("registration has no phone handle")
	}
	return phoneNoticeRegistration{auth: auth, id: id, body: map[string]any{
		"challenge": reg.ID, "phone": reg.Options.PublicKey.User.ID,
		"credential": newSyntheticPasskey(t).registration(t, reg.Options.PublicKey.Challenge, testPhoneOrigin),
	}}
}

func (a phoneNoticeRegistration) finish(h http.Handler) *httptest.ResponseRecorder {
	return phoneTestRequest(h, http.MethodPost, "/phone/setup/finish", phoneSetupCookie, a.auth, testPhoneOrigin, a.body)
}

func TestPhoneNoticeOperatorResultsPostgres(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	h := f.replica[0]
	token := fixtureOperatorToken(apiv1.TokenAudience, time.Now().Add(time.Hour))
	root := t.TempDir()
	writePhoneFixtureFile(t, filepath.Join(root, "operator-token"), []byte(token))
	seen := map[string]bool{}
	for _, tc := range []struct {
		name, state   string
		status, calls int
		stored        bool
	}{
		{name: "refused", state: "setup-notice-unavailable", status: http.StatusServiceUnavailable, calls: 1},
		{name: "slow", state: "setup-notice-unavailable", status: http.StatusServiceUnavailable, calls: 1},
		{name: "limited", state: "setup-notice-limit", status: http.StatusTooManyRequests, calls: 1},
		{name: "unreachable", state: "setup-notice-unavailable", status: http.StatusServiceUnavailable},
		{name: "wrong-ca", state: "setup-notice-unavailable", status: http.StatusServiceUnavailable},
		{name: "redirect", state: "setup-notice-unavailable", status: http.StatusServiceUnavailable, calls: 1},
		{name: "file-failed-after-ack", status: http.StatusServiceUnavailable, calls: 1},
		{name: "first-stored-phone", status: http.StatusOK, calls: 1, stored: true},
		{name: "second-stored-phone", status: http.StatusOK, calls: 1, stored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := preparePhoneNoticeRegistration(t, h, "synthetic-notice-grant-"+tc.name)
			var requests atomic.Int32
			var breakAllowFile atomic.Bool
			notices := make(chan apiv1.PhoneAddedRequest, 3)
			const host = "operator.approval.test"
			operator, ca := phoneBrowserTLS(t, host)
			operator.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != apiv1.PortalPhoneAddedPath || r.Method != http.MethodPost ||
					r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Content-Type") != "application/json" {
					t.Error("unexpected phone notice request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var input apiv1.PhoneAddedRequest
				decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&input) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
					t.Error("invalid phone notice payload")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				notices <- input
				switch tc.name {
				case "refused":
					w.WriteHeader(http.StatusForbidden)
				case "limited":
					w.WriteHeader(http.StatusTooManyRequests)
				case "slow":
					select {
					case <-r.Context().Done():
					case <-time.After(4 * phoneNoticeTimeout):
						t.Error("the client did not cancel its notice")
					}
				case "redirect":
					http.Redirect(w, r, "/must-not-follow", http.StatusFound)
				case "file-failed-after-ack":
					breakAllowFile.Store(true)
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusOK)
				}
			})
			operator.StartTLS()
			origin := phoneBrowserOrigin(host, operator.Listener.Addr())
			port := strconv.Itoa(operator.Listener.Addr().(*net.TCPAddr).Port)
			if tc.name == "unreachable" {
				operator.Close()
			}
			if tc.name == "wrong-ca" {
				_, ca = mintNamed(t, host)
			}
			client, err := pinnedClient(ca, host, phoneOperatorTimeout, phoneLoopbackDial(port))
			if err != nil {
				t.Fatal("could not pin the fixture CA")
			}
			h.asks = phoneAsks{mount: phoneConfigMount{root: root}, source: AsksSource{
				client: client, now: h.now, privateOrigin: origin,
			}}
			f.replica[1].asks = h.asks
			allow := db.store[0].allow
			if tc.name == "file-failed-after-ack" {
				open := allow.openDir
				allow.openDir = func(path string) (*os.File, error) {
					if breakAllowFile.Load() {
						return nil, os.ErrPermission
					}
					return open(path)
				}
				t.Cleanup(func() { allow.openDir = open })
			}
			start := time.Now()
			w := reg.finish(h)
			if w.Code != tc.status {
				t.Fatalf("finish setup returned HTTP %d, want %d", w.Code, tc.status)
			}
			if tc.name == "slow" && time.Since(start) >= 2*phoneNoticeTimeout+500*time.Millisecond {
				t.Fatal("notice outlasted its bounded operator call")
			}
			if tc.state != "" {
				var got map[string]string
				if json.Unmarshal(w.Body.Bytes(), &got) != nil || got["state"] != tc.state {
					t.Fatal("wrong setup failure state")
				}
			}
			if count := int(requests.Load()); count != tc.calls {
				t.Fatalf("operator received %d requests, want %d", count, tc.calls)
			}
			if tc.calls == 1 {
				select {
				case notice := <-notices:
					stamp, err := time.Parse(time.RFC3339Nano, notice.AddedAt)
					if err != nil || !stamp.Equal(h.now()) || !apiv1.ValidPhoneNoticeID(notice.ID) ||
						notice.ID == hex.EncodeToString(reg.id[:]) || seen[notice.ID] {
						t.Fatal("notice lacked a current, independent random ID and timestamp")
					}
					seen[notice.ID] = true
				default:
					t.Fatal("the operator did not decode a notice")
				}
			}
			var stored bool
			err = db.admin.QueryRow(t.Context(), "SELECT EXISTS(SELECT 1 FROM portal.approval_phones WHERE phone_id=$1)", reg.id[:]).Scan(&stored)
			if err != nil || stored != tc.stored {
				t.Fatal("phone row disagreed with setup outcome")
			}
			_, err = os.Stat(filepath.Join(allow.dir, allow.name(reg.id)))
			if (tc.stored && err != nil) || (!tc.stored && !errors.Is(err, os.ErrNotExist)) {
				t.Fatal("allow file disagreed with setup outcome")
			}
			if replay := reg.finish(f.replica[1]); replay.Code != http.StatusForbidden || int(requests.Load()) != tc.calls {
				t.Fatal("the registration try could be reused")
			}
			if tc.stored {
				receipt := findCookie(t, w, phoneSetupReceipt)
				if receipt.Value != AsksPath || !receipt.Secure || !receipt.HttpOnly {
					t.Fatal("successful setup did not issue a receipt for the return page")
				}
			} else {
				for _, cookie := range w.Result().Cookies() {
					if cookie.Name == phoneSetupReceipt || cookie.Name == phoneAuthCookie {
						t.Fatal("refused setup issued a receipt or phone session")
					}
				}
			}
			if tc.stored && db.store[1].allow.check(t.Context(), reg.id) != nil {
				t.Fatal("the other replica could not see the authorized phone file")
			}
			if !tc.stored && !errors.Is(db.store[1].allow.check(t.Context(), reg.id), portal.ErrDenied) {
				t.Fatal("the other replica did not refuse the missing allow file")
			}
		})
	}
}
