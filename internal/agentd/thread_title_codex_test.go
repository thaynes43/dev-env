package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func threadRPCMethods(calls []map[string]any) []string {
	methods := make([]string, 0, len(calls))
	for _, call := range calls {
		methods = append(methods, call["method"].(string))
	}
	return methods
}

func TestCodexLaunchNativeTitleBothRoutes(t *testing.T) {
	const wantTitle = "Résumé  東京"
	for _, route := range []string{"ordinary", "coordinator"} {
		for _, tc := range []struct {
			name, code, preview string
			methods             []string
		}{
			{"confirmed", "", "Make a worktree,   then summarize the open PRs.", []string{"thread/read", "thread/name/set", "thread/read"}},
			{"empty then exact", "", "", []string{"thread/read", "thread/name/set", "thread/read"}},
			{"lost ack", "title_unconfirmed", goodThreadRequest().Handoff, []string{"thread/read", "thread/name/set"}},
			{"wrong readback", "title_unconfirmed", goodThreadRequest().Handoff, []string{"thread/read", "thread/name/set", "thread/read"}},
			{"partial preview", "title_binding_unconfirmed", "Make a worktree", nil},
			{"empty preview", "title_binding_unconfirmed", "", nil},
			{"exact only after wait", "title_binding_unconfirmed", "Make a worktree", nil},
			{"duplicate", "title_duplicate", "", nil},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				s, sess, cwd := threadHost(t)
				req := goodThreadRequest()
				if route == "coordinator" {
					meta, bound, coord := coordinatorEntryFixture()
					s.WorkbenchPod, s.CodexCoordinatorHost, s.CodexCoordinatorUID, s.PodUID = meta.WorkbenchPod, meta.CodexCoordinatorHost, meta.CodexCoordinatorUID, meta.PodUID
					sess.Name, sess.SessionUID = bound.Name, bound.SessionUID
					req = coord
				}
				explicit := "  " + wantTitle + "  "
				req.Title = &explicit
				req.Wait = 4 * time.Second
				f := newThreadFake(cwd)
				f.all[0].Preview = tc.preview
				f.turns = []codexTurnObservation{{TurnID: turnID, Status: "completed", AgentMessage: true}}
				var bound atomic.Bool
				var gotTitle string
				rpc, seen := threadRPCFixture(t, func(method string, params map[string]any) any {
					switch method {
					case "thread/list":
						if bound.Load() || params["cwd"] != nil {
							t.Error("the explicit title needs a host-wide listing before binding")
						}
						name := "Another task"
						if tc.name == "duplicate" {
							name = "RÉSUMÉ  東京"
						}
						return map[string]any{"data": []codexThreadNameMetadata{{ID: oldThread, Name: name}}}
					case "thread/read":
						if !bound.Load() || params["threadId"] != newThread || params["includeTurns"] != false {
							t.Error("title read was not metadata-only on the bound thread")
						}
						name := gotTitle
						if tc.name == "wrong readback" {
							name = "Unexpected provider title"
						}
						return map[string]any{"thread": map[string]any{"id": newThread, "cwd": cwd, "name": name}}
					case "thread/name/set":
						gotTitle, _ = params["name"].(string)
						if !bound.Load() || params["threadId"] != newThread || gotTitle != wantTitle {
							t.Errorf("wrong title write %#v", params)
						}
						if tc.name == "lost ack" {
							return errors.New("fixture dropped acknowledgement")
						}
						return map[string]any{}
					}
					return nil
				})
				s.CodexHome = rpc.CodexHome
				d := f.deps()
				d.daemon = func(Settings) (codexHostProcess, error) {
					return codexHostProcess{State: "Live", PID: os.Getpid()}, nil
				}
				d.remote = func(context.Context, Settings, int) (string, error) { return "connected", nil }
				d.listNames, d.title = listCodexThreadNames, setCodexThreadTitle
				d.lockTitle = realCodexThreadDeps().lockTitle
				d.trust = func(context.Context, Settings, int, string) error {
					if tc.name == "duplicate" {
						t.Error("a duplicate title must be refused before writing folder trust")
					}
					return nil
				}
				repoList := d.list
				polls := 0
				d.list = func(ctx context.Context, s Settings, pid int, cwd string, all bool) ([]codexThreadSummary, error) {
					if all && len(f.launches) == 1 {
						polls++
						if (tc.name == "empty then exact" && polls == 2) ||
							(tc.name == "exact only after wait" && polls == 3) {
							f.all[0].Preview = req.Handoff
						}
						bound.Store(true)
					}
					return repoList(ctx, s, pid, cwd, all)
				}
				sleep := d.sleep
				d.sleep = func(ctx context.Context, delay time.Duration) error {
					if unlock, err := d.lockTitle(s, codexBindingKey(cwd, req.Handoff)); err == nil {
						unlock()
						t.Error("binding poll released the handoff lock")
					}
					return sleep(ctx, delay)
				}
				result := startCodexThread(context.Background(), s, sess, req, d)
				raw, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := apiv1.DecodeThreadLaunch(raw); err != nil {
					t.Fatalf("legacy receipt shape: %v", err)
				}
				wantOutcome, wantLaunches, wantID := apiv1.ThreadResponded, 1, newThread
				wantCode := tc.code
				if route == "ordinary" && wantCode == "title_binding_unconfirmed" {
					wantCode = ""
				}
				if wantCode != "" {
					wantOutcome = apiv1.ThreadUnconfirmed
				}
				if tc.code == "title_duplicate" {
					wantOutcome, wantLaunches, wantID = apiv1.ThreadFailed, 0, ""
				}
				if result.Outcome != wantOutcome || result.ThreadID != wantID || len(f.launches) != wantLaunches ||
					(wantCode == "" && result.Error != nil) || (wantCode != "" && (result.Error == nil || result.Error.Code != wantCode)) {
					t.Fatalf("result %+v, error %+v, launches %d", result, result.Error, len(f.launches))
				}
				created := result.Phases[apiv1.ThreadPhaseThreadCreated]
				if tc.code == "title_binding_unconfirmed" {
					state, wantTurnPolls := "unknown", 0
					wantElapsed := req.Wait.Milliseconds()
					if route == "ordinary" {
						state, wantTurnPolls = "ok", 1
						wantElapsed = 2000
					}
					if created.State != state || created.Reason != "title_binding_unconfirmed" ||
						result.TotalMs != wantElapsed || f.polls != wantTurnPolls || polls != 2 {
						t.Fatalf("at end of binding window: phase %+v, elapsed %d, binding polls %d, turn polls %d", created, result.TotalMs, polls, f.polls)
					}
				}
				if tc.name == "empty then exact" && (polls != 2 || result.TotalMs != 2000 || created.Reason != "new_thread_for_cwd") {
					t.Fatalf("exact second preview: phase %+v, elapsed %d, polls %d", created, result.TotalMs, polls)
				}
				wantMethods := []string{"initialize", "initialized", "thread/list"}
				if len(tc.methods) > 0 {
					wantMethods = append(wantMethods, "initialize", "initialized")
					wantMethods = append(wantMethods, tc.methods...)
				}
				if got := threadRPCMethods(*seen); !slices.Equal(got, wantMethods) {
					t.Fatalf("methods %v, want %v", got, wantMethods)
				}
			})
		}
	}
}

