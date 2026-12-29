package keeper

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	clocktesting "k8s.io/utils/clock/testing"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

// OP1154: the keeper reads a refresh reply by exact member name. Go's struct
// decoder also takes a name that differs in case or by a Unicode fold, and the
// last match wins, so an alias could hide a new refresh token or an ID token for
// another account. Every token, account and name below is synthetic.

// codexNameAliases are names encoding/json folds onto each token member. U+017F
// folds to s and U+212A to k.
var codexNameAliases = map[string][]string{
	"id_token":      {"ID_TOKEN", "Id_Token", "id_to\u212aen"},
	"access_token":  {"ACCESS_TOKEN", "acce\u017f\u017f_token", "access_to\u212aen"},
	"refresh_token": {"REFRESH_TOKEN", "refre\u017fh_token", "refresh_to\u212aen"},
}

type codexMember struct {
	name  string
	value any
}

// codexOrderedReply writes the members in the given order, which a Go map cannot.
func codexOrderedReply(t *testing.T, members ...codexMember) string {
	t.Helper()
	parts := make([]string, len(members))
	for i, m := range members {
		name, err := json.Marshal(m.name)
		if err != nil {
			t.Fatal(err)
		}
		value, err := json.Marshal(m.value)
		if err != nil {
			t.Fatal(err)
		}
		parts[i] = string(name) + ":" + string(value)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// eachCodexAlias runs f for every alias of the given members, with the alias
// written before and after the exact members.
func eachCodexAlias(t *testing.T, members []string, f func(t *testing.T, member string, reply func(alias any, exact ...codexMember) string)) {
	t.Helper()
	for _, member := range members {
		for _, alias := range codexNameAliases[member] {
			for _, order := range []string{"alias-first", "alias-last"} {
				t.Run(member+"/"+alias+"/"+order, func(t *testing.T) {
					f(t, member, func(value any, exact ...codexMember) string {
						extra := codexMember{alias, value}
						if order == "alias-first" {
							return codexOrderedReply(t, append([]codexMember{extra}, exact...)...)
						}
						return codexOrderedReply(t, append(append([]codexMember{}, exact...), extra)...)
					})
				})
			}
		}
	}
}

// Control: each alias really is one for a struct decoder. If this fails, the
// tests below no longer prove anything.
func TestCodexNameAliasesFoldInAStructDecoder(t *testing.T) {
	eachCodexAlias(t, []string{"id_token", "access_token", "refresh_token"}, func(t *testing.T, member string, reply func(any, ...codexMember) string) {
		var folded struct {
			ID      string `json:"id_token"`
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
		}
		if codexauth.DecodeTolerant([]byte(reply("synthetic-alias")), &folded) != nil ||
			map[string]string{"id_token": folded.ID, "access_token": folded.Access, "refresh_token": folded.Refresh}[member] != "synthetic-alias" {
			t.Fatal("encoding/json no longer folds this name")
		}
	})
}

func TestCodexReplyReadsExactNamesOnly(t *testing.T) {
	exact := []codexMember{{"id_token", "synthetic-id"}, {"access_token", "synthetic-access"}, {"refresh_token", "synthetic-refresh"}}
	eachCodexAlias(t, []string{"id_token", "access_token", "refresh_token"}, func(t *testing.T, member string, reply func(any, ...codexMember) string) {
		// An alias of any type is an ignored member, so it cannot refuse either.
		for _, value := range []any{"", nil, "synthetic-alias", 7, []int{1}} {
			got, err := decodeCodexReply([]byte(reply(value, exact...)))
			if err != nil || got.ID.Reveal() != "synthetic-id" || got.Access.Reveal() != "synthetic-access" || got.Refresh.Reveal() != "synthetic-refresh" || !got.UnknownField {
				t.Fatalf("an alias holding %T changed or hid a member", value)
			}
		}
		// Alone, an alias supplies nothing.
		var others []codexMember
		for _, m := range exact {
			if m.name != member {
				others = append(others, m)
			}
		}
		got, err := decodeCodexReply([]byte(reply("synthetic-alias", others...)))
		if err != nil || !got.UnknownField || got.ID.Empty() != (member == "id_token") || got.Access.Empty() != (member == "access_token") || got.Refresh.Empty() != (member == "refresh_token") {
			t.Fatal("an alias was read as the member it resembles")
		}
	})
}

// The P2 case: a full rotation plus an alias of one token. The new refresh token
// must be stored and sent by the next due POST, and each generation published
// must be the one durably Ready.
func TestCodexAliasNeverHidesARotation(t *testing.T) {
	const newRefresh, oldRefresh = "synthetic-new-refresh-canary", "old-refresh-synthetic-canary"
	for _, value := range []string{"empty", "null", "misleading"} {
		t.Run(value, func(t *testing.T) {
			eachCodexAlias(t, []string{"id_token", "access_token", "refresh_token"}, func(t *testing.T, member string, reply func(any, ...codexMember) string) {
				run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, sent string) (int, string) {
					if len(run.sent) == 2 {
						n := syntheticCodexAccess(t, run.w.Clock.Now(), 3, "synthetic-account", 10*24*time.Hour)
						return http.StatusOK, codexReplyJSON(t, map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": "synthetic-third-refresh-canary"})
					}
					n, foreign := run.next(t, "synthetic-account"), run.next(t, "other-synthetic-account")
					alias := map[string]any{"empty": "", "null": nil}[value]
					if value == "misleading" {
						alias = map[string]any{"id_token": foreign.IDToken, "access_token": foreign.AccessToken, "refresh_token": sent}[member]
					}
					return http.StatusOK, reply(alias, codexMember{"id_token", n.IDToken}, codexMember{"access_token", n.AccessToken}, codexMember{"refresh_token", newRefresh})
				})
				// Generation 2, then 3. The third token pair is set before its tick.
				want := []codexauth.Access{run.next(t, "synthetic-account")}
				run.p.Run = func(a codexauth.Access) error {
					run.assertPublication(t, a)
					if n := run.p.Calls; n > len(want) || a.IDToken != want[n-1].IDToken || a.AccessToken != want[n-1].AccessToken || a.AccountID != "synthetic-account" {
						t.Errorf("publication %d did not come from the exact members", n)
					}
					return nil
				}
				if err := run.w.tick(context.Background()); err != nil || *run.calls != 1 || run.p.Calls != 1 || !run.w.ready.Load() {
					t.Fatalf("a full rotation was refused: %v", err)
				}
				d, err := run.w.load(context.Background())
				if err != nil || d.Record.Stage != codexReady || d.Record.Access.Generation != 2 || d.Record.Refresh.Reveal() != newRefresh || d.Record.Access.IDToken != want[0].IDToken {
					t.Fatal("an alias hid the rotation")
				}
				assertCodexAcceptedLog(t, run.log.String(), "unknown_field", 1)

				run.w.Clock.(*clocktesting.FakeClock).Step(9*24*time.Hour + time.Hour)
				want = append(want, syntheticCodexAccess(t, run.w.Clock.Now(), 3, "synthetic-account", 10*24*time.Hour))
				if err := run.w.tick(context.Background()); err != nil || *run.calls != 2 || run.p.Calls != 2 {
					t.Fatalf("the next due refresh failed: %v", err)
				}
				if len(run.sent) != 2 || run.sent[0] != oldRefresh || run.sent[1] != newRefresh {
					t.Fatal("the next due POST did not send the new refresh token")
				}
				d, err = run.w.load(context.Background())
				if err != nil || d.Record.Stage != codexReady || d.Record.Access.Generation != 3 || d.Record.Refresh.Reveal() != "synthetic-third-refresh-canary" || !run.w.ready.Load() {
					t.Fatal("the next due refresh did not reach a durable Ready generation 3")
				}
			})
		})
	}
}

// An alias cannot stand in for a token that names another account.
func TestCodexAliasNeverHidesAForeignAccount(t *testing.T) {
	for _, value := range []string{"empty", "null", "own-account"} {
		t.Run(value, func(t *testing.T) {
			eachCodexAlias(t, []string{"id_token", "access_token"}, func(t *testing.T, member string, reply func(any, ...codexMember) string) {
				run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, _ string) (int, string) {
					n, foreign := run.next(t, "synthetic-account"), run.next(t, "other-synthetic-account")
					alias := map[string]any{"empty": "", "null": nil}[value]
					if value == "own-account" {
						alias = map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken}[member]
					}
					if member == "id_token" {
						n.IDToken = foreign.IDToken
					} else {
						n.AccessToken = foreign.AccessToken
					}
					return http.StatusOK, reply(alias, codexMember{"id_token", n.IDToken}, codexMember{"access_token", n.AccessToken}, codexMember{"refresh_token", "synthetic-new-canary"})
				})
				assertCodexAliasRefused(t, run, codexRefreshAccount)
			})
		})
	}
}

