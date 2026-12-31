package session

import (
	"encoding/binary"
	"net/http"
	"testing"
	"time"
)

func TestPhoneAnswerAdmissionBound(t *testing.T) {
	var admission phoneAnswerAdmission
	now := time.Now()
	var key Handle
	for i := range phoneAnswerSessions {
		binary.BigEndian.PutUint32(key[:], uint32(i))
		if !admission.allow(key, now) {
			t.Fatalf("admission refused session %d before reaching capacity", i)
		}
	}
	binary.BigEndian.PutUint32(key[:], phoneAnswerSessions)
	if admission.allow(key, now) || len(admission.fullAt) != phoneAnswerSessions {
		t.Fatal("admission exceeded its memory bound")
	}
	if !admission.allow(key, now.Add(phoneAnswerInterval)) || len(admission.fullAt) != 1 {
		t.Fatal("fully refilled buckets did not release capacity")
	}
}

func TestPhoneAnswerLimitIsPerSession(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	h := f.replica[0]
	passkey := newSyntheticPasskey(t)
	first := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
	second := f.addSession(t, db.store[0], first.phone, db.now())

	another := f.ask
	another.ID = "ask-0202020202020202"
	f.operator.asks[another.ID] = another
	digest, err := askViewDigest(another)
	if err != nil {
		t.Fatal("create second disposable request")
	}
	deny := map[string]string{"decision": "deny", "digest": digest}
	post := func(id string, auth phoneTestSession, body any) int {
		return phoneTestRequest(h, http.MethodPost, AsksPath+"/"+id+"/answer", phoneAuthCookie, auth, testPhoneOrigin, body).Code
	}
	for i := range 50 {
		if code := post(another.ID, phoneTestSession{}, deny); code != http.StatusForbidden {
			t.Fatalf("anonymous POST %d got HTTP %d, want 403", i+1, code)
		}
	}
	_, missing, _ := randomHandle()
	unknown := phoneTestSession{text: phoneHandleText(missing), csrf: first.csrf}
	for _, auth := range []phoneTestSession{unknown, {text: first.text, csrf: second.csrf}} {
		for range phoneAnswerBurst + 1 {
			if code := post(another.ID, auth, deny); code != http.StatusForbidden {
				t.Fatalf("unvalidated session got HTTP %d, want 403", code)
			}
		}
	}

	options := f.askChallenge(t, first)
	approve := map[string]any{
		"decision": "approve", "digest": f.digest, "challenge": options.ID,
		"credential": passkey.assertion(t, first.phone, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV),
	}
	if code := post(f.ask.ID, first, approve); code != http.StatusOK {
		t.Fatalf("Approve after anonymous traffic got HTTP %d, want 200", code)
	}
	// Use the remaining burst from this session with rejected display digests.
	mismatch := map[string]string{"decision": "deny", "digest": f.digest}
	for range phoneAnswerBurst - 1 {
		if code := post(another.ID, first, mismatch); code != http.StatusForbidden {
			t.Fatalf("mismatched digest got HTTP %d with capacity left, want 403", code)
		}
	}
	if code := post(another.ID, first, deny); code != http.StatusTooManyRequests {
		t.Fatalf("session beyond its burst got HTTP %d, want 429", code)
	}
	if code := post(another.ID, second, deny); code != http.StatusOK {
		t.Fatalf("Deny from another session got HTTP %d, want 200", code)
	}
	if f.operator.writes != 2 {
		t.Fatalf("operator received %d writes, want one Approve and one Deny", f.operator.writes)
	}
	db.clock.Add(phoneAnswerInterval.Microseconds())
	if code := post(another.ID, first, deny); code != http.StatusOK {
		t.Fatalf("answer retry after one refill got HTTP %d, want 200", code)
	}
}