func TestCodexDefaultThreadTitlesOnOneHost(t *testing.T) {
	s, sess, cwd := threadHost(t)
	s.CodexDefaultTitles = true
	cases := []struct{ model, effort, name, title string }{
		{"gpt-6.3-astra", "high", "first-task", "Astra | dev-env first-task"},
		{"gpt-6.3-astra", "high", "second-task", "Astra | dev-env second-task"},
		{"gpt-6.2-sol", "high", "third-task", "Sol | dev-env third-task"},
		{"gpt-6-astra", "xhigh", "fourth-task", "GPT | dev-env fourth-task"},
	}
	var names []codexThreadNameMetadata
	for i, tc := range cases {
		f := newThreadFake(cwd)
		f.all[0].Preview = goodThreadRequest().Handoff
		id := []string{newThread, twoThread, oldThread, "0199a000-0000-7000-8000-000000000005"}[i]
		// Replace the fake's historical ID so this case always binds a new one.
		f.all[0].ID, f.all[1].ID = id, "0199a000-0000-7000-8000-000000000004"
		f.shown = f.all
		d := f.deps()
		d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
			return names, nil
		}
		d.list = func(_ context.Context, _ Settings, _ int, _ string, _ bool) ([]codexThreadSummary, error) {
			if len(f.launches) == 0 {
				return f.all[1:], nil
			}
			return f.all, nil
		}
		d.turn = func(context.Context, Settings, int, string) (codexTurnObservation, error) {
			return codexTurnObservation{TurnID: turnID, Status: "completed", AgentMessage: true}, nil
		}
		var written []string
		d.title = func(_ context.Context, _ Settings, _ int, bound, _, title string) error {
			if bound != id {
				t.Errorf("bound %q, want %q", bound, id)
			}
			written = append(written, title)
			return nil
		}
		req := goodThreadRequest()
		req.Model, req.Effort, req.Name = tc.model, tc.effort, tc.name
		result := startCodexThread(context.Background(), s, sess, req, d)
		if result.Outcome != apiv1.ThreadResponded || !slices.Equal(written, []string{tc.title}) {
			t.Fatalf("outcome %+v, names %v, want %q", result, written, tc.title)
		}
		names = append(names, codexThreadNameMetadata{ID: id, Name: tc.title})
	}
}

