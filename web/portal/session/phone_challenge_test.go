package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/web/portal"
)

func TestPhoneSignInStartsDoNotExhaustOtherChallenges(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	var offset atomic.Int64
	for _, store := range db.store {
		store.db.admissionNow = func(real time.Time) time.Time { return real.Add(time.Duration(offset.Load())) }
	}
	startSignIn := func(replica int) int {
		text, _, err := randomHandle()
		if err != nil {
			t.Fatal("generate anonymous browser handle")
		}
		browser := phoneTestSession{text: text, csrf: text}
		return phoneTestRequest(f.replica[replica], "POST", "/auth/login", phoneBrowserCookie, browser, testPhoneOrigin, nil).Code
	}
	accepted := 0
	for i := 0; i < 270; i++ {
		// One admitted start per second, with all starts still live.
		const step = 1010 * time.Millisecond
		offset.Add(int64(step))
		db.clock.Add(step.Microseconds())
		switch status := startSignIn(i % 2); status {
		case http.StatusOK:
			accepted++
		case http.StatusServiceUnavailable:
		default:
			t.Fatalf("unexpected sign-in admission status %d", status)
		}
	}
	if accepted != phoneChallengeCap {
		t.Fatalf("sign-in capacity accepted %d starts", accepted)
	}
	// Spend the remaining shared sign-in rate budget too. Opening needs
	// both a separate challenge capacity and independent rate admission.
	for i := range 4 {
		if status := startSignIn(i % 2); status != http.StatusServiceUnavailable {
			t.Fatalf("a full sign-in category returned %d", status)
		}
	}
	text, _, err := randomHandle()
	if err != nil {
		t.Fatal("generate browser handle")
	}
	browser := phoneTestSession{text: text, csrf: text}
	phoneOptions(t, phoneTestRequest(f.replica[1], "POST", "/phone/open/begin", phoneBrowserCookie, browser, testPhoneOrigin, nil))

	setupCookie, err := f.replica[0].newSession(context.Background(), phoneSession{Created: db.now(), Refresh: "synthetic-setup"}, true)
	if err != nil {
		t.Fatal("create sealed setup session")
	}
	setup := phoneTestSession{text: setupCookie}
	w := phoneTestRequest(f.replica[1], "GET", "/phone/setup", phoneSetupCookie, setup, testPhoneOrigin, nil)
	var state map[string]string
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &state) != nil || state["csrf"] == "" {
		t.Fatal("setup session could not be opened")
	}
	setup.csrf = state["csrf"]
	phoneOptions(t, phoneTestRequest(f.replica[1], "POST", "/phone/setup/begin", phoneSetupCookie, setup, testPhoneOrigin, nil))

	auth = f.addSession(t, db.store[0], auth.phone, db.now())
	f.askChallenge(t, auth)
}

func TestPhoneChallengeCapsAreIndependent(t *testing.T) {
	db := newPhoneDBFixture(t)
	ctx := context.Background()
	for _, kind := range []string{"login", "open", "register", "approve"} {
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
			for _, other := range []string{"login", "open", "register", "approve"} {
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
