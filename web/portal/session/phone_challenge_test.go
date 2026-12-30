package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/thaynes43/dev-env/web/portal"
)

func assertAnonymousPhoneStartsLeaveNoRows(t *testing.T, f phoneHTTPFixture) {
	t.Helper()
	for i := range 300 {
		browser := newPhoneTestBrowser(t)
		for _, path := range []string{"/phone/open/begin", "/auth/login"} {
			w := phoneTestRequest(f.replica[i%2], "POST", path, phoneBrowserCookie, browser, testPhoneOrigin, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("anonymous start %d for %s returned %d", i, path, w.Code)
			}
		}
	}
	var challenges, sessions, phones int
	if err := f.db.admin.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM portal.approval_challenges),
		(SELECT count(*) FROM portal.sessions),
		(SELECT count(*) FROM portal.approval_phones)`).Scan(&challenges, &sessions, &phones); err != nil {
		t.Fatal("count rows after anonymous starts")
	}
	if challenges != 0 || sessions != 0 || phones != 0 || len(f.provider.calls) != 0 {
		t.Fatal("anonymous starts left state or reached Authentik")
	}
}

func newPhoneTestBrowser(t *testing.T) phoneTestSession {
	t.Helper()
	text, _, err := randomHandle()
	if err != nil {
		t.Fatal("generate a disposable phone browser handle")
	}
	return phoneTestSession{text: text, csrf: text}
}

func TestPhoneChallengeCapsAreIndependent(t *testing.T) {
	db := newPhoneDBFixture(t)
	ctx := context.Background()
	for _, kind := range []string{"register", "approve"} {
		t.Run(kind, func(t *testing.T) {
			db.fixture(t)
			for i := 0; i <= phoneChallengeCap; i++ {
				_, id, err := randomHandle()
				if err != nil {
					t.Fatal("generate disposable challenge handle")
				}
				payload := phoneCeremony{Binding: phoneBinding{Session: id}}
				err = db.store[i%2].putChallenge(ctx, kind, id, Handle{}, payload, db.now().Add(phoneChallengeTTL))
				if i < phoneChallengeCap && err != nil {
					t.Fatalf("challenge %d refused: %v", i, err)
				}
				if i == phoneChallengeCap && !errors.Is(err, portal.ErrUnavailable) {
					t.Fatalf("kind %s exceeded capacity: %v", kind, err)
				}
			}
			for _, other := range []string{"register", "approve"} {
				if other == kind {
					continue
				}
				_, id, err := randomHandle()
				if err != nil {
					t.Fatal("generate disposable challenge handle")
				}
				if err := db.store[1].putChallenge(ctx, other, id, Handle{},
					phoneCeremony{Binding: phoneBinding{Session: id}}, db.now().Add(phoneChallengeTTL)); err != nil {
					t.Fatalf("a full %s challenge category blocked %s", kind, other)
				}
			}
		})
	}
}

func TestPhoneApprovalChallengesReplaceOldestForOneSession(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	other := f.addSession(t, db.store[1], auth.phone, db.now())
	saved := f.askChallenge(t, other)
	var starts [3]phoneTestOptions
	for i := range starts {
		starts[i] = phoneOptions(t, phoneTestRequest(f.replica[i%2], "POST", f.path+"/challenge", phoneAuthCookie,
			auth, testPhoneOrigin, map[string]string{"digest": f.digest}))
	}
	for i, start := range append(starts[:], saved) {
		id, ok := phoneHandle(json.RawMessage(strconv.Quote(start.ID)))
		if !ok {
			t.Fatal("invalid approval challenge handle")
		}
		var ceremony phoneCeremony
		err := db.store[(i+1)%2].takeChallenge(context.Background(), "approve", id, auth.phone, &ceremony)
		if i == 0 && !errors.Is(err, portal.ErrDenied) {
			t.Fatal("oldest approval challenge was still live")
		}
		if i > 0 && err != nil {
			t.Fatalf("approval challenge %d was evicted or unopenable", i)
		}
	}
}