func TestCodexLaunchRefusesDuplicateDefaultTitle(t *testing.T) {
	s, sess, cwd := threadHost(t)
	s.CodexDefaultTitles = true
	req := goodThreadRequest()
	f := newThreadFake(cwd)
	d := f.deps()
	listings := 0
	d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
		listings++
		return []codexThreadNameMetadata{{ID: oldThread, Name: "gpt | DEV-ENV " + req.Name}}, nil
	}
	d.trust = func(context.Context, Settings, int, string) error {
		t.Fatal("a duplicate default title reached the trust write")
		return nil
	}
	result := startCodexThread(context.Background(), s, sess, req, d)
	if result.Outcome != apiv1.ThreadFailed || result.Error == nil || result.Error.Code != "title_duplicate" ||
		!strings.Contains(result.Error.Message, "Change --name or pass --title") || listings != 1 || len(f.launches) != 0 {
		t.Fatalf("result %+v, error %+v, listings %d, launches %d", result, result.Error, listings, len(f.launches))
	}
}

func TestCodexLaunchTitleListingUnavailable(t *testing.T) {
	for _, listing := range []string{"failed", "incomplete"} {
		for _, explicit := range []bool{false, true} {
			mode := "default"
			if explicit {
				mode = "explicit"
			}
			t.Run(listing+"/"+mode, func(t *testing.T) {
				s, sess, cwd := threadHost(t)
				s.CodexDefaultTitles = true
				req := goodThreadRequest()
				if explicit {
					title := "Explicit task title"
					req.Title = &title
				}
				f := newThreadFake(cwd)
				f.all[0].Preview = req.Handoff
				rpc, seen := threadRPCFixture(t, func(method string, params map[string]any) any {
					if method != "thread/list" {
						return nil
					}
					if listing == "failed" {
						return codexRPCFault{Code: -32603, Message: "Listing unavailable"}
					}
					// The provider repeats the continuation cursor, so the
					// listing is never complete even though it has a row.
					rows := []codexThreadNameMetadata{}
					if params["cursor"] == nil {
						rows = append(rows, codexThreadNameMetadata{ID: oldThread, Name: "Other task"})
					}
					return map[string]any{"data": rows, "nextCursor": "next"}
				})
				s.CodexHome = rpc.CodexHome
				d := f.deps()
				d.daemon = func(Settings) (codexHostProcess, error) {
					return codexHostProcess{State: "Live", PID: os.Getpid()}, nil
				}
				d.remote = func(context.Context, Settings, int) (string, error) { return "connected", nil }
				d.listNames = listCodexThreadNames
				var writes []string
				d.title = func(_ context.Context, _ Settings, _ int, id, gotCwd, title string) error {
					if id != newThread || gotCwd != cwd {
						t.Fatalf("wrong title target %s in %s", id, gotCwd)
					}
					writes = append(writes, title)
					return nil
				}
				got := startCodexThread(context.Background(), s, sess, req, d)
				if explicit {
					if got.Outcome != apiv1.ThreadFailed || got.Error == nil || got.Error.Code != "observation_unavailable" ||
						len(f.launches) != 0 || len(writes) != 0 {
						t.Fatalf("explicit title with %s listing: %+v, launches %d, writes %v", listing, got, len(f.launches), writes)
					}
				} else if got.Outcome != apiv1.ThreadResponded || got.Error != nil || len(f.launches) != 1 ||
					!slices.Equal(writes, []string{"GPT | dev-env " + req.Name}) ||
					got.Phases[apiv1.ThreadPhaseHostReady].Reason != "duplicate_check_unavailable" {
					t.Fatalf("default title with %s listing: %+v, launches %d, writes %v", listing, got, len(f.launches), writes)
				}
				wantMethods := []string{"initialize", "initialized", "thread/list"}
				if listing == "incomplete" {
					wantMethods = append(wantMethods, "thread/list")
				}
				if gotMethods := threadRPCMethods(*seen); !slices.Equal(gotMethods, wantMethods) {
					t.Fatalf("methods %v, want %v", gotMethods, wantMethods)
				}
			})
		}
	}
}