// Alone, an alias is an ignored member: it supplies no material, and the reply
// is handled as one that left the exact member out.
func TestCodexAliasAloneSuppliesNothing(t *testing.T) {
	const newRefresh, oldRefresh = "synthetic-new-refresh-canary", "old-refresh-synthetic-canary"
	eachCodexAlias(t, []string{"id_token", "access_token", "refresh_token"}, func(t *testing.T, member string, reply func(any, ...codexMember) string) {
		run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, _ string) (int, string) {
			n, foreign := run.next(t, "synthetic-account"), run.next(t, "other-synthetic-account")
			id, access, refresh := codexMember{"id_token", n.IDToken}, codexMember{"access_token", n.AccessToken}, codexMember{"refresh_token", newRefresh}
			switch member {
			case "id_token":
				return http.StatusOK, reply(foreign.IDToken, access, refresh)
			case "access_token":
				return http.StatusOK, reply(n.AccessToken, id, refresh)
			default:
				return http.StatusOK, reply(newRefresh, id, access)
			}
		})
		if member == "access_token" {
			assertCodexAliasRefused(t, run, codexRefreshMissing)
			return
		}
		wantID, wantRefresh, words := run.record.Access.IDToken, newRefresh, "unknown_field,kept_id_token"
		if member == "refresh_token" {
			wantID, wantRefresh, words = run.next(t, "synthetic-account").IDToken, oldRefresh, "unknown_field,kept_refresh_token"
		}
		if err := run.w.tick(context.Background()); err != nil || *run.calls != 1 || run.p.Calls != 1 {
			t.Fatalf("refresh failed: %v", err)
		}
		d, err := run.w.load(context.Background())
		if err != nil || d.Record.Stage != codexReady || d.Record.Access.IDToken != wantID || d.Record.Refresh.Reveal() != wantRefresh {
			t.Fatal("an alias supplied material")
		}
		assertCodexAcceptedLog(t, run.log.String(), words, 1)
	})
}

