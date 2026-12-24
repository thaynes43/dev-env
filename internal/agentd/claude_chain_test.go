package agentd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/claudeauth"
)

// The chain below is synthetic and credential-free. It runs the production poll
// sequence (Daemon.pollClaude) so the order is pinned, not mirrored: a published
// generation is merged, a 401 turn is seen, and exactly one continue is sent.

func (rg *continueRig) pollProduction() {
	rg.stampNewAppliedGeneration(func() { rg.d.pollClaude(context.Background()) })
}

func TestClaudeChainHoldsRejectedGenerationUntilRenewal(t *testing.T) {
	const held = "Claude login was rejected; waiting for the next login before continuing"
	const sent = "Claude session continued after the login was renewed"
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	deliver := rg.r.handle
	rg.r.handle = func(c Cmd) (Result, error) {
		if c.Args[0] == "load-buffer" {
			if _, err := os.Stat(rg.s.statePath(rejectionFile)); !os.IsNotExist(err) {
				t.Errorf("observe must clear the old rejection before delivery: %v", err)
			}
		}
		return deliver(c)
	}
	// Keep the December 24 intervals and leave room before the real file clock.
	applied289 := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Second)
	if applied289.Before(loginNow) {
		applied289 = loginNow
	}
	now := applied289.Add(-time.Minute)
	rg.d.Now = func() time.Time { return now }
	apply := func(g uint64, at time.Time) {
		now = at
		a := projAccess(g, 9*time.Hour)
		a.ExpiresAt = applied289.Add(9 * time.Hour)
		publish(t, rg.live, a)
		rg.pollProduction()
	}
	rg.transcript(userTurn(now), acceptedTurn(now.Add(time.Second)))
	apply(288, now)
	apply(289, applied289)
	waiting := rg.continueOutcome()
	if waiting.Generation != 289 || waiting.Outcome != "waiting" {
		t.Fatalf("continue receipt for 289: %+v", waiting)
	}
	// 14:37:42 applied, 19:52:59 last answer, 19:53:09 first 401.
	ok := applied289.Add(5*time.Hour + 15*time.Minute + 17*time.Second)
	rg.appendTurn(userTurn(ok.Add(-time.Second)), acceptedTurn(ok))
	failed := ok.Add(10 * time.Second)
	rg.appendTurn(userTurn(failed.Add(-time.Second)), revokedTurn(failed))
	now = failed.Add(8 * time.Second)
	rg.pollProduction()
	if rg.continues() != 0 {
		t.Fatalf("sent %d continue(s) while rejected generation 289 was still applied", rg.continues())
	}
	assertHeld := func(generation uint64, receipt continueReceipt, heldCount, sentCount int) {
		t.Helper()
		var rejection claudeRejection
		if err := readJSONFile(rg.s.statePath(rejectionFile), &rejection); err != nil || rejection.Generation != generation {
			t.Fatalf("rejection for generation %d: %+v, %v", generation, rejection, err)
		}
		if got := rg.continueOutcome(); got != receipt {
			t.Fatalf("holding generation %d changed the continue receipt: %+v -> %+v", generation, receipt, got)
		}
		if got := strings.Count(rg.logs.String(), held); got != heldCount {
			t.Errorf("hold log count = %d, want %d", got, heldCount)
		}
		if got := strings.Count(rg.logs.String(), sent); got != sentCount {
			t.Errorf("sent log count = %d, want %d", got, sentCount)
		}
	}
	rg.pollProduction()
	assertHeld(289, waiting, 1, 0)
	rg.restart()
	rg.d.Now = func() time.Time { return now }
	failed = failed.Add(58 * time.Second) // 19:54:07 last 401 on 289
	rg.appendTurn(userTurn(failed.Add(-time.Second)), revokedTurn(failed))
	now = failed.Add(time.Second)
	rg.pollProduction()
	assertHeld(289, waiting, 1, 0)
	apply(290, failed.Add(37*time.Second)) // 19:54:44 applied
	if rg.continues() != 1 {
		t.Fatalf("continues after applying 290 = %d, want 1", rg.continues())
	}
	receipt290 := rg.continueOutcome()
	now = now.Add(time.Minute)
	rg.appendTurn(userTurn(now.Add(-time.Second)), revokedTurn(now))
	rg.pollProduction()
	assertHeld(290, receipt290, 2, 1)
	if rg.continues() != 1 {
		t.Fatalf("continues while rejected 290 was still applied = %d, want 1", rg.continues())
	}
	apply(291, now.Add(time.Minute))
	rg.pollProduction()
	if rg.continues() != 2 || strings.Count(rg.logs.String(), sent) != 2 {
		t.Fatalf("continues after two renewals = %d, want 2", rg.continues())
	}
}