func TestCodexRenameExactThreadID(t *testing.T) {
	const wantTitle = "Localized title é"
	for _, tc := range []struct {
		name, code string
		methods    []string
	}{
		{"confirmed", "", []string{"thread/list", "initialize", "initialized", "thread/read", "thread/name/set", "thread/read"}},
		{"same thread title", "", []string{"thread/list", "initialize", "initialized", "thread/read", "thread/name/set", "thread/read"}},
		{"foreign or unknown ID", "thread_not_found", []string{"thread/list"}},
		{"attached thread omitted by provider", "thread_not_found", []string{"thread/list"}},
		{"mismatched read ID", "title_unconfirmed", []string{"thread/list", "initialize", "initialized", "thread/read"}},
		{"duplicate", "title_duplicate", []string{"thread/list"}},
		{"app chat duplicate", "title_duplicate", []string{"thread/list"}},
		{"sub-agent duplicate excluded", "", []string{"thread/list", "initialize", "initialized", "thread/read", "thread/name/set", "thread/read"}},
		{"method missing", "route_unsupported", []string{"thread/list", "initialize", "initialized", "thread/read", "thread/name/set"}},
		{"invalid title", "invalid_input", nil},
		{"malformed ID", "invalid_input", nil},
		{"changed session UID", "thread_target_changed", nil},
		{"changed pod UID", "thread_target_changed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sess, cwd := threadHost(t)
			sess.SessionUID, s.PodUID = "synthetic-session-uid", "synthetic-pod-uid"
			req := CodexThreadTitleRequest{Host: sess.Name, ThreadID: newThread, Title: "  " + wantTitle + " ",
				ExpectedSessionUID: sess.SessionUID, ExpectedPodUID: s.PodUID}
			if tc.name == "invalid title" {
				req.Title = "line\nbreak"
			}
			if tc.name == "malformed ID" {
				req.ThreadID = "partial-id"
			}
			if tc.name == "changed session UID" {
				req.ExpectedSessionUID = "replaced-session"
			}
			if tc.name == "changed pod UID" {
				req.ExpectedPodUID = "replaced-pod"
			}
			name := "Previous title"
			if tc.name == "same thread title" {
				name = wantTitle
			}
			rpc, seen := threadRPCFixture(t, func(method string, params map[string]any) any {
				switch method {
				case "thread/list":
					threads := []codexThreadNameMetadata{{ID: oldThread, Name: "Different task"}}
					if tc.name == "duplicate" {
						threads[0].Name = strings.ToUpper(wantTitle)
					}
					sourceKinds, hasSourceKinds := params["sourceKinds"]
					if tc.name == "app chat duplicate" && !hasSourceKinds {
						// The provider only includes its custom interactive
						// chat sources under the default filter.
						threads[0].Name = strings.ToUpper(wantTitle)
					}
					if tc.name == "sub-agent duplicate excluded" {
						if hasSourceKinds {
							t.Errorf("sourceKinds must be omitted to use the default interactive list: %v", sourceKinds)
						}
						kinds, _ := sourceKinds.([]any)
						if slices.Contains(kinds, any("subAgent")) || slices.Contains(kinds, any("subAgentThreadSpawn")) {
							threads = append(threads, codexThreadNameMetadata{ID: twoThread, Name: strings.ToUpper(wantTitle)})
						}
					}
					if tc.name != "foreign or unknown ID" && tc.name != "attached thread omitted by provider" {
						threads = append(threads, codexThreadNameMetadata{ID: newThread, Name: name})
					}
					return map[string]any{"data": threads}
				case "thread/read":
					if params["threadId"] != newThread || params["includeTurns"] != false {
						t.Errorf("read did not use the exact ID and metadata only: %v", params)
					}
					id := newThread
					if tc.name == "mismatched read ID" {
						id = oldThread
					}
					return map[string]any{"thread": map[string]any{"id": id, "cwd": cwd, "name": name}}
				case "thread/name/set":
					if params["name"] != wantTitle || params["threadId"] != newThread {
						t.Errorf("wrong setter params: %v", params)
					}
					if tc.name == "method missing" {
						return codexRPCFault{Code: -32601, Message: "Method not found"}
					}
					name = params["name"].(string)
					return map[string]any{}
				}
				return nil
			})
			s.CodexHome = rpc.CodexHome
			d := realCodexThreadDeps()
			d.daemon = func(Settings) (codexHostProcess, error) {
				return codexHostProcess{State: "Live", PID: os.Getpid()}, nil
			}
			result := renameCodexThread(context.Background(), s, sess, req, d)
			expected := apiv1.ThreadTitleResult{Host: req.Host, ThreadID: req.ThreadID, Code: tc.code}
			if tc.code == "" {
				expected.Title = wantTitle
			}
			if result != expected {
				t.Fatalf("result %+v, want %+v", result, expected)
			}
			var wantMethods []string
			if len(tc.methods) > 0 {
				wantMethods = append([]string{"initialize", "initialized"}, tc.methods...)
			}
			if got := threadRPCMethods(*seen); !slices.Equal(got, wantMethods) {
				t.Fatalf("methods %v, want %v", got, wantMethods)
			}
		})
	}
}