// assertCodexAliasRefused: one POST, nothing published, the refresh token erased
// and no second attempt.
func assertCodexAliasRefused(t *testing.T, run *codexAllowanceRun, reason codexRefreshOutcome) {
	t.Helper()
	err := run.w.tick(context.Background())
	if codexRefreshReason(err) != reason || strings.Contains(err.Error(), "canary") || *run.calls != 1 || run.p.Calls != 0 || !run.w.halted {
		t.Fatalf("outcome = %q, want %q, calls = %d, published = %d", codexRefreshReason(err), reason, *run.calls, run.p.Calls)
	}
	d, err := run.w.load(context.Background())
	if err != nil || d.Record.Stage != codexNeedsLogin || !d.Record.Refresh.Empty() || run.hub.Snapshot()[ProviderCodex].State != LoginNeedsLogin {
		t.Fatal("a refused reply did not end in NeedsLogin")
	}
	if later := run.w.tick(context.Background()); codexRefreshReason(later) != "" || *run.calls != 1 {
		t.Fatal("a later tick posted again")
	}
	assertCodexRefreshOutcome(t, run.w.Outcomes, reason)
	if strings.Contains(run.log.String(), "accepted") || strings.Contains(run.log.String(), "canary") {
		t.Fatal("a refused reply logged success or leaked")
	}
}