// publishKubelet writes the projection the way a kubelet Secret volume updates it:
// a fresh timestamped directory, then an atomic swap of the ..data symlink.
func publishKubelet(t *testing.T, live string, gen int, a claudeauth.Access) {
	t.Helper()
	raw, err := claudeauth.Encode(a, loginNow)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(live)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stamp := filepath.Join(dir, "..2026_11_04_00_00_0"+string(rune('0'+gen)))
	if err := os.MkdirAll(stamp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stamp, filepath.Base(live)), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "..data_tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Base(stamp), tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(live); err != nil {
		if err := os.Symlink(filepath.Join("..data", filepath.Base(live)), live); err != nil {
			t.Fatal(err)
		}
	}
}

// One production poll merges the new generation and then continues. Running the
// continue before the merge, or without the merge, sends nothing in that poll.
func TestClaudeChainPollClaudePinsProductionOrder(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	publish(t, rg.live, projAccess(1, 9*time.Hour))
	rg.pollProduction()
	rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.pollProduction()
	if rg.continues() != 0 {
		t.Fatal("sent before a new generation was published")
	}
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.pollProduction()
	if rg.continues() != 1 {
		t.Fatalf("one production poll must merge generation 2 and then continue once: %d", rg.continues())
	}
}

// keeper-format bytes -> kubelet layout -> merge -> 401 turn -> one continue, and
// no second continue for the same generation across polls and a restart.
func TestClaudeChainPublishToContinueOnce(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	publishKubelet(t, rg.live, 1, projAccess(1, 9*time.Hour))
	rg.pollProduction()
	if rg.continues() != 0 {
		t.Fatal("sent on a healthy first generation")
	}
	rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.pollProduction()
	if rg.continues() != 0 {
		t.Fatal("sent before generation 2")
	}
	publishKubelet(t, rg.live, 2, projAccess(2, 9*time.Hour))
	rg.pollProduction()
	if rg.continues() != 1 {
		t.Fatalf("continues after generation 2: %d", rg.continues())
	}
	for i := 0; i < 5; i++ {
		rg.pollProduction()
	}
	rg.restart()
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.pollProduction()
	if rg.continues() != 1 {
		t.Errorf("repeated polls or a restart sent again: %d", rg.continues())
	}
	var rc continueReceipt
	if err := readJSONFile(rg.s.statePath(continueReceiptFile), &rc); err != nil || rc.Generation != 2 || rc.Outcome != "sent" {
		t.Errorf("receipt %+v %v", rc, err)
	}
	rg.assertNoToken()
}

// Material that must not start a retry: a lower generation, a
// document naming refresh material, and a send whose receipt says it may have happened.
func TestClaudeChainRefusedMaterialNeverRetries(t *testing.T) {
	setup := func(t *testing.T) *continueRig {
		rg := newContinueRig(t, protocol.ModeRemote, true, true)
		rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
		publish(t, rg.live, projAccess(2, 9*time.Hour))
		rg.pollProduction()
		rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Minute)))
		rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
		rg.pollProduction()
		if rg.continues() != 0 {
			t.Fatal("sent without a new generation")
		}
		return rg
	}
	t.Run("lower generation", func(t *testing.T) {
		rg := setup(t)
		publish(t, rg.live, projAccess(1, 9*time.Hour))
		rg.pollProduction()
		if rg.continues() != 0 {
			t.Error("a rolled-back generation started a continue")
		}
		var receipt claudeReceipt
		if err := readJSONFile(rg.s.statePath("claude-access-generation.json"), &receipt); err != nil || receipt.Generation != 2 {
			t.Errorf("a lower generation was merged: receipt %+v %v", receipt, err)
		}
	})
	t.Run("refresh material in the document", func(t *testing.T) {
		rg := setup(t)
		raw, err := claudeauth.Encode(projAccess(3, 9*time.Hour), loginNow)
		if err != nil {
			t.Fatal(err)
		}
		tampered := strings.Replace(string(raw), "{", `{"refreshToken":"`+canaryRefresh+`",`, 1)
		writeRaw(t, rg.live, []byte(tampered))
		rg.pollProduction()
		if rg.continues() != 0 {
			t.Error("a document naming refresh material started a continue")
		}
		rg.assertNoToken()
	})
	t.Run("a send that may have happened", func(t *testing.T) {
		rg := setup(t)
		if err := writeJSONFile(rg.s.statePath(continueReceiptFile), continueReceipt{Generation: 3, Outcome: "sending", EvaluatedAt: loginNow.Add(3 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		publish(t, rg.live, projAccess(3, 9*time.Hour))
		rg.pollProduction()
		rg.pollProduction()
		if rg.continues() != 0 {
			t.Error("repeated an uncertain send")
		}
	})
}

// CG-7: the consumer used to follow whatever account the keeper projected and send a
// continue for it (pinned here as a characterization until the guard landed). It now
// records the account and sends no automatic continue for a generation of another
// account; same-account behaviour is unchanged (every other chain test).
func TestClaudeChainStopsAtAnAccountChange(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.pollProduction()
	rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.pollProduction()
	other := projAccess(3, 9*time.Hour)
	other.AccountUUID = "33333333-3333-4333-8333-333333333333"
	publish(t, rg.live, other)
	rg.pollProduction()
	rg.pollProduction()
	if rg.continues() != 0 {
		t.Fatalf("a continue was sent for a generation of another account: %d", rg.continues())
	}
}