func TestCodexThreadTitleListingFollowsCursorOrRefuses(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		rpc, seen := threadRPCFixture(t, func(method string, params map[string]any) any {
			if method != "thread/list" {
				return nil
			}
			providers, ok := params["modelProviders"].([]any)
			if !ok || len(providers) != 0 || params["currentAccountOnly"] != false || params["cwd"] != nil {
				t.Errorf("listing is not host-wide: %v", params)
			}
			switch params["cursor"] {
			case nil:
				return map[string]any{"data": []codexThreadNameMetadata{{ID: oldThread, Name: "First"}}, "nextCursor": "next"}
			case "next":
				page := map[string]any{"data": []codexThreadNameMetadata{{ID: newThread, Name: "Second"}}}
				if repeat {
					page["nextCursor"] = "next"
				}
				return page
			default:
				t.Errorf("unexpected cursor %v", params["cursor"])
				return nil
			}
		})
		names, err := listCodexThreadNames(context.Background(), rpc, os.Getpid())
		if repeat && (err == nil || names != nil) {
			t.Fatalf("a repeated cursor returned a partial listing: %v %v", names, err)
		}
		if !repeat && (err != nil || !duplicateCodexThreadTitle(names, "", "SECOND")) {
			t.Fatalf("missing title on the second page: %v %v", names, err)
		}
		if got := threadRPCMethods(*seen); !slices.Equal(got, []string{"initialize", "initialized", "thread/list", "thread/list"}) {
			t.Fatalf("methods %v", got)
		}
	}
}

func TestCodexThreadTitleListingPageLimit(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		pages      int
	}{
		{"complete on page 20", "title_duplicate", 20},
		{"incomplete after page 20", "observation_unavailable", 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sess, _ := threadHost(t)
			sess.SessionUID = "synthetic-session-uid"
			req := CodexThreadTitleRequest{Host: sess.Name, ThreadID: newThread, Title: "New title", ExpectedSessionUID: sess.SessionUID}
			rpc, seen := threadRPCFixture(t, func(method string, params map[string]any) any {
				if method != "thread/list" {
					return nil
				}
				page := 1
				if cursor, ok := params["cursor"].(string); ok {
					if _, err := fmt.Sscanf(cursor, "page-%d", &page); err != nil {
						t.Errorf("invalid cursor %q", cursor)
						return nil
					}
				}
				rows := []codexThreadNameMetadata{{ID: fmt.Sprintf("0199a000-0000-7000-8000-%012d", page+10)}}
				if page == 1 {
					rows = append(rows, codexThreadNameMetadata{ID: newThread})
				}
				result := map[string]any{"data": rows}
				if page < tc.pages {
					result["nextCursor"] = fmt.Sprintf("page-%d", page+1)
				} else {
					rows[0].Name = req.Title
				}
				return result
			})
			s.CodexHome = rpc.CodexHome
			d := realCodexThreadDeps()
			d.daemon = func(Settings) (codexHostProcess, error) {
				return codexHostProcess{State: "Live", PID: os.Getpid()}, nil
			}
			result := renameCodexThread(context.Background(), s, sess, req, d)
			wantMethods := append([]string{"initialize", "initialized"}, slices.Repeat([]string{"thread/list"}, 20)...)
			if result.Code != tc.code || !slices.Equal(threadRPCMethods(*seen), wantMethods) {
				t.Fatalf("result %+v, methods %v", result, threadRPCMethods(*seen))
			}
		})
	}
}

func TestCodexThreadStatusReadsProviderTitleOnlyWhenRequested(t *testing.T) {
	for _, include := range []bool{false, true} {
		s, sess, cwd := threadHost(t)
		f := newThreadFake(cwd)
		f.turns = []codexTurnObservation{{TurnID: turnID, Status: "completed", AgentMessage: true}}
		var calls []string
		d := statusDeps(t, f, &calls)
		const native = "Title changed by the provider"
		rpc, seen := threadRPCFixture(t, func(method string, params map[string]any) any {
			if method == "initialize" {
				return nil // the fixture provides the handshake
			}
			if method != "thread/read" || params["threadId"] != newThread || params["includeTurns"] != false {
				t.Errorf("unwanted status operation: %s %v", method, params)
				return nil
			}
			return map[string]any{"thread": map[string]any{"id": newThread, "cwd": cwd, "name": native}}
		})
		s.CodexHome = rpc.CodexHome
		d.readName = func(ctx context.Context, s Settings, _ int, id, cwd string) (string, error) {
			return readCodexThreadName(ctx, s, os.Getpid(), id, cwd)
		}
		result := observeCodexThread(context.Background(), s, sess, CodexThreadStatusRequest{ThreadID: newThread, IncludeTitle: include}, d)
		var want string
		var wantMethods []string
		if include {
			want, wantMethods = native, []string{"initialize", "initialized", "thread/read"}
		}
		if result.Outcome != apiv1.ThreadResponded || result.Title != want || !slices.Equal(threadRPCMethods(*seen), wantMethods) {
			t.Fatalf("include=%t result %+v, methods %v", include, result, threadRPCMethods(*seen))
		}
		data, err := json.Marshal(result)
		if err != nil || strings.Contains(string(data), `"title":`) != include {
			t.Fatalf("include=%t, receipt %s, error %v", include, data, err)
		}
	}
}

func TestCodexThreadTitleLockStopsBothWriters(t *testing.T) {
	s, sess, cwd := threadHost(t)
	sess.SessionUID = "synthetic-uid"
	f := newThreadFake(cwd)
	d := f.deps()
	d.lockTitle = realCodexThreadDeps().lockTitle
	takeCodexTitleFixtureLock(t, s, codexTitleKey("TEST LOCK"))
	d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
		t.Error("a competing title writer reached the listing")
		return nil, nil
	}
	title := "Test lock"
	req := goodThreadRequest()
	req.Title = &title
	launch := startCodexThread(context.Background(), s, sess, req, d)
	rename := renameCodexThread(context.Background(), s, sess, CodexThreadTitleRequest{
		Host: sess.Name, ExpectedSessionUID: sess.SessionUID, ThreadID: newThread, Title: title,
	}, d)
	if launch.Error == nil || launch.Error.Code != "title_busy" || rename.Code != "title_busy" || len(f.launches) != 0 {
		t.Fatalf("launch error %+v, rename %+v, launched %d", launch.Error, rename, len(f.launches))
	}
}

func takeCodexTitleFixtureLock(t *testing.T, s Settings, key string) {
	t.Helper()
	unlock, err := lockCodexThreadTitle(s, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)
}

func TestCodexThreadTitleLockAllowsIndependentTitles(t *testing.T) {
	s, sess, cwd := threadHost(t)
	s.CodexDefaultTitles = true
	sess.SessionUID = "synthetic-uid"
	takeCodexTitleFixtureLock(t, s, codexTitleKey("Another title still binding"))
	takeCodexTitleFixtureLock(t, s, codexBindingKey(cwd, "An independent handoff"))
	for _, explicit := range []bool{false, true} {
		f := newThreadFake(cwd)
		f.all[0].Preview = goodThreadRequest().Handoff
		d := f.deps()
		d.lockTitle = lockCodexThreadTitle
		req := goodThreadRequest()
		if explicit {
			title := "Independent launch"
			req.Title = &title
		}
		result := startCodexThread(context.Background(), s, sess, req, d)
		if result.Outcome != apiv1.ThreadResponded || len(f.launches) != 1 {
			t.Fatalf("independent launch refused: %+v", result.Error)
		}
	}
	d := newThreadFake(cwd).deps()
	d.lockTitle = lockCodexThreadTitle
	d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
		return []codexThreadNameMetadata{{ID: newThread}}, nil
	}
	req := CodexThreadTitleRequest{Host: sess.Name, ExpectedSessionUID: sess.SessionUID, ThreadID: newThread, Title: "Independent rename"}
	if result := renameCodexThread(context.Background(), s, sess, req, d); result.Code != "" || result.Title != req.Title {
		t.Fatalf("independent rename refused: %+v", result)
	}
}

func TestCodexThreadTitleLockFencesThreadID(t *testing.T) {
	s, sess, cwd := threadHost(t)
	s.CodexDefaultTitles = true
	sess.SessionUID = "synthetic-uid"
	takeCodexTitleFixtureLock(t, s, "thread:"+newThread)
	f := newThreadFake(cwd)
	f.all[0].Preview = goodThreadRequest().Handoff
	d := f.deps()
	d.lockTitle = lockCodexThreadTitle
	d.listNames = func(context.Context, Settings, int) ([]codexThreadNameMetadata, error) {
		return []codexThreadNameMetadata{{ID: newThread}}, nil
	}
	d.title = func(context.Context, Settings, int, string, string, string) error {
		t.Error("a competing writer entered the same ID's read/set/read sequence")
		return nil
	}
	req := CodexThreadTitleRequest{Host: sess.Name, ExpectedSessionUID: sess.SessionUID, ThreadID: newThread, Title: "New title for the same ID"}
	if result := renameCodexThread(context.Background(), s, sess, req, d); result.Code != "title_busy" || result.Title != "" {
		t.Fatalf("competing rename result %+v", result)
	}
	launch := startCodexThread(context.Background(), s, sess, goodThreadRequest(), d)
	if launch.Error == nil || launch.Error.Code != "title_unconfirmed" || launch.ThreadID != newThread || len(f.launches) != 1 {
		t.Fatalf("competing launch result %+v, launches %d", launch, len(f.launches))
	}
}

func TestCodexThreadTitleLockFencesIdenticalHandoffs(t *testing.T) {
	s, sess, cwd := threadHost(t)
	takeCodexTitleFixtureLock(t, s, codexBindingKey(cwd, goodThreadRequest().Handoff))
	f := newThreadFake(cwd)
	d := f.deps()
	d.lockTitle = lockCodexThreadTitle
	d.trust = func(context.Context, Settings, int, string) error {
		t.Error("a competing launch with the same handoff reached folder trust")
		return nil
	}
	title := "Different title, same handoff"
	req := goodThreadRequest()
	req.Title = &title
	req.Handoff = " \n" + req.Handoff + "\t"
	result := startCodexThread(context.Background(), s, sess, req, d)
	if result.Error == nil || result.Error.Code != "thread_binding_busy" || len(f.launches) != 0 {
		t.Fatalf("competing launch result %+v, launches %d", result, len(f.launches))
	}
}

func TestCodexLaunchRefusesInvalidThreadTitles(t *testing.T) {
	s, sess, cwd := threadHost(t)
	for name, title := range map[string]string{
		"empty": "", "blank": "  ", "long": strings.Repeat("é", 81),
		"newline": "title\n", "control": "ti\t tle", "non-BMP": "title 😀",
		"format": "x\u200by", "space-separator": "\u00a0title", "line-separator": "x\u2028y",
		"paragraph-separator": "x\u2029y", "invalid-utf8": "\xff",
	} {
		t.Run(name, func(t *testing.T) {
			f := newThreadFake(cwd)
			d := f.deps()
			d.access = func(Settings, time.Time) error {
				t.Fatal("invalid title reached host readiness")
				return nil
			}
			req := goodThreadRequest()
			req.Title = &title
			result := startCodexThread(context.Background(), s, sess, req, d)
			if result.Error == nil || result.Error.Code != "invalid_input" || len(f.launches) != 0 {
				t.Fatalf("result %+v, error %+v, launches %d", result, result.Error, len(f.launches))
			}
		})
	}
}
